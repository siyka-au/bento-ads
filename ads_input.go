// Ported from github.com/RuneRoven/benthosADS (adsPlugin.go, commit 7f7c0e5).
// Original work Copyright (c) 2024 Daniel Helmersson, MIT License. See LICENSE.

package bentoads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/plc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/warpstreamlabs/bento/public/service"
)

// tracerName identifies this plugin as the instrumentation source of the
// ads.read span, as OpenTelemetry's Tracer(name) expects.
const tracerName = "github.com/siyka-au/bento-ads"

// bentoLogHandler bridges go-ads's slog-based logging into Bento's logging infrastructure.
type bentoLogHandler struct {
	logger *service.Logger
	level  slog.Level
	attrs  []slog.Attr
}

func (h *bentoLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *bentoLogHandler) Handle(_ context.Context, r slog.Record) error {
	var kvs []any
	for _, a := range h.attrs {
		kvs = append(kvs, a.Key, a.Value.Any())
	}
	r.Attrs(func(a slog.Attr) bool {
		kvs = append(kvs, a.Key, a.Value.Any())
		return true
	})
	l := h.logger
	if len(kvs) > 0 {
		l = l.With(kvs...)
	}
	switch {
	case r.Level >= slog.LevelError:
		l.Errorf("%s", r.Message)
	case r.Level >= slog.LevelWarn:
		l.Warnf("%s", r.Message)
	case r.Level >= slog.LevelInfo:
		l.Infof("%s", r.Message)
	default:
		l.Debugf("%s", r.Message)
	}
	return nil
}

func (h *bentoLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &bentoLogHandler{logger: h.logger, level: h.level, attrs: append(h.attrs, attrs...)}
}

func (h *bentoLogHandler) WithGroup(_ string) slog.Handler { return h }

func slogLevelFromString(level string) slog.Level {
	switch level {
	case "trace":
		return plc.LevelTrace
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.Level(100)
	}
}

// newADSLogger is a go-ads logger writing to Bento's logger at level.
func newADSLogger(log *service.Logger, level string) *slog.Logger {
	return slog.New(&bentoLogHandler{logger: log, level: slogLevelFromString(level)})
}

// symbolMeta is what makeMessage needs to label a value, keyed by the symbol
// name exactly as configured (subscribe and read echo that spelling back in
// Update.Symbol and ReadValues, so no casing normalisation is needed).
type symbolMeta struct {
	dataType string
	baseType string
	size     uint32
	// rangeMin/rangeMax are an IEC 61131-3 subrange's declared bounds (e.g.
	// INT(-10..10)), both nil for a symbol with no subrange restriction. 0 is
	// a legitimate bound, so presence is signaled by non-nil.
	rangeMin, rangeMax *int64
}

// symbolMetaFrom extracts the fields makeMessage needs from a SymbolView.
func symbolMetaFrom(v plc.SymbolView) symbolMeta {
	return symbolMeta{
		dataType: v.DataType, baseType: v.BaseTypeName(), size: v.Length,
		rangeMin: v.RangeMin, rangeMax: v.RangeMax,
	}
}

//------------------------------------------------------------------------------
// Config

const transModes = "serverOnChange (default), serverCycle, serverOnChange2, serverCycle2"

