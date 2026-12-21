//go:build integration

package icmp

import (
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// Run with CAP_NET_RAW inside a disposable loopback namespace. A timeout on
// one probe must not reset the shared read deadline for all the other targets.
func TestIndependentIPv4Probes(t *testing.T) {
	const source = "127.0.0.1"
	key := probeKey{netip.MustParseAddr("127.0.0.2"), 42, 1}
	held := &waiter{result: make(chan reply, 1)}
	r, err := register(source, key, held)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := register(source, key, held); err == nil {
		t.Fatal("duplicate probe replaced a live callback")
	}
	second := probeKey{netip.MustParseAddr("127.0.0.3"), 42, 1}
	shared, err := register(source, second, &waiter{result: make(chan reply, 1)})
	if err != nil {
		t.Fatal(err)
	}
	if shared.conn != r.conn {
		t.Error("overlapping probes bound to the same source opened separate sockets")
	}
	shared.unregister(source, second)

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			dst := &net.IPAddr{IP: net.IPv4(127, 0, 0, byte(i+2))}
			timeout := 2 * time.Second
			if i%2 == 0 {
				timeout = 0
			}
			hop, err := icmpIpv4(source, dst, 1+i%4, 43, timeout, i, 56)
			if timeout == 0 {
				if err == nil || hop.Success {
					t.Errorf("expired probe succeeded: %+v", hop)
				}
			} else if err != nil || !hop.Success || hop.Addr != dst.String() {
				t.Errorf("probe %s: %+v, %v", dst, hop, err)
			}
		})
	}
	wg.Wait()
	r.unregister(source, key)
	if err := r.conn.SetReadDeadline(time.Now()); err == nil {
		t.Fatal("last probe left an idle socket open")
	}
}
