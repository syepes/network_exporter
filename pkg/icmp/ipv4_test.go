package icmp

import (
	"encoding/binary"
	"net/netip"
	"testing"

	"golang.org/x/net/ipv4"
)

func TestIPv4ReplyDispatch(t *testing.T) {
	dst := netip.MustParseAddr("192.0.2.1")
	router := netip.MustParseAddr("192.0.2.254")
	other := netip.MustParseAddr("192.0.2.2")
	echo := []byte{0, 0, 0, 0, 0, 7, 0, 3, 1, 2, 3, 4}
	quote := make([]byte, 8+24+8) // include IPv4 options, no quoted echo payload
	quote[0], quote[8], quote[17] = byte(ipv4.ICMPTypeTimeExceeded), 0x46, 1
	copy(quote[24:], dst.AsSlice())
	quote[32] = byte(ipv4.ICMPTypeEcho)
	binary.BigEndian.PutUint16(quote[36:], 7)
	binary.BigEndian.PutUint16(quote[38:], 3)

	for _, tc := range []struct {
		name string
		data []byte
		peer netip.Addr
		want bool
	}{
		{"direct echo", echo, dst, true},
		{"quoted hop", quote, router, true},
		{"different destination", echo, other, false},
		{"wrong payload", echo[:10], dst, false},
		{"truncated router quote", quote[:39], router, false},
		{"truncated echo", echo[:4], dst, false},
		{"not a reply", []byte{8, 0, 0, 0, 0, 7, 0, 3}, dst, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &waiter{payload: echo[8:], result: make(chan reply, 1)}
			wrong := &waiter{payload: echo[8:], result: make(chan reply, 1)}
			r := receiver{pending: map[probeKey]*waiter{
				{dst, 7, 3}: w, {dst, 8, 3}: wrong, {dst, 7, 4}: wrong,
			}}
			r.dispatch(tc.data, tc.peer)
			r.dispatch(tc.data, tc.peer) // duplicate must not stall the next target
			select {
			case got := <-w.result:
				if !tc.want || got.peer != tc.peer || got.err != nil {
					t.Fatalf("unexpected reply: %+v", got)
				}
			default:
				if tc.want {
					t.Fatal("matching probe did not receive a reply")
				}
			}
			select {
			case got := <-wrong.result:
				t.Fatalf("reply delivered to a different probe: %+v", got)
			default:
			}
		})
	}
}