var adsConf = service.NewConfigSpec().
	Summary("Reads symbols from Beckhoff PLC runtimes over ADS. Based on benthosADS by Daniel Helmersson.").
	Description("The input connects to a local AMS router and reads each target through it. The router is TwinCAT's " +
		"router on this machine (the default), or an `ads_router` resource: an AMS router inside this process with links " +
		"to remote AMS routers. Either way the router reaches the targets: TwinCAT's through its own routes, an " +
		"`ads_router` through its peers.\n\n" +
		"Each target is a PLC runtime, read by notifications or by polling. Targets connect and reconnect on their own: " +
		"one that is down, restarting or having its program downloaded does not hold up the others. Every message " +
		"carries the target's AMS address in `ads_target` and the symbol in `symbol_name`.").
	Field(service.NewStringField("router").
		Description("The local AMS router to connect to. Empty is TwinCAT's router on this machine (127.0.0.1:48898 on "+
			"Windows; the router's unix socket on Linux and TwinCAT/BSD). A URL picks one: `ams://` (the same default), "+
			"`ams://127.0.0.1:port` (a router on another loopback port), `ams+unix:///path` (a unix socket) or "+
			"`ams+device:TcRouter` (TwinCAT's kernel endpoint on Windows). Anything else is the label of an `ads_router` "+
			"resource. A remote router is not named here: make it a peer of an `ads_router`.").
		Examples("", "ams+device:TcRouter", "plant").
		Default("")).
	Field(service.NewObjectListField("targets",
		service.NewStringField("address").
			Description("AMS address of the PLC runtime: Net ID and port. Port 851 is the first TwinCAT 3 PLC, 801 TwinCAT 2.").
			Example("10.10.107.78.1.1:851"),
		service.NewStringEnumField("mode", "notification", "interval").
			Description("notification: the PLC sends values as they change (or each cycle, by trans_mode). "+
				"interval: the input reads every symbol once per interval.").
			Default("notification"),
		service.NewDurationField("interval").
			Description("Time between reads in interval mode.").
			Default("1s"),
		service.NewObjectField("defaults",
			service.NewDurationField("cycle_time").
				Description("How often the PLC checks a symbol for a change (notification mode).").
				Default("1s"),
			service.NewDurationField("max_delay").
				Description("Longest the PLC may hold a changed value before sending it (notification mode).").
				Default("100ms"),
			service.NewStringField("trans_mode").
				Description("Notification transmission mode: "+transModes+".").
				Default("serverOnChange"),
		).Description("Notification settings for symbols that do not set their own.").Advanced(),
		service.NewObjectListField("symbols",
			service.NewStringField("name").
				Description("Symbol name, e.g. `MAIN.counter` or `.globalCounter`."),
			service.NewDurationField("cycle_time").Description("Overrides defaults.cycle_time.").Optional(),
			service.NewDurationField("max_delay").Description("Overrides defaults.max_delay.").Optional(),
			service.NewStringField("trans_mode").Description("Overrides defaults.trans_mode.").Optional(),
		).Description("Symbols to read. Overrides apply in notification mode."),
		service.NewBoolField("load_symbols").
			Description("Download the full symbol and datatype table on connect. Required for struct and array symbols. "+
				"May cause a brief real-time jitter on the PLC; use with care on large programs.").
			Default(false),
		service.NewStringEnumField("enums", "number", "name", "both").
			Description("How an enum value renders in the message body. 'number' is its declared integer value. 'name' is "+
				"its declared constant name, or the number for a value the enum doesn't declare. 'both' is "+
				"{\"name\": ..., \"value\": ...}, name omitted when unknown.").
			Default("number"),
	).Description("The PLC runtimes to read.")).
	Field(service.NewDurationField("request_timeout").
		Description("Timeout for each ADS request.").
		Default("5s").Advanced()).
	Field(service.NewStringEnumField("log_level", "trace", "debug", "info", "warn", "error", "disabled").
		Description("go-ads log level. disabled drops everything, including link loss, the PLC leaving RUN and restart " +
			"detection, so it is rarely what you want; records are also subject to Bento's own logger.level.").
		Default("warn").Advanced())

// symbolConf is one symbol of a target, with its notification settings.
type symbolConf struct {
	name      string
	cycleTime time.Duration
	maxDelay  time.Duration
	transMode ams.TransMode
}

// targetConf is one parsed target.
type targetConf struct {
	addr        ams.Address
	mode        string
	interval    time.Duration
	loadSymbols bool
	enums       enumMode
	symbols     []symbolConf
}

func parseTransMode(s string) (ams.TransMode, error) {
	var m ams.TransMode
	if err := m.UnmarshalText([]byte(s)); err != nil {
		return m, fmt.Errorf("trans_mode: %w", err)
	}
	return m, nil
}

