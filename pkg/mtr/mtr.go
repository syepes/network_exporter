package mtr

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/syepes/network_exporter/pkg/common"
	"github.com/syepes/network_exporter/pkg/icmp"
	"github.com/syepes/network_exporter/pkg/tcp"
)

// reverseLookupTimeout bounds a single hop reverse DNS lookup so an
// unresponsive resolver cannot stall a probe or a console print.
const reverseLookupTimeout = 2 * time.Second

// ReverseLookupAddr returns the first PTR name for addr without the trailing
// dot. It returns "" when the lookup fails or has no result.
func ReverseLookupAddr(addr string) string {
	ctx, cancel := context.WithTimeout(context.Background(), reverseLookupTimeout)
	defer cancel()
	names, err := net.DefaultResolver.LookupAddr(ctx, addr)
	if err != nil || len(names) == 0 {
		return ""
	}
	return strings.TrimSuffix(names[0], ".")
}

// asnQueryDomain returns the Team Cymru DNS TXT query name for addr, or "" for
// invalid or non-public IPs.
func asnQueryDomain(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return ""
	}
	if ip4 := ip.To4(); ip4 != nil {
		return fmt.Sprintf("%d.%d.%d.%d.origin.asn.cymru.com", ip4[3], ip4[2], ip4[1], ip4[0])
	}
	ip6 := ip.To16()
	var b strings.Builder
	for i := len(ip6) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "%x.%x.", ip6[i]&0x0f, ip6[i]>>4)
	}
	b.WriteString("origin6.asn.cymru.com")
	return b.String()
}

// parseASNTXT extracts the first ASN from a Team Cymru TXT record
// ("ASN | Prefix | CC | Registry | Allocated") formatted as "AS<num>".
func parseASNTXT(txt string) string {
	first, _, _ := strings.Cut(txt, "|")
	fields := strings.Fields(first)
	if len(fields) == 0 {
		return ""
	}
	return "AS" + fields[0]
}

// LookupASN returns the origin ASN (e.g. "AS15169") for addr via Team Cymru DNS
// TXT lookup, or "" when the lookup fails or addr is not a public IP.
func LookupASN(addr string) string {
	query := asnQueryDomain(addr)
	if query == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), reverseLookupTimeout)
	defer cancel()
	txts, err := net.DefaultResolver.LookupTXT(ctx, query)
	if err != nil || len(txts) == 0 {
		return ""
	}
	return parseASNTXT(txts[0])
}

// Mtr Return traceroute object
func Mtr(addr string, srcAddr string, maxHops int, firstTTL int, count int, timeout time.Duration, icmpID int, payloadSize int, protocol string, port string, ipv6 bool) (*MtrResult, error) {
	var out MtrResult
	var err error

	options := MtrOptions{}
	options.SetMaxHops(maxHops)
	options.SetFirstTTL(firstTTL)
	options.SetCount(count)
	options.SetTimeout(timeout)

	out, err = runMtr(addr, srcAddr, icmpID, &options, payloadSize, protocol, port, ipv6)

	if err == nil {
		if len(out.Hops) == 0 {
			return &out, fmt.Errorf("MTR Expected at least one hop")
		}
	} else {
		return &out, fmt.Errorf("MTR Failed due to an error: %v", err)
	}

	return &out, nil
}

// MtrString Console print traceroute operation
func MtrString(addr string, srcAddr string, maxHops int, firstTTL int, count int, timeout time.Duration, icmpID int, payloadSize int, protocol string, port string, ipv6 bool) (result string, err error) {
	options := MtrOptions{}
	options.SetMaxHops(maxHops)
	options.SetFirstTTL(firstTTL)
	options.SetCount(count)
	options.SetTimeout(timeout)

	var out MtrResult
	var buffer bytes.Buffer
	buffer.WriteString(fmt.Sprintf("Start: %v, DestAddr: %v\n", time.Now().Format("2006-01-02 15:04:05"), addr))

	out, err = runMtr(addr, srcAddr, icmpID, &options, payloadSize, protocol, port, ipv6)

	if err == nil {
		if len(out.Hops) == 0 {
			buffer.WriteString("Expected at least one hop\n")
			return buffer.String(), nil
		}
	} else {
		buffer.WriteString(fmt.Sprintf("Failed due to an error: %v\n", err))
		return buffer.String(), err
	}

	buffer.WriteString(fmt.Sprintf("%-3v %-48v  %10v%c  %10v  %10v  %10v  %10v  %10v\n", "", "HOST", "Loss", '%', "Snt", "Last", "Avg", "Best", "Worst"))

	// Format the output of mtr according to the original linux mtr result
	var hopStr string
	var lastHop int
	for index, hop := range out.Hops {
		if hop.Success {
			if hopStr != "" {
				buffer.WriteString(hopStr)
				hopStr = ""
			}

			// Show the hop like mtr -b: "name (ip)" when a name is known, else the IP.
			hostStr := hop.AddressTo
			name := hop.AddressName
			if name == "" {
				name = ReverseLookupAddr(hop.AddressTo)
			}
			if name != "" {
				hostStr = fmt.Sprintf("%v (%v)", name, hop.AddressTo)
			}

			buffer.WriteString(fmt.Sprintf("%-3d %-48v  %10.1f%c  %10v  %10.2f  %10.2f  %10.2f  %10.2f\n", hop.TTL, hostStr, hop.Loss, '%', hop.Snt, common.Time2Float(hop.LastTime), common.Time2Float(hop.AvgTime), common.Time2Float(hop.BestTime), common.Time2Float(hop.WorstTime)))
			lastHop = hop.TTL
		} else {
			if index != len(out.Hops)-1 {
				hopStr += fmt.Sprintf("%-3d %-48v  %10.1f%c  %10v  %10.2f  %10.2f  %10.2f  %10.2f\n", hop.TTL, "???", float32(100), '%', int(0), float32(0), float32(0), float32(0), float32(0))
			} else {
				lastHop++
				buffer.WriteString(fmt.Sprintf("%-3d %-48v\n", lastHop, "???"))
			}
		}
	}

	return buffer.String(), nil
}

