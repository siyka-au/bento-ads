package bentoads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/amsrouter"

	"github.com/warpstreamlabs/bento/public/service"
)

// The ads_router resource is an AMS router inside this process (go-ads'
// amsrouter): a local router for the ads inputs that name it, with links to the
// remote AMS routers listed as its peers. It plays the part TwinCAT's router plays
// on a TwinCAT host, and its peers are the routes TwinCAT's router would hold.
//
// Routes on the far routers are not made: each far router must already have a
// route for this router's Net ID and this host's IP address. Beckhoff's route
// registration sends credentials in cleartext, so it is left to the far router's
// own tools.

var adsRouterConf = service.NewConfigSpec().
	Summary("An AMS router inside this process, with links to remote AMS routers, for ads inputs to reach PLCs through.").
	Description("Plays the part of TwinCAT's router on a host without TwinCAT: ads inputs whose `router` names this resource's " +
		"label connect to it, and it carries their requests to the remote AMS router whose peer serves the target's Net ID. " +
		"Every far router must already have a route for this router's Net ID and this host's IP address; none is created. " +
		"A far router keeps one link per remote IP address, so do not use this on a host where TwinCAT's router runs and " +
		"already links to the same systems: use that router instead (`router: ams://`).\n\n" +
		"A peer that cannot be reached at startup is retried in the background, and a link that drops is redialled; " +
		"meanwhile requests to its Net IDs fail and the inputs using them reconnect.").
	Field(service.NewStringField("net_id").
		Description("This router's AMS Net ID, which the far routers' routes must name. `auto` is the local IPv4 address " +
			"that reaches the first peer, followed by .1.1.").
		Default("auto")).
	Field(service.NewObjectListField("peers",
		service.NewStringField("url").
			Description("The remote AMS router, `ams://host` or `ams://host:port` (port 48898 by default).").
			Example("ams://10.10.107.78"),
		service.NewStringListField("net_ids").
			Description("The AMS Net IDs behind this peer: requests to them are sent over its link. "+
				"Empty is the peer's IPv4 address followed by .1.1.").
			Default([]any{}),
	).Description("The remote AMS routers this router links to.")).
	Field(service.NewStringEnumField("log_level", "trace", "debug", "info", "warn", "error", "disabled").
		Description("go-ads log level for the router; records are also subject to Bento's own logger.level.").
		Default("warn").Advanced())

func init() {
	if err := service.RegisterResource("ads_router", adsRouterConf, newADSRouterResource); err != nil {
		panic(err)
	}
}

// peerConf is one configured peer.
type peerConf struct {
	url    string // as configured, the key in the router
	host   string
	netIDs []ams.NetID // never empty: the default is filled in
}

// routerConf is a parsed ads_router config.
type routerConf struct {
	netID ams.NetID // zero is auto
	peers []peerConf
}

func parseRouterConf(conf *service.ParsedConfig) (routerConf, error) {
	var rc routerConf
	s, err := conf.FieldString("net_id")
	if err != nil {
		return rc, err
	}
	if s != "auto" {
		if rc.netID, err = ams.ParseNetID(s); err != nil {
			return rc, fmt.Errorf("net_id: %w", err)
		}
	}
	list, err := conf.FieldObjectList("peers")
	if err != nil {
		return rc, err
	}
	if len(list) == 0 {
		return rc, errors.New("peers: at least one peer is required")
	}
	seen := map[ams.NetID]string{}
	for i, pc := range list {
		p, err := parsePeerConf(pc)
		if err != nil {
			return rc, fmt.Errorf("peers[%d]: %w", i, err)
		}
		for _, id := range p.netIDs {
			if other, dup := seen[id]; dup {
				return rc, fmt.Errorf("peers[%d]: net ID %s is already served by peer %s", i, id, other)
			}
			seen[id] = p.url
		}
		rc.peers = append(rc.peers, p)
	}
	return rc, nil
}

func parsePeerConf(conf *service.ParsedConfig) (peerConf, error) {
	var p peerConf
	var err error
	if p.url, err = conf.FieldString("url"); err != nil {
		return p, err
	}
	addr, err := adsclient.ParseRouterAddr(p.url)
	if err != nil {
		return p, fmt.Errorf("url: %w", err)
	}
	if addr.Transport != adsclient.TransportTCP || addr.Host == "" {
		return p, fmt.Errorf("url %q: a peer is a remote AMS router over TCP, ams://host[:port]", p.url)
	}
	p.host = addr.Host
	ids, err := conf.FieldStringList("net_ids")
	if err != nil {
		return p, err
	}
	for _, s := range ids {
		id, err := ams.ParseNetID(s)
		if err != nil {
			return p, fmt.Errorf("net_ids: %w", err)
		}
		p.netIDs = append(p.netIDs, id)
	}
	if len(p.netIDs) == 0 {
		ip, err := netip.ParseAddr(p.host)
		if err != nil || !ip.Is4() {
			return p, fmt.Errorf("net_ids: required when the url's host (%s) is not an IPv4 address", p.host)
		}
		b := ip.As4()
		p.netIDs = []ams.NetID{ams.NewNetID(b[0], b[1], b[2], b[3], 1, 1)}
	}
	return p, nil
}