func parseTargetConf(conf *service.ParsedConfig) (targetConf, error) {
	var t targetConf
	s, err := conf.FieldString("address")
	if err != nil {
		return t, err
	}
	if t.addr, err = ams.ParseAddress(s); err != nil {
		return t, fmt.Errorf("address: %w", err)
	}
	if t.addr.Port == 0 {
		return t, fmt.Errorf("address %s: port 0 is not a PLC runtime", s)
	}
	if t.mode, err = conf.FieldString("mode"); err != nil {
		return t, err
	}
	if t.interval, err = conf.FieldDuration("interval"); err != nil {
		return t, err
	}
	if t.mode == "interval" && t.interval <= 0 {
		return t, errors.New("interval: must be positive")
	}
	if t.loadSymbols, err = conf.FieldBool("load_symbols"); err != nil {
		return t, err
	}
	enums, err := conf.FieldString("enums")
	if err != nil {
		return t, err
	}
	t.enums = enumMode(enums)

	defCycle, err := conf.FieldDuration("defaults", "cycle_time")
	if err != nil {
		return t, err
	}
	defDelay, err := conf.FieldDuration("defaults", "max_delay")
	if err != nil {
		return t, err
	}
	defModeStr, err := conf.FieldString("defaults", "trans_mode")
	if err != nil {
		return t, err
	}
	defMode, err := parseTransMode(defModeStr)
	if err != nil {
		return t, fmt.Errorf("defaults.%w", err)
	}

	list, err := conf.FieldObjectList("symbols")
	if err != nil {
		return t, err
	}
	if len(list) == 0 {
		return t, errors.New("symbols: at least one symbol is required")
	}
	seen := map[string]bool{}
	for i, sc := range list {
		sym := symbolConf{cycleTime: defCycle, maxDelay: defDelay, transMode: defMode}
		if sym.name, err = sc.FieldString("name"); err != nil {
			return t, err
		}
		if sym.name == "" {
			return t, fmt.Errorf("symbols[%d]: name is empty", i)
		}
		if seen[sym.name] {
			return t, fmt.Errorf("symbols[%d]: %s is listed twice", i, sym.name)
		}
		seen[sym.name] = true
		if sc.Contains("cycle_time") {
			if sym.cycleTime, err = sc.FieldDuration("cycle_time"); err != nil {
				return t, err
			}
		}
		if sc.Contains("max_delay") {
			if sym.maxDelay, err = sc.FieldDuration("max_delay"); err != nil {
				return t, err
			}
		}
		if sc.Contains("trans_mode") {
			ms, err := sc.FieldString("trans_mode")
			if err != nil {
				return t, err
			}
			if sym.transMode, err = parseTransMode(ms); err != nil {
				return t, fmt.Errorf("symbols[%d]: %w", i, err)
			}
		}
		t.symbols = append(t.symbols, sym)
	}
	return t, nil
}

// connector makes an undialled Connection to the input's router.
type connector func(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error)

// isRouterURL tells a router URL from an ads_router resource label.
func isRouterURL(s string) bool {
	return strings.Contains(s, "://") || strings.HasPrefix(strings.ToLower(s), adsclient.RouterSchemeDevice+":")
}