// MTR
func runMtr(destAddr string, srcAddr string, icmpID int, options *MtrOptions, payloadSize int, protocol string, port string, ipv6 bool) (result MtrResult, err error) {
	result.Hops = []common.IcmpHop{}
	result.DestAddr = destAddr

	// Avoid collisions/interference caused by multiple coroutines initiating mtr
	pid := icmpID
	timeout := options.Timeout()
	mtrReturns := make([]*MtrReturn, options.MaxHops()+1)

	// Verify data packets
	seq := 0
	firstTTL := options.FirstTTL()
	for snt := 0; snt < options.Count(); snt++ {
		for ttl := firstTTL; ttl <= options.MaxHops(); ttl++ {
			if mtrReturns[ttl] == nil {
				// Successful samples per hop are bounded by the probe count;
				// preallocate to avoid incremental slice growth across cycles.
				mtrReturns[ttl] = &MtrReturn{ttl: ttl, host: "unknown", succSum: 0, success: false, lastTime: time.Duration(0), sumTime: time.Duration(0), bestTime: time.Duration(0), worstTime: time.Duration(0), avgTime: time.Duration(0), allTime: make([]time.Duration, 0, options.Count())}
			}

			var hopReturn common.IcmpReturn
			var err error

			// Use TCP or ICMP based on protocol
			if protocol == "tcp" {
				hopReturn, err = tcp.Traceroute(destAddr, port, srcAddr, ttl, timeout, ipv6)
			} else {
				hopReturn, err = icmp.Icmp(destAddr, srcAddr, ttl, pid, timeout, seq, payloadSize, ipv6)
			}
			seq++
			if err != nil || !hopReturn.Success {
				continue
			}

			mtrReturns[ttl].host = hopReturn.Addr
			mtrReturns[ttl].lastTime = hopReturn.Elapsed
			mtrReturns[ttl].allTime = append(mtrReturns[ttl].allTime, hopReturn.Elapsed)
			mtrReturns[ttl].succSum = mtrReturns[ttl].succSum + 1
			if mtrReturns[ttl].worstTime == time.Duration(0) || hopReturn.Elapsed > mtrReturns[ttl].worstTime {
				mtrReturns[ttl].worstTime = hopReturn.Elapsed
			}
			if mtrReturns[ttl].bestTime == time.Duration(0) || hopReturn.Elapsed < mtrReturns[ttl].bestTime {
				mtrReturns[ttl].bestTime = hopReturn.Elapsed
			}
			mtrReturns[ttl].sumTime += hopReturn.Elapsed
			mtrReturns[ttl].avgTime = mtrReturns[ttl].sumTime / time.Duration(mtrReturns[ttl].succSum)
			mtrReturns[ttl].success = true

			if common.IsEqualIP(hopReturn.Addr, destAddr) {
				break
			}
		}
	}

	result.Hops = aggregateHops(mtrReturns, firstTTL, options.Count(), destAddr)

	// fmt.Printf("Mtr.result %+v\n", result)
	return result, nil
}

// aggregateHops folds the per-TTL probe results (indexed by TTL) into the ordered
// list of hops. It starts at firstTTL because the probe loop only initializes
// entries from the configured first TTL onwards; indices below firstTTL are never
// probed and remain nil, so they are skipped rather than being treated as the end
// of the path. A nil entry at or above firstTTL marks the end of the probed range
// (beyond the discovered path, or the un-probed MaxHops index) and stops the walk.
func aggregateHops(mtrReturns []*MtrReturn, firstTTL int, count int, destAddr string) []common.IcmpHop {
	hops := []common.IcmpHop{}
	for index, mtrReturn := range mtrReturns {
		// Skip the synthetic index 0 and every index below the configured first
		// TTL (those entries are never probed and remain nil).
		if index < firstTTL {
			continue
		}

		// A nil entry marks the end of the probed range; stop here.
		if mtrReturn == nil {
			break
		}

		hop := common.IcmpHop{TTL: mtrReturn.ttl, Snt: count}
		// The first reported hop has no predecessor within the probed range
		// (indices below firstTTL are nil), so it references its own host.
		if index == firstTTL {
			hop.AddressFrom = mtrReturn.host
		} else {
			hop.AddressFrom = mtrReturns[index-1].host
		}
		hop.AddressTo = mtrReturn.host
		hop.Success = mtrReturn.success
		hop.LastTime = mtrReturn.lastTime
		hop.SumTime = mtrReturn.sumTime
		hop.AvgTime = mtrReturn.avgTime
		hop.BestTime = mtrReturn.bestTime
		hop.WorstTime = mtrReturn.worstTime
		stats := common.ComputeTimeStats(mtrReturn.allTime)
		hop.UncorrectedSDTime = stats.UncorrectedSD
		hop.CorrectedSDTime = stats.CorrectedSD
		hop.RangeTime = stats.Range

		failSum := count - mtrReturn.succSum
		hop.SntFail = failSum
		loss := (float64)(failSum) / (float64)(count)
		hop.Loss = float64(loss)

		hops = append(hops, hop)

		if common.IsEqualIP(hop.AddressTo, destAddr) {
			break
		}
	}
	return hops
}
