package bentoads

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/amsrouter"
)

// fakeRouter stands in for *amsrouter.Router so the registry can be tested
// without a network.
type fakeRouter struct {
	netID   ams.NetID
	peers   map[string]bool
	addErr  error
	removed []string
	closed  bool
}

func (f *fakeRouter) AddPeer(_ context.Context, url string, _ ...amsrouter.PeerOption) error {
	if f.addErr != nil {
		return f.addErr
	}
	f.peers[url] = true
	return nil
}

func (f *fakeRouter) RemovePeer(url string) error {
	delete(f.peers, url)
	f.removed = append(f.removed, url)
	return nil
}

func (f *fakeRouter) NewClient(...adsclient.ConnectionOption) (*adsclient.Connection, error) {
	return nil, errors.New("not in tests")
}
func (f *fakeRouter) NetID() ams.NetID { return f.netID }
func (f *fakeRouter) Close() error     { f.closed = true; return nil }

type fakeRegistry struct {
	*peerRegistry
	made []*fakeRouter
	// addErr is given to the next router made.
	addErr error
}

func newFakeRegistry() *fakeRegistry {
	fr := &fakeRegistry{peerRegistry: newPeerRegistry()}
	fr.newRouter = func(_ context.Context, netID ams.NetID, _ *slog.Logger) (peerRouter, error) {
		r := &fakeRouter{netID: netID, peers: map[string]bool{}, addErr: fr.addErr}
		fr.made = append(fr.made, r)
		return r, nil
	}
	fr.localNetID = func(string) (ams.NetID, error) { return ams.NewNetID(10, 0, 0, 5, 1, 1), nil }
	return fr
}

func cfgFor(host string) peerCfg {
	return peerCfg{url: "ams://" + host + ":48898", host: host, targetNetID: ams.NewNetID(5, 1, 2, 3, 1, 1)}
}

func TestPeerRegistry_SharesOneRouterAcrossPLCsAndInputs(t *testing.T) {
	reg := newFakeRegistry()
	ctx := context.Background()

	a := cfgFor("192.168.1.10")
	b := cfgFor("192.168.1.11")
	b.targetNetID = ams.NewNetID(5, 1, 2, 4, 1, 1)

	r1, rel1, err := reg.acquire(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	r2, rel2, err := reg.acquire(ctx, a, nil) // a second input to the same PLC
	if err != nil {
		t.Fatal(err)
	}
	r3, rel3, err := reg.acquire(ctx, b, nil) // another PLC
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.made) != 1 || r1 != r2 || r2 != r3 {
		t.Fatalf("made %d routers, want one shared by all", len(reg.made))
	}
	fr := reg.made[0]
	if fr.netID != ams.NewNetID(10, 0, 0, 5, 1, 1) {
		t.Errorf("router Net ID = %s, want the auto-derived 10.0.0.5.1.1", fr.netID)
	}
	if len(fr.peers) != 2 {
		t.Errorf("peers = %v, want two", fr.peers)
	}

	rel1()
	rel1() // idempotent
	if len(fr.removed) != 0 {
		t.Fatalf("peer removed while another input still uses it: %v", fr.removed)
	}
	rel2()
	if len(fr.removed) != 1 || fr.removed[0] != a.url || fr.closed {
		t.Fatalf("removed = %v closed = %v, want %s removed and the router open", fr.removed, fr.closed, a.url)
	}
	rel3()
	if !fr.closed {
		t.Fatal("router not closed with its last peer")
	}

	// A later input starts a new router.
	_, rel, err := reg.acquire(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if len(reg.made) != 2 {
		t.Fatalf("made %d routers, want a fresh one after the last was closed", len(reg.made))
	}
}

func TestPeerRegistry_Conflicts(t *testing.T) {
	reg := newFakeRegistry()
	ctx := context.Background()
	a := cfgFor("192.168.1.10")
	a.hostNetID = ams.NewNetID(10, 9, 9, 9, 1, 1)
	_, rel, err := reg.acquire(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	other := cfgFor("192.168.1.11")
	other.hostNetID = ams.NewNetID(10, 8, 8, 8, 1, 1)
	if _, _, err := reg.acquire(ctx, other, nil); err == nil || !strings.Contains(err.Error(), "hostAMS") {
		t.Errorf("different explicit hostAMS: err = %v, want a hostAMS conflict", err)
	}

	auto := cfgFor("192.168.1.11") // hostAMS auto joins whatever the router answers as
	if _, rel, err := reg.acquire(ctx, auto, nil); err != nil {
		t.Errorf("hostAMS auto: %v", err)
	} else {
		rel()
	}

	sameURL := a
	sameURL.routeUsername, sameURL.routePassword = "Administrator", "1"
	if _, _, err := reg.acquire(ctx, sameURL, nil); err == nil {
		t.Error("same peer with different route settings: want an error")
	}
}

func TestPeerRegistry_FailedAddPeerHoldsNothing(t *testing.T) {
	reg := newFakeRegistry()
	reg.addErr = errors.New("dial refused")
	if _, _, err := reg.acquire(context.Background(), cfgFor("192.168.1.10"), nil); err == nil {
		t.Fatal("want the AddPeer error")
	}
	if !reg.made[0].closed || reg.router != nil || len(reg.peers) != 0 {
		t.Fatal("a failed first AddPeer left the router or a peer behind")
	}

	reg.addErr = &amsrouter.TakeoverError{Peer: "192.168.1.10:48898"}
	_, _, err := reg.acquire(context.Background(), cfgFor("192.168.1.10"), nil)
	if !errors.Is(err, amsrouter.ErrTakeover) || !strings.Contains(err.Error(), "localMode") {
		t.Errorf("takeover: err = %v, want ErrTakeover with a localMode hint", err)
	}
}