// localRouterConnector is the connector for a router URL, or for "" (the
// router on this machine). Only routers on this machine are accepted.
func localRouterConnector(s string) (connector, error) {
	if s == "" {
		return adsclient.New, nil
	}
	addr, err := adsclient.ParseRouterAddr(s)
	if err != nil {
		return nil, fmt.Errorf("router: %w", err)
	}
	switch addr.Transport {
	case adsclient.TransportDevice:
		if !strings.EqualFold(addr.Path, adsclient.DefaultRouterDevice) {
			return nil, fmt.Errorf("router %s: only the device %s is supported", s, adsclient.DefaultRouterDevice)
		}
		return adsclient.NewRouterDevice, nil
	case adsclient.TransportUnix:
		path := addr.Path
		return func(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error) {
			return adsclient.NewUnixSocket(path, opts...)
		}, nil
	case adsclient.TransportTCP:
		port := int(addr.Port)
		if addr.IsLocal() {
			if port == 0 {
				return adsclient.New, nil
			}
			return withPort(adsclient.New, port), nil
		}
		if !isLoopback(addr.Host) {
			return nil, fmt.Errorf("router %s: a remote AMS router is reached through an ads_router resource that has it as a peer; name that resource's label here", s)
		}
		if port == 0 {
			port = adsclient.DefaultPort
		}
		return withPort(adsclient.NewTCPLoopback, port), nil
	}
	return nil, fmt.Errorf("router %s: unsupported transport %v", s, addr.Transport)
}

func withPort(c connector, port int) connector {
	return func(opts ...adsclient.ConnectionOption) (*adsclient.Connection, error) {
		return c(append(opts, adsclient.WithPort(port))...)
	}
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && ip.IsLoopback()
}

//------------------------------------------------------------------------------
// Input

// Backoff between a target's connection attempts.
var (
	targetRetryInitial = time.Second
	targetRetryMax     = 30 * time.Second
)

// connectTimeout bounds one target's dial and Runtime setup.
const connectTimeout = 30 * time.Second

// adsInput is the ads input: one worker per target, all sending into msgs.
type adsInput struct {
	log            *service.Logger
	adsLog         *slog.Logger
	router         string // as configured, for logs and spans
	connect        connector
	requestTimeout time.Duration
	targets        []*target
	metrics        *inputMetrics
	tracer         trace.Tracer

	msgs chan service.MessageBatch

	// ctx is cancelled and done closed by Close.
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	startOnce sync.Once
	wg        sync.WaitGroup
}

func init() {
	err := service.RegisterBatchInput("ads", adsConf,
		func(conf *service.ParsedConfig, mgr *service.Resources) (service.BatchInput, error) {
			in, err := adsInputFromConfig(conf, mgr)
			if err != nil {
				return nil, err
			}
			return service.AutoRetryNacksBatched(in), nil
		})
	if err != nil {
		panic(err)
	}
}

func adsInputFromConfig(conf *service.ParsedConfig, mgr *service.Resources) (*adsInput, error) {
	level, err := conf.FieldString("log_level")
	if err != nil {
		return nil, err
	}
	requestTimeout, err := conf.FieldDuration("request_timeout")
	if err != nil {
		return nil, err
	}
	router, err := conf.FieldString("router")
	if err != nil {
		return nil, err
	}

	list, err := conf.FieldObjectList("targets")
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("targets: at least one target is required")
	}
	var tconfs []targetConf
	seen := map[ams.Address]bool{}
	for i, tc := range list {
		t, err := parseTargetConf(tc)
		if err != nil {
			return nil, fmt.Errorf("targets[%d]: %w", i, err)
		}
		if seen[t.addr] {
			return nil, fmt.Errorf("targets[%d]: %s is listed twice", i, t.addr)
		}
		seen[t.addr] = true
		tconfs = append(tconfs, t)
	}

	var connect connector
	if router == "" || isRouterURL(router) {
		if connect, err = localRouterConnector(router); err != nil {
			return nil, err
		}
	} else {
		r, err := accessADSRouter(mgr, router)
		if err != nil {
			return nil, err
		}
		for i, t := range tconfs {
			if !r.serves(t.addr.NetID) {
				return nil, fmt.Errorf("targets[%d]: no peer of ads_router %s serves net ID %s", i, router, t.addr.NetID)
			}
		}
		connect = r.newConnection
	}

	ctx, cancel := context.WithCancel(context.Background())
	in := &adsInput{
		log:            mgr.Logger(),
		adsLog:         newADSLogger(mgr.Logger(), level),
		router:         router,
		connect:        connect,
		requestTimeout: requestTimeout,
		metrics:        newInputMetrics(mgr.Metrics()),
		tracer:         mgr.OtelTracer().Tracer(tracerName),
		msgs:           make(chan service.MessageBatch, 1024),
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
	}
	for _, tc := range tconfs {
		t := &target{in: in, conf: tc, label: tc.addr.String()}
		in.metrics.initTarget(t.label)
		in.targets = append(in.targets, t)
	}
	return in, nil
}