// peerRouter is the part of *amsrouter.Router the resource uses, so tests can
// stand in for it without a network.
type peerRouter interface {
	AddPeer(ctx context.Context, url string, opts ...amsrouter.PeerOption) error
	NewClient(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error)
	Close() error
}

// Seams for tests.
var (
	newPeerRouter = func(ctx context.Context, netID ams.NetID, log *slog.Logger) (peerRouter, error) {
		return amsrouter.New(ctx, netID, amsrouter.WithLogger(log))
	}
	localNetID = localNetIDTo
)

// Backoff between attempts to add a peer that could not be reached.
var (
	peerRetryInitial = time.Second
	peerRetryMax     = 30 * time.Second
)

// adsRouter is the ads_router resource.
type adsRouter struct {
	netID  ams.NetID
	peers  []peerConf
	router peerRouter
	log    *service.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	status map[string]error // per peer url: nil once added, else the last failure
}

func newADSRouterResource(conf *service.ParsedConfig, mgr *service.Resources) (service.Resource, error) {
	rc, err := parseRouterConf(conf)
	if err != nil {
		return nil, err
	}
	level, err := conf.FieldString("log_level")
	if err != nil {
		return nil, err
	}
	return startADSRouter(rc, mgr.Logger(), newADSLogger(mgr.Logger(), level))
}

// startADSRouter makes the router and starts adding its peers in the
// background. It returns at once: a peer that cannot be reached yet does not
// stop Bento from starting.
func startADSRouter(rc routerConf, log *service.Logger, adsLog *slog.Logger) (*adsRouter, error) {
	netID := rc.netID
	if netID.IsZero() {
		var err error
		if netID, err = localNetID(rc.peers[0].host); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r, err := newPeerRouter(ctx, netID, adsLog)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start AMS router %s: %w", netID, err)
	}
	a := &adsRouter{
		netID:  netID,
		peers:  rc.peers,
		router: r,
		log:    log,
		cancel: cancel,
		status: map[string]error{},
	}
	log.Infof("AMS router %s started with %d peers", netID, len(rc.peers))
	for _, p := range rc.peers {
		a.status[p.url] = errPeerPending
		a.wg.Add(1)
		go a.addPeer(ctx, p)
	}
	return a, nil
}

// errPeerPending is a peer's status before its first attempt finishes.
var errPeerPending = errors.New("not added yet")

// addPeer adds p, retrying with capped exponential backoff until it is added
// or the router closes. Once added, the router itself redials a dropped link.
func (a *adsRouter) addPeer(ctx context.Context, p peerConf) {
	defer a.wg.Done()
	wait := peerRetryInitial
	for {
		err := a.router.AddPeer(ctx, p.url, amsrouter.WithPeerNetID(p.netIDs...))
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		a.status[p.url] = err
		a.mu.Unlock()
		if err == nil {
			a.log.Infof("AMS router %s: peer %s added for %v", a.netID, p.url, p.netIDs)
			return
		}
		if errors.Is(err, amsrouter.ErrTakeover) {
			a.log.Errorf("AMS router %s: peer %s: %v; on a host with TwinCAT, use its router (router: ams://) instead of an ads_router", a.netID, p.url, err)
		} else {
			a.log.Warnf("AMS router %s: peer %s: %v (retrying in %v)", a.netID, p.url, err, wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, peerRetryMax)
	}
}

// peerStatus is nil once the peer at url has been added, else why not yet.
func (a *adsRouter) peerStatus(url string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	err, ok := a.status[url]
	if !ok {
		return fmt.Errorf("no peer %s", url)
	}
	return err
}

// serves reports whether one of the router's peers serves netID.
func (a *adsRouter) serves(netID ams.NetID) bool {
	for _, p := range a.peers {
		for _, id := range p.netIDs {
			if id == netID {
				return true
			}
		}
	}
	return false
}

// newConnection is an undialled Connection to the router.
func (a *adsRouter) newConnection(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error) {
	return a.router.NewClient(opts...)
}

// Close stops adding peers and closes the router, ending its clients' links.
func (a *adsRouter) Close(ctx context.Context) error {
	a.cancel()
	a.wg.Wait()
	return a.router.Close()
}

// localNetIDTo is the AMS Net ID of this host as seen from host: the local IPv4
// address that routes to it, plus .1.1. No packet is sent.
func localNetIDTo(host string) (ams.NetID, error) {
	c, err := net.Dial("udp4", net.JoinHostPort(host, "9"))
	if err != nil {
		return ams.NetID{}, fmt.Errorf("net_id auto: %w", err)
	}
	defer func() { _ = c.Close() }()
	ip, ok := netip.AddrFromSlice(c.LocalAddr().(*net.UDPAddr).IP)
	if !ok || !ip.Unmap().Is4() {
		return ams.NetID{}, errors.New("net_id auto: no local IPv4 address to derive it from")
	}
	b := ip.Unmap().As4()
	return ams.NewNetID(b[0], b[1], b[2], b[3], 1, 1), nil
}
