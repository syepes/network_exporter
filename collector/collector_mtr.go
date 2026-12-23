package collector

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/syepes/network_exporter/pkg/common"
	"github.com/syepes/network_exporter/pkg/mtr"
	"github.com/syepes/network_exporter/pkg/selfmon"
)

var (
	mtrHopsDesc    = prometheus.NewDesc("mtr_hops", "Number of route hops", []string{"name", "target"}, nil)
	mtrTargetsDesc = prometheus.NewDesc("mtr_targets", "Number of active targets", nil, nil)
	mtrStateDesc   = prometheus.NewDesc("mtr_up", "Exporter state", nil, nil)
	mtrMutex       = &sync.Mutex{}
	// Descriptor cache keyed by target identity (name). Descriptors are fixed for
	// a target's lifetime and only change if its custom labels change on reload,
	// which labelsEqual detects cheaply without the old per-scrape reflection key.
	mtrDescCache      = make(map[string]*mtrDescCacheEntry)
	mtrDescCacheMutex sync.RWMutex
)

// mtrDescriptorSet holds all descriptors for a specific label set
type mtrDescriptorSet struct {
	rtt     *prometheus.Desc
	hops    *prometheus.Desc
	snt     *prometheus.Desc
	sntFail *prometheus.Desc
	sntTime *prometheus.Desc
}

// mtrDescCacheEntry stores the descriptors for a target together with the custom
// labels they were built from, so a reload that changes labels forces a rebuild.
type mtrDescCacheEntry struct {
	labels prometheus.Labels
	descs  *mtrDescriptorSet
}

func mtrHopLabelNames(reverseDNS, asnLookup bool) []string {
	names := []string{"name", "target", "ttl", "path"}
	if reverseDNS {
		names = append(names, "path_name")
	}
	if asnLookup {
		names = append(names, "path_asn")
	}
	return names
}

// getMTRDescriptors returns cached or creates new descriptors for a target.
func getMTRDescriptors(name string, labels prometheus.Labels, reverseDNS, asnLookup bool) *mtrDescriptorSet {
	mtrDescCacheMutex.RLock()
	if e, ok := mtrDescCache[name]; ok && labelsEqual(e.labels, labels) {
		mtrDescCacheMutex.RUnlock()
		return e.descs
	}
	mtrDescCacheMutex.RUnlock()

	mtrDescCacheMutex.Lock()
	defer mtrDescCacheMutex.Unlock()

	if e, ok := mtrDescCache[name]; ok && labelsEqual(e.labels, labels) {
		return e.descs
	}

	hopLabels := mtrHopLabelNames(reverseDNS, asnLookup)
	rttLabels := append(hopLabels[:len(hopLabels):len(hopLabels)], "type")
	descSet := &mtrDescriptorSet{
		rtt:     prometheus.NewDesc("mtr_rtt_seconds", "Round Trip Time in seconds", rttLabels, labels),
		hops:    prometheus.NewDesc("mtr_hops", "Number of route hops", []string{"name", "target"}, labels),
		snt:     prometheus.NewDesc("mtr_rtt_snt_count", "Round Trip Send Package Total", hopLabels, labels),
		sntFail: prometheus.NewDesc("mtr_rtt_snt_fail_count", "Round Trip Send Package Fail Total", hopLabels, labels),
		sntTime: prometheus.NewDesc("mtr_rtt_snt_seconds", "Round Trip Send Package Time Total", hopLabels, labels),
	}
	mtrDescCache[name] = &mtrDescCacheEntry{labels: labels, descs: descSet}
	return descSet
}

// evictMTRDescriptors drops descriptor-cache entries for inactive targets.
func evictMTRDescriptors(active map[string]struct{}) {
	mtrDescCacheMutex.Lock()
	defer mtrDescCacheMutex.Unlock()
	pruneDescCache(mtrDescCache, active)
}

// MtrMonitor is the subset of *monitor.MTR that the collector depends on.
type MtrMonitor interface {
	Snapshot() common.Snapshot[mtr.MtrResult]
	ReverseDNS() bool
	ASNLookup() bool
}

// MTR prom
type MTR struct {
	Monitor MtrMonitor
	metrics map[string]*mtr.MtrResult
	labels  map[string]map[string]string
}

