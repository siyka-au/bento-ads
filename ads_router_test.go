package bentoads

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/amsrouter"

	"github.com/warpstreamlabs/bento/public/service"
)

// fakeRouter stands in for *amsrouter.Router: AddPeer fails for a URL as many
// times as fails says, then succeeds.
type fakeRouter struct {
	mu     sync.Mutex
	netID  ams.NetID
	fails  map[string]int
	err    error
	calls  map[string]int
	added  map[string][]ams.NetID
	closed bool
}

func (f *fakeRouter) AddPeer(ctx context.Context, url string, opts ...amsrouter.PeerOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[url]++
	if f.fails[url] > 0 {
		f.fails[url]--
		return f.err
	}
	f.added[url] = nil
	return nil
}

func (f *fakeRouter) NewClient(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error) {
	return nil, errors.New("fake")
}

func (f *fakeRouter) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeRouter) callsTo(url string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[url]
}

// useFakeRouter replaces the router constructor and the auto Net ID lookup for
// one test.
func useFakeRouter(t *testing.T, f *fakeRouter) {
	t.Helper()
	f.calls = map[string]int{}
	f.added = map[string][]ams.NetID{}
	if f.fails == nil {
		f.fails = map[string]int{}
	}
	oldNew, oldLocal := newPeerRouter, localNetID
	oldInit, oldMax := peerRetryInitial, peerRetryMax
	newPeerRouter = func(ctx context.Context, netID ams.NetID, log *slog.Logger) (peerRouter, error) {
		f.netID = netID
		return f, nil
	}
	localNetID = func(host string) (ams.NetID, error) { return ams.NewNetID(10, 0, 0, 1, 1, 1), nil }
	peerRetryInitial, peerRetryMax = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		newPeerRouter, localNetID = oldNew, oldLocal
		peerRetryInitial, peerRetryMax = oldInit, oldMax
	})
}

func parseRouterYAML(t *testing.T, yaml string) (routerConf, error) {
	t.Helper()
	conf, err := adsRouterConf.ParseYAML(yaml, nil)
	if err != nil {
		return routerConf{}, err
	}
	return parseRouterConf(conf)
}

func TestRouterConfig(t *testing.T) {
	rc, err := parseRouterYAML(t, `
net_id: 10.10.20.159.1.1
peers:
  - url: ams://10.10.107.78
  - url: ams://plc.example:48900
    net_ids: [ 5.6.7.8.1.1, 5.6.7.8.2.1 ]
`)
	if err != nil {
		t.Fatal(err)
	}
	if rc.netID != ams.NewNetID(10, 10, 20, 159, 1, 1) {
		t.Errorf("net_id = %v", rc.netID)
	}
	if len(rc.peers) != 2 {
		t.Fatalf("%d peers, want 2", len(rc.peers))
	}
	// net_ids defaults to the peer's IPv4 address followed by .1.1.
	if p := rc.peers[0]; p.host != "10.10.107.78" || len(p.netIDs) != 1 || p.netIDs[0] != ams.NewNetID(10, 10, 107, 78, 1, 1) {
		t.Errorf("first peer = %+v", p)
	}
	if p := rc.peers[1]; p.host != "plc.example" || len(p.netIDs) != 2 {
		t.Errorf("second peer = %+v", p)
	}
}

func TestRouterConfigAutoNetID(t *testing.T) {
	rc, err := parseRouterYAML(t, "peers: [ { url: ams://10.10.107.78 } ]")
	if err != nil {
		t.Fatal(err)
	}
	if !rc.netID.IsZero() {
		t.Errorf("net_id = %v, want zero (auto)", rc.netID)
	}
}

func TestRouterConfigValidation(t *testing.T) {
	for name, yaml := range map[string]string{
		"no peers":                    "peers: []",
		"bad net_id":                  "net_id: 1.2.3\npeers: [ { url: ams://1.2.3.4 } ]",
		"local router as peer":        "peers: [ { url: \"ams://\" } ]",
		"unix socket as peer":         "peers: [ { url: \"ams+unix:///x\" } ]",
		"device as peer":              "peers: [ { url: \"ams+device:TcRouter\" } ]",
		"host name without net_ids":   "peers: [ { url: ams://plc.example } ]",
		"bad net_ids":                 "peers: [ { url: ams://1.2.3.4, net_ids: [ x ] } ]",
		"net ID served by two peers":  "peers: [ { url: ams://1.2.3.4 }, { url: ams://5.6.7.8, net_ids: [ 1.2.3.4.1.1 ] } ]",
		"reserved scheme":             "peers: [ { url: ams+tls://1.2.3.4 } ]",
		"credentials in the peer url": "peers: [ { url: \"ams://user:pw@1.2.3.4\" } ]",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRouterYAML(t, yaml); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}

// A peer that cannot be added yet is retried until it is, and the router is
// usable meanwhile.
func TestRouterRetriesPeers(t *testing.T) {
	f := &fakeRouter{fails: map[string]int{"ams://1.2.3.4": 3}, err: errors.New("dial refused")}
	useFakeRouter(t, f)

	rc, err := parseRouterYAML(t, "peers: [ { url: ams://1.2.3.4 }, { url: ams://5.6.7.8 } ]")
	if err != nil {
		t.Fatal(err)
	}
	r, err := startADSRouter(rc, service.MockResources().Logger(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if f.netID != ams.NewNetID(10, 0, 0, 1, 1, 1) {
		t.Errorf("auto net_id = %v", f.netID)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (r.peerStatus("ams://1.2.3.4") != nil || r.peerStatus("ams://5.6.7.8") != nil) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := r.peerStatus("ams://1.2.3.4"); err != nil {
		t.Errorf("first peer not added: %v", err)
	}
	if err := r.peerStatus("ams://5.6.7.8"); err != nil {
		t.Errorf("second peer not added: %v", err)
	}
	if n := f.callsTo("ams://1.2.3.4"); n != 4 {
		t.Errorf("first peer: %d attempts, want 4", n)
	}
	if !r.serves(ams.NewNetID(5, 6, 7, 8, 1, 1)) || r.serves(ams.NewNetID(9, 9, 9, 9, 1, 1)) {
		t.Error("serves does not match the peers' net IDs")
	}

	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !f.closed {
		t.Error("Close did not close the router")
	}
}

// Close stops a peer that is still being retried.
func TestRouterCloseStopsRetries(t *testing.T) {
	f := &fakeRouter{fails: map[string]int{"ams://1.2.3.4": 1 << 30}, err: errors.New("dial refused")}
	useFakeRouter(t, f)

	rc, err := parseRouterYAML(t, "net_id: 10.0.0.9.1.1\npeers: [ { url: ams://1.2.3.4 } ]")
	if err != nil {
		t.Fatal(err)
	}
	r, err := startADSRouter(rc, service.MockResources().Logger(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_ = r.Close(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close did not stop the retries")
	}
	if err := r.peerStatus("ams://1.2.3.4"); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("peer status = %v, want the last failure", err)
	}
}
