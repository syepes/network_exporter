package monitor

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/syepes/network_exporter/config"
	"github.com/syepes/network_exporter/pkg/common"
)

// reloadFixture loads a config file and reloads it with other content. The hosts
// are IP addresses and nothing waits for a probe, so no network is needed.
type reloadFixture struct {
	t    *testing.T
	path string
	log  *slog.Logger
	sc   *config.SafeConfig
}

func newReloadFixture(t *testing.T, body string) *reloadFixture {
	t.Helper()
	f := &reloadFixture{
		t:    t,
		path: filepath.Join(t.TempDir(), "network_exporter.yml"),
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		sc:   &config.SafeConfig{Cfg: &config.Config{}},
	}
	f.load(body)
	return f
}

func (f *reloadFixture) load(body string) {
	f.t.Helper()
	// The long interval keeps the first probes, which start after a delay of up
	// to 10% of it, outside of the test.
	body = "icmp: {interval: 24h}\nmtr: {interval: 24h, protocol: tcp}\ntcp: {interval: 24h}\nhttp_get: {interval: 24h}\ntargets:\n" + body
	if err := os.WriteFile(f.path, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := f.sc.ReloadConfig(f.log, f.path, nil); err != nil {
		f.t.Fatal(err)
	}
}

func TestReloadAppliesChangedTargets(t *testing.T) {
	resolver := &config.Resolver{Resolver: net.DefaultResolver, Timeout: 1e9}

	f := newReloadFixture(t, `
  - {name: ping, host: 192.0.2.1, type: ICMP, labels: {dc: old}}
  - {name: ping-same, host: 192.0.2.1, type: ICMP, labels: {dc: old}}
  - {name: mtr, host: "192.0.2.1:80", type: MTR}
  - {name: mtr-host, host: "192.0.2.1:80", type: MTR}
  - {name: mtr-same, host: "192.0.2.1:80", type: MTR}
  - {name: tcp, host: "192.0.2.1:80", type: TCP}
  - {name: tcp-same, host: "192.0.2.1:80", type: TCP}
  - {name: http, host: "http://192.0.2.1/old", type: HTTPGet}
  - {name: http-same, host: "http://192.0.2.1/a b", type: HTTPGet}
`)
	ping := NewPing(f.log, f.sc, resolver, &common.IcmpID{}, false, 1)
	mtr := NewMTR(f.log, f.sc, resolver, &common.IcmpID{}, false, 1)
	tcp := NewTCPPort(f.log, f.sc, resolver, false, 1)
	http := NewHTTPGet(f.log, f.sc, resolver, 1)
	defer ping.Stop()
	defer mtr.Stop()
	defer tcp.Stop()
	defer http.Stop()
	ping.AddTargets()
	mtr.AddTargets()
	tcp.AddTargets()
	http.AddTargets()

	mtrOld := mtr.targets["mtr"]
	tcpOld := tcp.targets["tcp 192.0.2.1"]
	pingSame := ping.targets["ping-same 192.0.2.1"]
	mtrSame := mtr.targets["mtr-same"]
	tcpSame := tcp.targets["tcp-same 192.0.2.1"]
	httpSame := http.targets["http-same"]

	f.load(`
  - {name: ping, host: 192.0.2.1, type: ICMP, labels: {dc: new}}
  - {name: ping-same, host: 192.0.2.1, type: ICMP, labels: {dc: old}}
  - {name: mtr, host: "192.0.2.1:443", type: MTR}
  - {name: mtr-host, host: "192.0.2.2:80", type: MTR}
  - {name: mtr-same, host: "192.0.2.1:80", type: MTR}
  - {name: tcp, host: "192.0.2.1:443", type: TCP}
  - {name: tcp-same, host: "192.0.2.1:80", type: TCP}
  - {name: http, host: "http://192.0.2.1/new", type: HTTPGet}
  - {name: http-same, host: "http://192.0.2.1/a b", type: HTTPGet}
`)
	// Same order as reloadConfig in main.go
	ping.DelTargets()
	_ = ping.CheckActiveTargets()
	ping.AddTargets()
	mtr.DelTargets()
	_ = mtr.CheckActiveTargets()
	mtr.AddTargets()
	tcp.DelTargets()
	_ = tcp.CheckActiveTargets()
	tcp.AddTargets()
	http.DelTargets()
	http.AddTargets()

	if n := len(ping.targets) + len(mtr.targets) + len(tcp.targets) + len(http.targets); n != 9 {
		t.Errorf("got %d targets after the reload, want 9", n)
	}
	if got := ping.targets["ping 192.0.2.1"].Labels()["dc"]; got != "new" {
		t.Errorf("ICMP label dc = %q, want new", got)
	}
	if mtr.targets["mtr"] == mtrOld {
		t.Error("the MTR target with a new port was not started again")
	}
	if got := mtr.targets["mtr-host"].Host(); got != "192.0.2.2" {
		t.Errorf("MTR host = %q, want 192.0.2.2", got)
	}
	if tcp.targets["tcp 192.0.2.1"] == tcpOld {
		t.Error("the TCP target with a new port was not started again")
	}
	if got := http.targets["http"].URL(); got != "http://192.0.2.1/new" {
		t.Errorf("HTTPGet URL = %q, want http://192.0.2.1/new", got)
	}

	if ping.targets["ping-same 192.0.2.1"] != pingSame || mtr.targets["mtr-same"] != mtrSame ||
		tcp.targets["tcp-same 192.0.2.1"] != tcpSame || http.targets["http-same"] != httpSame {
		t.Error("a target without changes was started again")
	}
}