// accessADSRouter returns the ads_router resource labelled name.
func accessADSRouter(mgr *service.Resources, name string) (*adsRouter, error) {
	if !mgr.HasResource(name) {
		return nil, fmt.Errorf("router %s: no ads_router resource with that label (a router URL needs a scheme, e.g. ams://)", name)
	}
	var r *adsRouter
	if err := mgr.AccessResource(context.Background(), name, func(res service.Resource) {
		r, _ = res.(*adsRouter)
	}); err != nil {
		return nil, fmt.Errorf("router %s: %w", name, err)
	}
	if r == nil {
		return nil, fmt.Errorf("router %s: the resource is not an ads_router", name)
	}
	return r, nil
}

// newConnection is an undialled Connection to the input's router.
func (in *adsInput) newConnection() (*adsclient.Connection, error) {
	opts := []adsclient.ConnectionOption{adsclient.WithLogger(in.adsLog)}
	if in.requestTimeout > 0 {
		opts = append(opts, adsclient.WithRequestTimeout(in.requestTimeout))
	}
	return in.connect(opts...)
}

func (in *adsInput) closed() bool {
	select {
	case <-in.done:
		return true
	default:
		return false
	}
}

// Connect starts the targets' workers. Each connects, and reconnects, on its
// own, so Connect does not wait for any of them.
func (in *adsInput) Connect(ctx context.Context) error {
	if in.closed() {
		return service.ErrEndOfInput
	}
	in.startOnce.Do(func() {
		for _, t := range in.targets {
			in.wg.Add(1)
			go t.run()
		}
	})
	return nil
}

// send hands a batch to ReadBatch. It returns false when the input closed.
func (in *adsInput) send(b service.MessageBatch) bool {
	select {
	case in.msgs <- b:
		return true
	case <-in.done:
		return false
	}
}

func noopAck(context.Context, error) error { return nil }

// ReadBatch returns what the targets have sent: everything queued, or an empty
// batch after a few seconds with nothing.
func (in *adsInput) ReadBatch(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var msgs service.MessageBatch
	select {
	case msgs = <-in.msgs:
	case <-in.done:
		return nil, nil, service.ErrEndOfInput
	case <-waitCtx.Done():
		return nil, noopAck, nil
	}
	for {
		select {
		case b := <-in.msgs:
			msgs = append(msgs, b...)
		default:
			return msgs, noopAck, nil
		}
	}
}

// Close stops every target and waits for them to close their Runtimes and
// Connections.
func (in *adsInput) Close(ctx context.Context) error {
	in.closeOnce.Do(func() {
		close(in.done)
		in.cancel()
	})
	stopped := make(chan struct{})
	go func() {
		in.wg.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-ctx.Done():
		return ctx.Err()
	}
	for _, t := range in.targets {
		in.metrics.adsConnected.Set(0, t.label)
	}
	return nil
}

//------------------------------------------------------------------------------
// Targets

// target is one PLC runtime and the worker that reads it.
type target struct {
	in    *adsInput
	conf  targetConf
	label string // the AMS address, the metrics' target label

	// meta labels this target's messages. A life fills it before its forwarders
	// start and the next life replaces it only after they have stopped.
	meta map[string]symbolMeta

	// lost is set when a Runtime ended and cleared by the next successful
	// connect: it tells a reconnect from the first connect.
	lost bool

	// conn is the target's Connection, owned by run: kept across Runtimes, dialled
	// again when it is down, closed when run returns (go-ads D51).
	conn *adsclient.Connection
}

