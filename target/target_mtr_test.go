package target

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/syepes/network_exporter/pkg/common"
	"github.com/syepes/network_exporter/pkg/mtr"
)

// TestMTRComputeSnapshotIsolation reproduces the fatal MTR map race: the probe
// goroutine mutates the target's live HopSummaryMap in place while the collector
// iterates the result returned by Compute(). If Compute() returned the live
// pointer, this would trigger the unrecoverable "concurrent map read and map
// write" runtime error and crash the test binary. With the deep-copy snapshot
// the reader only ever touches its own copy, so the test completes cleanly
// (also verified under -race).
func TestMTRComputeSnapshotIsolation(t *testing.T) {
	tgt := &MTR{
		result: &mtr.MtrResult{
			DestAddr:      "10.0.0.9",
			Hops:          []common.IcmpHop{{TTL: 1, AddressTo: "10.0.0.1"}},
			HopSummaryMap: map[string]*common.IcmpSummary{},
		},
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Writer: mimic mtr()'s in-place accumulation, guarded by the write lock.
	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			tgt.Lock()
			key := strconv.Itoa(i%16) + "_10.0.0.1"
			s := tgt.result.HopSummaryMap[key]
			if s == nil {
				s = &common.IcmpSummary{AddressTo: "10.0.0.1"}
				tgt.result.HopSummaryMap[key] = s
			}
			s.Snt++
			s.SntFail++
			tgt.result.Hops = append(tgt.result.Hops[:1], common.IcmpHop{TTL: i % 16, AddressTo: "10.0.0.1"})
			tgt.Unlock()
			i++
		}
	}()

	// Reader: mimic the collector, which ranges the returned result with no
	// target lock held.
	for r := 0; r < 2000; r++ {
		snap := tgt.Compute()
		if snap == nil {
			continue
		}
		total := 0
		for _, s := range snap.HopSummaryMap {
			total += s.Snt + s.SntFail
		}
		for range snap.Hops {
			total++
		}
		_ = total
	}

	close(stop)
	wg.Wait()
}

// newMergeTarget builds a minimal MTR target suitable for exercising mergeHops
// directly (no goroutine, no network).
func newMergeTarget() *MTR {
	return &MTR{
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
	}
}

func hopResult(dst string, hops ...common.IcmpHop) *mtr.MtrResult {
	return &mtr.MtrResult{DestAddr: dst, Hops: hops}
}

