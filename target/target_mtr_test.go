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

// TestResolveHopNamesCachesPerTarget verifies that each hop IP is looked up
// once per TTL (not on every probe cycle), that the name is written to the hop,
// that non-IP hops and disabled reverseDNS skip lookups, and that a cached miss
// is not retried on the next cycle.
func TestResolveHopNamesCachesPerTarget(t *testing.T) {
	calls := map[string]int{}
	tgt := &MTR{
		reverseDNS:  true,
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
		hopNameTTL:  time.Minute,
		lookupHopName: func(ip string) string {
			calls[ip]++
			if ip == "10.0.0.1" {
				return "hop1.example.net"
			}
			return ""
		},
	}

	for i := 0; i < 3; i++ {
		data := hopResult("10.0.0.9",
			common.IcmpHop{TTL: 1, AddressTo: "10.0.0.1", Snt: 1},
			common.IcmpHop{TTL: 2, AddressTo: "10.0.0.2", Snt: 1},
			common.IcmpHop{TTL: 3, AddressTo: "unknown", Snt: 1},
		)
		tgt.resolveHopNames(data)
		tgt.Lock()
		tgt.mergeHops(data)
		tgt.Unlock()

		if data.Hops[0].AddressName != "hop1.example.net" {
			t.Fatalf("cycle %d: hop 1 name = %q", i, data.Hops[0].AddressName)
		}
		if data.Hops[1].AddressName != "" {
			t.Fatalf("cycle %d: hop 2 name = %q, want empty", i, data.Hops[1].AddressName)
		}
		if data.Hops[2].AddressName != "" {
			t.Fatalf("cycle %d: unknown hop name = %q, want empty", i, data.Hops[2].AddressName)
		}
	}
	if calls["10.0.0.1"] != 1 || calls["10.0.0.2"] != 1 || calls["unknown"] != 0 {
		t.Fatalf("expected one lookup per valid IP and zero for unknown, got %v", calls)
	}
	if s := tgt.result.HopSummaryMap["1_10.0.0.1"]; s == nil || s.AddressName != "hop1.example.net" {
		t.Fatalf("summary name not propagated: %+v", s)
	}

	disabled := &MTR{
		reverseDNS: false,
		lookupHopName: func(ip string) string {
			t.Fatalf("unexpected reverse DNS lookup for %q when disabled", ip)
			return ""
		},
	}
	disabled.resolveHopNames(hopResult("10.0.0.9", common.IcmpHop{TTL: 1, AddressTo: "10.0.0.1", Snt: 1}))
}

func TestResolveHopASNsCachesPerTarget(t *testing.T) {
	calls := map[string]int{}
	tgt := &MTR{
		asnLookup:   true,
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
		hopNameTTL:  time.Minute,
		lookupHopASN: func(ip string) string {
			calls[ip]++
			if ip == "8.8.8.8" {
				return "AS15169"
			}
			return ""
		},
	}

	for i := 0; i < 3; i++ {
		data := hopResult("8.8.8.8",
			common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8", Snt: 1},
			common.IcmpHop{TTL: 2, AddressTo: "unknown", Snt: 1},
		)
		tgt.resolveHopASNs(data)
		tgt.Lock()
		tgt.mergeHops(data)
		tgt.Unlock()

		if data.Hops[0].ASN != "AS15169" || data.Hops[1].ASN != "" {
			t.Fatalf("cycle %d: unexpected ASNs %+v", i, data.Hops)
		}
	}
	if calls["8.8.8.8"] != 1 || calls["unknown"] != 0 {
		t.Fatalf("expected one lookup for valid IP and zero for unknown, got %v", calls)
	}
	if s := tgt.result.HopSummaryMap["1_8.8.8.8"]; s == nil || s.ASN != "AS15169" {
		t.Fatalf("summary ASN not propagated: %+v", s)
	}

	disabled := &MTR{
		asnLookup: false,
		lookupHopASN: func(ip string) string {
			t.Fatalf("unexpected ASN lookup for %q when disabled", ip)
			return ""
		},
	}
	disabled.resolveHopASNs(hopResult("8.8.8.8", common.IcmpHop{TTL: 1, AddressTo: "8.8.8.8", Snt: 1}))
}

// TestResolveHopNamesConcurrent exercises overlapping probe goroutines
// (resolveHopNames + mergeHops with short TTL expiry) alongside concurrent
// Compute() snapshots to catch any data races on hopNames or result.
func TestResolveHopNamesConcurrent(t *testing.T) {
	tgt := &MTR{
		reverseDNS:  true,
		asnLookup:   true,
		result:      &mtr.MtrResult{HopSummaryMap: map[string]*common.IcmpSummary{}},
		hopLastSeen: map[string]uint64{},
		hopNameTTL:  time.Millisecond,
		lookupHopName: func(ip string) string {
			return "host-" + ip
		},
		lookupHopASN: func(ip string) string {
			return "AS64512"
		},
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				ip := "10.0.0." + strconv.Itoa((id+i)%8+1)
				data := hopResult("10.0.0.9", common.IcmpHop{TTL: 1, AddressTo: ip, Snt: 1})
				tgt.resolveHopNames(data)
				tgt.resolveHopASNs(data)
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