// run connects the target, reads it until its Runtime ends, and does it again,
// with backoff between failed attempts, until the input closes.
func (t *target) run() {
	in := t.in
	defer in.wg.Done()
	defer func() {
		if t.conn != nil {
			_ = t.conn.Close()
		}
	}()
	wait := targetRetryInitial
	for {
		connected, err := t.life()
		if in.closed() {
			return
		}
		if connected {
			wait = targetRetryInitial
		} else {
			if t.lost {
				in.metrics.reconnectFailures.Incr(1, t.label)
			}
			in.log.Warnf("Target %s: connect failed (retrying in %v): %v", t.label, wait, err)
		}
		select {
		case <-in.done:
			return
		case <-time.After(wait):
		}
		if !connected {
			wait = min(wait*2, targetRetryMax)
		}
	}
}

// life is one Runtime of the target: connect, read until the Runtime ends or the
// input closes, then close it. connected says whether the connect succeeded. The
// Connection outlives the Runtime: a Runtime that ends (a download, a restart) is
// replaced on the same socket, which is dialled again only when it went down.
func (t *target) life() (connected bool, err error) {
	in := t.in
	if t.conn == nil || t.conn.State() == adsclient.Closed {
		if t.conn, err = in.newConnection(); err != nil {
			return false, err
		}
	}
	conn := t.conn
	ctx, cancel := context.WithTimeout(in.ctx, connectTimeout)
	if conn.State() != adsclient.Connected { // Connect on a live Connection redials it
		if err := conn.Connect(ctx); err != nil {
			cancel()
			return false, err
		}
	}
	rt, err := plc.NewRuntimeService(ctx, conn.System(t.conf.addr.NetID).Port(t.conf.addr.Port),
		plc.WithLogger(in.adsLog),
		plc.WithOnRuntimeStateChange(func(_, to ams.State) { t.setPLCState(to) }),
	)
	cancel()
	if err != nil {
		return false, err
	}
	defer func() { _ = rt.Close() }()

	in.log.Infof("Target %s: connected through %s", t.label, routerName(in.router))
	in.metrics.adsConnected.Set(1, t.label)
	if t.lost {
		in.metrics.reconnects.Incr(1, t.label)
		t.lost = false
	}
	if info := rt.Info(); info.RuntimeKnown {
		t.setPLCState(info.Runtime)
	}

	err = t.read(rt)
	if in.closed() {
		return true, nil
	}
	t.ended(err)
	return true, err
}

func routerName(r string) string {
	if r == "" {
		return "the local router"
	}
	return r
}

// read reads rt until it ends or the input closes. It returns why it ended.
func (t *target) read(rt *plc.RuntimeService) error {
	in := t.in
	t.meta = make(map[string]symbolMeta, len(t.conf.symbols))
	if t.conf.loadSymbols {
		in.log.Infof("Target %s: loading the symbol and datatype table", t.label)
		if err := rt.LoadSymbols(in.ctx); err != nil {
			return fmt.Errorf("load symbols: %w", err)
		}
	}
	if t.conf.mode == "interval" {
		return t.poll(rt)
	}
	return t.subscribe(rt)
}