func TestResolveHopsCachesPerTarget(t *testing.T) {
	nameCalls := map[string]int{}
	asnCalls := map[string]int{}
	lookupName := func(ip string) string {
		nameCalls[ip]++
		if ip == "8.8.8.8" {
			return "dns.google"
		}
		return ""
	}
	lookupASN := func(ip string) string {
		asnCalls[ip]++
		if ip == "8.8.8.8" {
			return "AS15169"
		}
		return ""
	}

	tgt := &MTR{
		reverseDNS:  true,
		asnLookup:   true,
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
	}

	for i := 0; i < 3; i++ {
		data := hopResult("8.8.8.8",
			common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8", Snt: 1},
			common.IcmpHop{TTL: 2, AddressTo: "10.0.0.2", Snt: 1},
			common.IcmpHop{TTL: 3, AddressTo: "unknown", Snt: 1},
		)
		tgt.resolveHops(data, time.Minute, lookupName, lookupASN)
		tgt.Lock()
		tgt.mergeHops(data)
		tgt.Unlock()

		if data.Hops[0].AddressName != "dns.google" || data.Hops[0].ASN != "AS15169" {
			t.Fatalf("cycle %d: hop 1 = %+v", i, data.Hops[0])
		}
		if data.Hops[1].AddressName != "" || data.Hops[1].ASN != "" || data.Hops[2].AddressName != "" || data.Hops[2].ASN != "" {
			t.Fatalf("cycle %d: unexpected miss/unknown values: %+v", i, data.Hops[1:])
		}
	}
	if nameCalls["8.8.8.8"] != 1 || nameCalls["10.0.0.2"] != 1 || nameCalls["unknown"] != 0 {
		t.Fatalf("unexpected reverse DNS call counts: %v", nameCalls)
	}
	if asnCalls["8.8.8.8"] != 1 || asnCalls["10.0.0.2"] != 1 || asnCalls["unknown"] != 0 {
		t.Fatalf("unexpected ASN call counts: %v", asnCalls)
	}
	if s := tgt.result.HopSummaryMap["1_8.8.8.8"]; s == nil || s.AddressName != "dns.google" || s.ASN != "AS15169" {
		t.Fatalf("summary metadata not propagated: %+v", s)
	}

	unexpected := func(ip string) string {
		t.Fatalf("unexpected lookup for %q when disabled", ip)
		return ""
	}
	(&MTR{}).resolveHops(hopResult("8.8.8.8", common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8"}), time.Minute, unexpected, unexpected)
	(&MTR{reverseDNS: true}).resolveHops(hopResult("8.8.8.8", common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8"}), time.Minute, lookupName, unexpected)
	(&MTR{asnLookup: true}).resolveHops(hopResult("8.8.8.8", common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8"}), time.Minute, unexpected, lookupASN)
}

// TestResolveHopsConcurrent exercises overlapping probe goroutines
// (resolveHops + mergeHops with short TTL expiry) alongside concurrent
// Compute() snapshots to catch any data races on hop caches or result.
func TestResolveHopsConcurrent(t *testing.T) {
	tgt := &MTR{
		reverseDNS:  true,
		asnLookup:   true,
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
	}
	lookupName := func(ip string) string { return "host-" + ip }
	lookupASN := func(string) string { return "AS64512" }

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ip := "10.0.0." + strconv.Itoa((id+i)%8+1)
				data := hopResult("10.0.0.9", common.IcmpHop{TTL: 1, AddressTo: ip, Snt: 1})
				tgt.resolveHops(data, time.Millisecond, lookupName, lookupASN)
				tgt.Lock()
				tgt.mergeHops(data)
				tgt.Unlock()
			}
		}(g)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			snap := tgt.Compute()
			if snap == nil {
				continue
			}
			for _, h := range snap.Hops {
				_ = h.AddressName
				_ = h.ASN
			}
			for _, s := range snap.HopSummaryMap {
				_ = s.AddressName
				_ = s.ASN
			}
		}
	}()
	wg.Wait()
}

// TestMergeHopsAccumulatesMonotonically verifies that a hop seen every cycle has
// its cumulative counters summed rather than reset, so the exported counters stay
// monotonic.
func TestMergeHopsAccumulatesMonotonically(t *testing.T) {
	tgt := newMergeTarget()
	hop := common.IcmpHop{TTL: 1, AddressFrom: "10.0.0.254", AddressTo: "10.0.0.1", Snt: 5, SntFail: 1}

	for i := 0; i < 3; i++ {
		tgt.Lock()
		tgt.mergeHops(hopResult("10.0.0.9", hop))
		tgt.Unlock()
	}

	s := tgt.result.HopSummaryMap["1_10.0.0.1"]
	if s == nil {
		t.Fatalf("hop summary missing after repeated cycles")
	}
	if s.Snt != 15 {
		t.Fatalf("Snt = %d, want 15 (5 x 3 cycles)", s.Snt)
	}
	if s.SntFail != 3 {
		t.Fatalf("SntFail = %d, want 3", s.SntFail)
	}
}

// TestMergeHopsAgesOutStaleHops verifies that a hop which stops appearing (e.g.
// after a route change) is pruned from both the summary map and the last-seen
// bookkeeping once it has been absent for more than hopRetentionCycles, while a
// hop that keeps responding is retained.
func TestMergeHopsAgesOutStaleHops(t *testing.T) {
	tgt := newMergeTarget()
	stable := common.IcmpHop{TTL: 1, AddressTo: "10.0.0.1", Snt: 1}
	transient := common.IcmpHop{TTL: 2, AddressTo: "10.0.0.2", Snt: 1}

	// Cycle 1: both hops present.
	tgt.Lock()
	tgt.mergeHops(hopResult("10.0.0.9", stable, transient))
	tgt.Unlock()

	if _, ok := tgt.result.HopSummaryMap["2_10.0.0.2"]; !ok {
		t.Fatalf("transient hop should be present after first cycle")
	}

	// Subsequent cycles: only the stable hop responds. The transient hop must
	// survive until it has been absent for more than hopRetentionCycles, then be
	// pruned from both maps.
	for i := uint64(0); i < hopRetentionCycles+1; i++ {
		tgt.Lock()
		tgt.mergeHops(hopResult("10.0.0.9", stable))
		tgt.Unlock()
	}

	if _, ok := tgt.result.HopSummaryMap["1_10.0.0.1"]; !ok {
		t.Fatalf("stable hop was pruned but should be retained")
	}
	if _, ok := tgt.result.HopSummaryMap["2_10.0.0.2"]; ok {
		t.Fatalf("transient hop was not aged out of HopSummaryMap")
	}
	if _, ok := tgt.hopLastSeen["2_10.0.0.2"]; ok {
		t.Fatalf("transient hop was not aged out of hopLastSeen bookkeeping")
	}
}
