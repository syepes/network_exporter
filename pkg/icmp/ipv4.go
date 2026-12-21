package icmp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/syepes/network_exporter/pkg/common"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// Linux delivers each incoming ICMP message to every matching raw socket.
// Share one reader across overlapping probes bound to the same source IP.
var sockets = struct {
	sync.Mutex // protects both the registry and pending maps, never held while waiting for replies
	bySource   map[string]*receiver
}{bySource: make(map[string]*receiver)}

type receiver struct {
	conn    *icmp.PacketConn
	writeMu sync.Mutex // TTL and write deadline are socket-wide
	pending map[probeKey]*waiter
}

type probeKey struct {
	dst     netip.Addr
	id, seq uint16
}

type waiter struct {
	payload []byte
	result  chan reply
}

type reply struct {
	peer netip.Addr
	err  error
}

func register(source string, key probeKey, w *waiter) (*receiver, error) {
	sockets.Lock()
	defer sockets.Unlock()
	r := sockets.bySource[source]
	if r == nil {
		conn, err := icmp.ListenPacket("ip4:icmp", source)
		if err != nil {
			return nil, fmt.Errorf("listen on %s: %w", source, err)
		}
		r = &receiver{conn: conn, pending: make(map[probeKey]*waiter)}
		sockets.bySource[source] = r
		go r.readLoop(source)
	}
	if _, exists := r.pending[key]; exists {
		return nil, fmt.Errorf("duplicate active ICMP probe: %v", key)
	}
	r.pending[key] = w
	return r, nil
}

func (r *receiver) unregister(source string, key probeKey) {
	sockets.Lock()
	delete(r.pending, key)
	last := len(r.pending) == 0
	if last && sockets.bySource[source] == r {
		delete(sockets.bySource, source)
	}
	sockets.Unlock()
	if last {
		r.conn.Close() // unblocks ReadFrom, including after timeout or write failure
	}
}

// An intermediate router may quote only the original IP header and eight
// bytes of ICMP. Those include the identifier and sequence, not the payload.
func replyKey(b []byte, peer netip.Addr) (probeKey, bool) {
	if len(b) < 8 {
		return probeKey{}, false
	}
	dst := peer
	switch ipv4.ICMPType(b[0]) {
	case ipv4.ICMPTypeEchoReply:
	case ipv4.ICMPTypeTimeExceeded:
		ip := b[8:]
		if len(ip) < ipv4.HeaderLen || ip[0]>>4 != 4 || ip[9] != protocolICMP {
			return probeKey{}, false
		}
		hlen := int(ip[0]&15) * 4
		if hlen < ipv4.HeaderLen || len(ip) < hlen+8 || ip[hlen] != byte(ipv4.ICMPTypeEcho) {
			return probeKey{}, false
		}
		dst = netip.AddrFrom4([4]byte(ip[16:20]))
		b = ip[hlen:]
	default:
		return probeKey{}, false
	}
	return probeKey{dst, binary.BigEndian.Uint16(b[4:]), binary.BigEndian.Uint16(b[6:])}, true
}

func (r *receiver) readLoop(source string) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := r.conn.ReadFrom(buf)
		if err != nil {
			sockets.Lock()
			if sockets.bySource[source] == r {
				delete(sockets.bySource, source)
			}
			for _, w := range r.pending {
				w.deliver(reply{err: err})
			}
			sockets.Unlock()
			return
		}
		ip, ok := addr.(*net.IPAddr)
		if !ok {
			continue
		}
		peer, ok := netip.AddrFromSlice(ip.IP)
		if ok {
			r.dispatch(buf[:n], peer.Unmap())
		}
	}
}

func (r *receiver) dispatch(b []byte, peer netip.Addr) {
	key, ok := replyKey(b, peer)
	if !ok {
		return
	}
	sockets.Lock()
	w := r.pending[key]
	sockets.Unlock()
	if w != nil && (b[0] != byte(ipv4.ICMPTypeEchoReply) || bytes.Equal(b[8:], w.payload)) {
		w.deliver(reply{peer: peer})
	}
}

// A late or duplicate response must never block the shared reader.
func (w *waiter) deliver(v reply) {
	select {
	case w.result <- v:
	default:
	}
}

func (r *receiver) send(dst *net.IPAddr, packet []byte, ttl int, deadline time.Time) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if err := r.conn.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("set ICMP write deadline: %w", err)
	}
	if err := r.conn.IPv4PacketConn().SetTTL(ttl); err != nil {
		return fmt.Errorf("set ICMP TTL: %w", err)
	}
	if _, err := r.conn.WriteTo(packet, dst); err != nil {
		return fmt.Errorf("send ICMP echo: %w", err)
	}
	return nil
}

func icmpIpv4(source string, dst *net.IPAddr, ttl, id int, timeout time.Duration, seq, payloadSize int) (common.IcmpReturn, error) {
	var hop common.IcmpReturn
	start := time.Now()
	ip, ok := netip.AddrFromSlice(dst.IP)
	if !ok || !ip.Unmap().Is4() || payloadSize < 0 || payloadSize > 65507 {
		return hop, fmt.Errorf("invalid IPv4 echo destination or size: %s, %d", dst, payloadSize)
	}
	payload := make([]byte, payloadSize)
	var prefix [4]byte
	binary.LittleEndian.PutUint32(prefix[:], uint32(seq))
	for i := copy(payload, prefix[:]); i < len(payload); i++ {
		payload[i] = 'x'
	}
	msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: id, Seq: seq, Data: payload}}
	packet, err := msg.Marshal(nil)
	if err != nil {
		return hop, fmt.Errorf("marshal IPv4 echo: %w", err)
	}
	key := probeKey{ip.Unmap(), uint16(id), uint16(seq)}
	w := &waiter{payload: payload, result: make(chan reply, 1)}
	r, err := register(source, key, w)
	if err != nil {
		return hop, err
	}
	defer r.unregister(source, key)
	deadline := start.Add(timeout)
	if err := r.send(dst, packet, ttl, deadline); err != nil {
		return hop, err
	}
	// Read deadlines on the socket would cancel unrelated probes.
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case v := <-w.result:
		if v.err != nil {
			return hop, fmt.Errorf("receive IPv4 echo: %w", v.err)
		}
		return common.IcmpReturn{Success: true, Addr: v.peer.String(), Elapsed: time.Since(start)}, nil
	case <-timer.C:
		return hop, os.ErrDeadlineExceeded
	}
}
