package bentoads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/amsrouter"
	"github.com/nepionic/go-ads/v3/router"
)

// Peer mode (localMode: false) reaches a PLC through an AMS router inside this
// process (go-ads' amsrouter). A far router keeps one ADS link per remote IP, so a
// second in-process router to the same PLC would take over the first one's link.
// Every ads input in the process therefore shares one Router, with one peer per
// far router (URL), counted by the inputs that use it. One Router serves any
// number of PLCs; it has one AMS Net ID, the one the PLCs' routes name.

// peerCfg is what an input asks of the shared Router.
type peerCfg struct {
	// url is the far AMS router, ams://host:port.
	url string
	// host is the far router's host, for deriving the local Net ID.
	host string
	// targetNetID is the AMS Net ID the peer answers for.
	targetNetID ams.NetID
	// hostNetID is the Router's AMS Net ID; zero derives it from the local IPv4
	// address that reaches host, plus .1.1.
	hostNetID ams.NetID
	// Route registration: done when routeUsername and routePassword are both set.
	routeUsername, routePassword string
	// routeHostAddress is the address the far router uses to reach this host;
	// empty lets go-ads use the local address of the link.
	routeHostAddress string
}

// samePeer reports whether two inputs ask for the same peer setup.
func (c peerCfg) samePeer(o peerCfg) bool {
	return c.targetNetID == o.targetNetID &&
		c.routeUsername == o.routeUsername && c.routePassword == o.routePassword &&
		c.routeHostAddress == o.routeHostAddress
}

func (c peerCfg) peerOptions() []amsrouter.PeerOption {
	opts := []amsrouter.PeerOption{amsrouter.WithPeerNetID(c.targetNetID)}
	if c.routeUsername != "" && c.routePassword != "" {
		// An empty Name makes go-ads name the route after the address it points at.
		opts = append(opts, amsrouter.WithPeerRoute(router.Route{Username: c.routeUsername, Password: c.routePassword}))
	}
	if c.routeHostAddress != "" {
		opts = append(opts, amsrouter.WithHostIP(c.routeHostAddress))
	}
	return opts
}

// peerRouter is the part of *amsrouter.Router the registry uses, so tests can
// stand in for it without a network.
type peerRouter interface {
	AddPeer(ctx context.Context, url string, opts ...amsrouter.PeerOption) error
	RemovePeer(url string) error
	NewClient(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error)
	NetID() ams.NetID
	Close() error
}

type peerEntry struct {
	cfg  peerCfg
	refs int
}

type peerRegistry struct {
	mu     sync.Mutex
	router peerRouter
	peers  map[string]*peerEntry

	// newRouter and localNetID are seams for tests.
	newRouter  func(ctx context.Context, netID ams.NetID, log *slog.Logger) (peerRouter, error)
	localNetID func(host string) (ams.NetID, error)
}

func newPeerRegistry() *peerRegistry {
	return &peerRegistry{
		peers: make(map[string]*peerEntry),
		newRouter: func(ctx context.Context, netID ams.NetID, log *slog.Logger) (peerRouter, error) {
			var opts []amsrouter.Option
			if log != nil {
				opts = append(opts, amsrouter.WithLogger(log))
			}
			return amsrouter.New(ctx, netID, opts...)
		},
		localNetID: localNetIDTo,
	}
}

// peers is the process-wide registry every ads input shares.
var peers = newPeerRegistry()

// acquire returns the shared Router with a peer for cfg.url, making the Router
// and adding the peer when this is their first user. release gives the input's
// share back: the peer is removed with its last user, and the Router closed with
// its last peer. release may be called more than once. On error nothing is held.
func (p *peerRegistry) acquire(ctx context.Context, cfg peerCfg, log *slog.Logger) (peerRouter, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.router != nil && !cfg.hostNetID.IsZero() && cfg.hostNetID != p.router.NetID() {
		return nil, nil, fmt.Errorf("hostAMS %s: this process's AMS router already answers as %s; every ads input in peer mode must use the same hostAMS (or 'auto')",
			cfg.hostNetID, p.router.NetID())
	}

	if e, ok := p.peers[cfg.url]; ok {
		if !e.cfg.samePeer(cfg) {
			return nil, nil, fmt.Errorf("peer %s is already used by another ads input with a different targetAMS or route settings", cfg.url)
		}
		e.refs++
		return p.router, p.releaseFunc(cfg.url), nil
	}

	created := false
	if p.router == nil {
		netID := cfg.hostNetID
		if netID.IsZero() {
			var err error
			if netID, err = p.localNetID(cfg.host); err != nil {
				return nil, nil, err
			}
		}
		r, err := p.newRouter(ctx, netID, log)
		if err != nil {
			return nil, nil, fmt.Errorf("start AMS router %s: %w", netID, err)
		}
		p.router = r
		created = true
	}

	if err := p.router.AddPeer(ctx, cfg.url, cfg.peerOptions()...); err != nil {
		if created {
			_ = p.router.Close()
			p.router = nil
		}
		var takeover *amsrouter.TakeoverError
		if errors.As(err, &takeover) {
			return nil, nil, fmt.Errorf("%w; set localMode: true to go through the TwinCAT router", err)
		}
		return nil, nil, err
	}
	p.peers[cfg.url] = &peerEntry{cfg: cfg, refs: 1}
	return p.router, p.releaseFunc(cfg.url), nil
}

func (p *peerRegistry) releaseFunc(url string) func() {
	var once sync.Once
	return func() { once.Do(func() { p.release(url) }) }
}

func (p *peerRegistry) release(url string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.peers[url]
	if !ok {
		return
	}
	if e.refs--; e.refs > 0 {
		return
	}
	delete(p.peers, url)
	_ = p.router.RemovePeer(url)
	if len(p.peers) == 0 {
		_ = p.router.Close()
		p.router = nil
	}
}

// localNetIDTo is the AMS Net ID of this host as seen from host: the local IPv4
// address that routes to it, plus .1.1. No packet is sent.
func localNetIDTo(host string) (ams.NetID, error) {
	c, err := net.Dial("udp4", net.JoinHostPort(host, "9"))
	if err != nil {
		return ams.NetID{}, fmt.Errorf("hostAMS auto: %w", err)
	}
	defer c.Close()
	ip, ok := netip.AddrFromSlice(c.LocalAddr().(*net.UDPAddr).IP)
	if !ok || !ip.Unmap().Is4() {
		return ams.NetID{}, errors.New("hostAMS auto: no local IPv4 address to derive it from")
	}
	b := ip.Unmap().As4()
	return ams.NewNetID(b[0], b[1], b[2], b[3], 1, 1), nil
}