// subscribe registers a notification per symbol and forwards the updates until
// the Runtime ends.
func (t *target) subscribe(rt *plc.RuntimeService) error {
	in := t.in
	configs := make([]plc.NotificationConfig, len(t.conf.symbols))
	for i, s := range t.conf.symbols {
		configs[i] = plc.NotificationConfig{Symbol: s.name, MaxDelay: s.maxDelay, CycleTime: s.cycleTime, Mode: s.transMode}
	}
	// Registration is per item: a nil entry is a symbol that failed, with its
	// reason in the *adsclient.SubscribeAllError. A nil slice means nothing could
	// be attempted. Subscriptions end with the Runtime.
	all, err := rt.SubscribeAll(in.ctx, configs)
	if all == nil && err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}
	var subErr *adsclient.SubscribeAllError
	errors.As(err, &subErr)
	var subs []*plc.Subscription
	for i, sub := range all {
		if sub == nil {
			reason := err
			if subErr != nil && i < len(subErr.Errs) {
				reason = subErr.Errs[i]
			}
			in.log.Errorf("Target %s: symbol %q failed: %v", t.label, configs[i].Symbol, reason)
			continue
		}
		subs = append(subs, sub)
		t.meta[configs[i].Symbol] = symbolMetaFrom(sub.Symbol())
	}
	if len(subs) == 0 {
		return fmt.Errorf("subscribe: all %d symbols failed", len(configs))
	}
	in.log.Infof("Target %s: %d/%d symbols subscribed", t.label, len(subs), len(configs))

	// TwinCAT sends each symbol's current value on subscribe, so the pipeline
	// starts from the PLC's actual state.
	var fwd sync.WaitGroup
	for _, sub := range subs {
		fwd.Add(1)
		go func() {
			defer fwd.Done()
			t.forward(sub)
		}()
	}
	select {
	case <-rt.Done():
	case <-in.done:
	}
	_ = rt.Close() // ends the Subscriptions, and so the forwarders
	fwd.Wait()
	return rt.Err()
}

// forward sends one Subscription's updates to ReadBatch until it ends.
func (t *target) forward(sub *plc.Subscription) {
	in := t.in
	for u := range sub.C() {
		if u.Dropped > 0 {
			in.metrics.notificationsDropped.Incr(int64(u.Dropped), t.label)
		}
		if !in.send(service.MessageBatch{t.makeMessage(u.Symbol, u.Value, u.Time)}) {
			return
		}
		in.metrics.lastReadSuccess.Set(time.Now().Unix(), t.label)
	}
}

// poll reads every symbol once per interval until the Runtime ends.
func (t *target) poll(rt *plc.RuntimeService) error {
	in := t.in
	names := make([]string, len(t.conf.symbols))
	for i, s := range t.conf.symbols {
		names[i] = s.name
	}
	for {
		start := time.Now()
		batch := t.readOnce(rt, names, start)
		if len(batch) > 0 && !in.send(batch) {
			return nil
		}
		select {
		case <-rt.Done():
			return rt.Err()
		case <-in.done:
			return nil
		case <-time.After(t.conf.interval - time.Since(start)):
		}
	}
}

// readOnce reads names in one request and returns their messages. A failed
// read is counted and logged and returns nothing; the Runtime's end, if that is
// why, is seen by poll.
func (t *target) readOnce(rt *plc.RuntimeService, names []string, start time.Time) service.MessageBatch {
	in := t.in
	m := in.metrics
	// ads.read times and traces the PLC round trip itself; Bento's own input_ads
	// span and input_latency_ns timer start only once ReadBatch returns.
	readCtx, span := startADSReadSpan(in.ctx, in.tracer, in.router, t.label, len(names))
	values, err := rt.ReadValues(readCtx, names)
	m.readLatency.Timing(time.Since(start).Nanoseconds(), t.label)
	// The span ends before any message is built from this read, so Bento's
	// InitSpan creates input_ads as ads.read's child rather than reusing it.
	finishADSReadSpan(span, len(values), err)

	// A *BatchError names the symbols that failed and leaves the rest in values;
	// any other error means the read as a whole failed.
	var batchErr *plc.BatchError
	switch {
	case err == nil:
		m.reads.Incr(1, t.label, readResultOK)
	case errors.As(err, &batchErr):
		m.reads.Incr(1, t.label, readResultPartial)
		m.symbolsFailed.Incr(int64(len(batchErr.Items)), t.label)
		for _, item := range batchErr.Items {
			in.log.Warnf("Target %s: read failed: %v", t.label, item)
		}
	default:
		m.reads.Incr(1, t.label, readResultError)
		m.readErrors.Incr(1, t.label, classifyReadError(err))
		if !in.closed() {
			in.log.Warnf("Target %s: read failed: %v", t.label, err)
		}
		return nil
	}
	if len(values) > 0 {
		m.lastReadSuccess.Set(time.Now().Unix(), t.label)
	}

	// Type metadata on first use: a single-symbol lookup, cached.
	for _, name := range names {
		if _, ok := t.meta[name]; !ok {
			if view, viewErr := rt.Symbol(in.ctx, name); viewErr == nil {
				t.meta[name] = symbolMetaFrom(view)
			}
		}
	}

	// A background context, not in.ctx, so a message's context does not end when
	// the input closes.
	spanCtx := trace.ContextWithSpan(context.Background(), span)
	msgs := make(service.MessageBatch, 0, len(values))
	for _, name := range names {
		if val, ok := values[name]; ok {
			msgs = append(msgs, t.makeMessage(name, val, start).WithContext(spanCtx))
		}
	}
	return msgs
}