// Describe prom
func (p *MTR) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("mtr_rtt_seconds", "Round Trip Time in seconds", append(mtrHopLabelNames(p.Monitor.ReverseDNS(), p.Monitor.ASNLookup()), "type"), nil)
	ch <- mtrHopsDesc
	ch <- mtrTargetsDesc
	ch <- mtrStateDesc
}

// Collect prom
func (p *MTR) Collect(ch chan<- prometheus.Metric) {
	defer selfmon.ObserveScrape(selfmon.TypeMTR, time.Now())

	// Take one consistent snapshot of the live targets, then reconcile it against
	// the collector's cache so that targets removed at runtime (e.g. on a SIGHUP
	// config reload) stop being exported, while newly added targets appear once
	// they produce a result. reconcile returns fresh maps, so the lock only needs
	// to guard the pointer swap; the O(N x hops) emission below runs lock-free
	// over the local maps, which no concurrent scrape mutates.
	snap := p.Monitor.Snapshot()
	active := newActiveSet(snap.Names)

	mtrMutex.Lock()
	metrics := reconcile(p.metrics, snap.Metrics, active)
	labels := reconcile(p.labels, snap.Labels, active)
	p.metrics = metrics
	p.labels = labels
	mtrMutex.Unlock()

	evictMTRDescriptors(active)

	if len(metrics) > 0 {
		ch <- prometheus.MustNewConstMetric(mtrStateDesc, prometheus.GaugeValue, 1)
	} else {
		ch <- prometheus.MustNewConstMetric(mtrStateDesc, prometheus.GaugeValue, 0)
	}

	reverseDNS := p.Monitor.ReverseDNS()
	asnLookup := p.Monitor.ASNLookup()
	for target, metric := range metrics {
		descs := getMTRDescriptors(target, prometheus.Labels(labels[target]), reverseDNS, asnLookup)

		// hops metric uses the base [name, target] label set.
		ch <- prometheus.MustNewConstMetric(descs.hops, prometheus.GaugeValue, float64(len(metric.Hops)), target, metric.DestAddr)

		// rtt and snt* metrics share a single reused label slice; MustNewConstMetric
		// copies label values synchronously, so reusing the backing array is safe.
		rttLabels := make([]string, 5, 7)
		rttLabels[0], rttLabels[1] = target, metric.DestAddr
		if reverseDNS {
			rttLabels = append(rttLabels, "")
		}
		if asnLookup {
			rttLabels = append(rttLabels, "")
		}
		typeIdx := len(rttLabels) - 1
		setHop := func(ttl, addr, name, asn string) {
			rttLabels[2], rttLabels[3] = ttl, addr
			i := 4
			if reverseDNS {
				rttLabels[i] = name
				i++
			}
			if asnLookup {
				rttLabels[i] = asn
			}
		}

		for _, hop := range metric.Hops {
			setHop(strconv.Itoa(hop.TTL), hop.AddressTo, hop.AddressName, hop.ASN)
			rttLabels[typeIdx] = "last"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.LastTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "sum"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.SumTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "best"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.BestTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "mean"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.AvgTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "worst"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.WorstTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "usd"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.UncorrectedSDTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "csd"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.CorrectedSDTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "range"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, hop.RangeTime.Seconds(), rttLabels...)
			rttLabels[typeIdx] = "loss"
			ch <- prometheus.MustNewConstMetric(descs.rtt, prometheus.GaugeValue, float64(hop.Loss), rttLabels...)
		}

		sntLabels := rttLabels[:typeIdx]
		for ttl, summary := range metric.HopSummaryMap {
			ttlNum, _, _ := strings.Cut(ttl, "_")
			setHop(ttlNum, summary.AddressTo, summary.AddressName, summary.ASN)
			ch <- prometheus.MustNewConstMetric(descs.snt, prometheus.CounterValue, float64(summary.Snt), sntLabels...)
			ch <- prometheus.MustNewConstMetric(descs.sntFail, prometheus.CounterValue, float64(summary.SntFail), sntLabels...)
			ch <- prometheus.MustNewConstMetric(descs.sntTime, prometheus.CounterValue, summary.SntTime.Seconds(), sntLabels...)
		}
	}
	ch <- prometheus.MustNewConstMetric(mtrTargetsDesc, prometheus.GaugeValue, float64(len(metrics)))
}