// ended records the end of a Runtime that had connected, caused by err.
func (t *target) ended(err error) {
	in := t.in
	m := in.metrics
	in.log.Warnf("Target %s: runtime connection ended: %v", t.label, err)
	m.disconnects.Incr(1, t.label)
	m.runtimeEnds.Incr(1, t.label, classifyRuntimeEnd(err))
	if errors.Is(err, plc.ErrSymbolsChanged) {
		m.symbolVersionChanges.Incr(1, t.label)
	}
	m.adsConnected.Set(0, t.label)
	t.lost = true
}

// setPLCState sets both PLC-state gauges from one reading.
func (t *target) setPLCState(state ams.State) {
	t.in.metrics.plcRunning.Set(plcRunningValue(state), t.label)
	t.in.metrics.plcState.Set(int64(state), t.label)
}

// makeMessage builds the message for one symbol's value: the value converted to
// Bento's types as structured content, the target and the symbol's name and type
// as metadata, and ts (when the value was sampled) as the RFC 3339 "timestamp".
func (t *target) makeMessage(symbol string, value any, ts time.Time) *service.Message {
	msg := service.NewMessage(nil)
	msg.SetStructuredMut(toBento(value, t.conf.enums))
	msg.MetaSet("ads_target", t.label)
	msg.MetaSet("symbol_name", symbol)
	msg.MetaSet("timestamp", ts.Format(time.RFC3339Nano))
	if m, ok := t.meta[symbol]; ok {
		msg.MetaSet("data_type", m.dataType)
		msg.MetaSet("data_size", strconv.FormatUint(uint64(m.size), 10))
		if m.baseType != "" {
			msg.MetaSet("base_type", m.baseType)
		}
		if m.rangeMin != nil {
			msg.MetaSet("range_min", strconv.FormatInt(*m.rangeMin, 10))
		}
		if m.rangeMax != nil {
			msg.MetaSet("range_max", strconv.FormatInt(*m.rangeMax, 10))
		}
	}
	return msg
}

// startADSReadSpan starts the "ads.read" span for one PLC round trip, tagged
// with its router, target and request size. The returned context carries the
// span and should be passed to the read call itself.
func startADSReadSpan(ctx context.Context, tracer trace.Tracer, router, target string, requested int) (context.Context, trace.Span) {
	return tracer.Start(ctx, "ads.read", trace.WithAttributes(
		attribute.String("ads.router", routerName(router)),
		attribute.String("ads.target", target),
		attribute.Int("ads.symbols.requested", requested),
	))
}

// finishADSReadSpan records a read's outcome and ends the span. err is nil on
// full success or a *plc.BatchError on a partial batch (see ReadValues); any
// other error means the read as a whole failed. A partial batch is recorded as
// an error on the span but only fails its status when nothing came back at all.
func finishADSReadSpan(span trace.Span, returned int, err error) {
	defer span.End()
	span.SetAttributes(attribute.Int("ads.symbols.returned", returned))
	if err == nil {
		return
	}
	span.RecordError(err)
	var batchErr *plc.BatchError
	if errors.As(err, &batchErr) {
		span.SetAttributes(attribute.Int("ads.symbols.failed", len(batchErr.Items)))
		if returned > 0 {
			return
		}
	}
	span.SetStatus(codes.Error, err.Error())
}
