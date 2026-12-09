// Ported from github.com/RuneRoven/benthosADS (adsPlugin.go, commit 7f7c0e5).
// Original work Copyright (c) 2024 Daniel Helmersson, MIT License. See LICENSE.

package bentoads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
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

type plcSymbol struct {
	name      string
	maxDelay  time.Duration
	cycleTime time.Duration
}

// symbolMeta is what makeMessage needs to label a value, keyed by the symbol
// name exactly as configured (subscribe and read now echo that spelling back
// in Update.Symbol and ReadValues, so no casing normalisation is needed).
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

func sanitize(s string) string {
	re := regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	return re.ReplaceAllString(s, "_")
}

// createSymbolList parses symbol strings into plcSymbol structs.
// Format: "name" or "name:maxDelayMs:cycleTimeMs"
func createSymbolList(s []string, defaultCycleTime int, defaultMaxDelay int) []plcSymbol {
	var result []plcSymbol
	for _, symbol := range s {
		colons := strings.Count(symbol, ":")
		var sym plcSymbol
		if colons != 2 {
			parts := strings.Split(symbol, ":")
			if len(parts) > 0 {
				sym.name = parts[0]
			}
			sym.maxDelay = time.Duration(defaultMaxDelay) * time.Millisecond
			sym.cycleTime = time.Duration(defaultCycleTime) * time.Millisecond
		} else {
			parts := strings.Split(symbol, ":")
			sym.name = parts[0]
			maxDelay, err1 := strconv.Atoi(parts[1])
			if err1 != nil {
				maxDelay = defaultMaxDelay
			}
			cycleTime, err2 := strconv.Atoi(parts[2])
			if err2 != nil {
				cycleTime = defaultCycleTime
			}
			sym.maxDelay = time.Duration(maxDelay) * time.Millisecond
			sym.cycleTime = time.Duration(cycleTime) * time.Millisecond
		}
		result = append(result, sym)
	}
	return result
}

type adsCommInput struct {
	targetIP    string
	targetAMS   string
	targetNetID ams.NetID
	targetPort  int
	runtimePort int
	// hostNetID is the in-process AMS router's Net ID in peer mode; zero is
	// "auto" (derived from the local IP that reaches targetIP).
	hostNetID        ams.NetID
	readType         string
	cycleTime        int
	maxDelay         int
	intervalTime     time.Duration
	requestTimeout   time.Duration
	log              *service.Logger
	symbols          []plcSymbol
	notificationChan chan plc.Update
	transmissionMode ams.TransMode

	// mu guards handler. Bento calls Connect and ReadBatch from one goroutine
	// and Close from another, so readers take a snapshot via session() and
	// never touch the field directly.
	mu      sync.Mutex
	handler *plc.RuntimeService

	// peer is the shared in-process AMS router (peer mode only), acquired on the
	// first Connect and kept across reconnects until Close calls releasePeer:
	// the router redials a dropped PLC link by itself. Guarded by mu.
	peer        peerRouter
	releasePeer func()

	// lost is set when a Runtime ended and cleared by the next successful
	// Connect; it tells a reconnect (and a failed reconnect) from the first
	// connect. Guarded by mu.
	lost bool

	// Shutdown signal — closed once by Close() to unblock ReadBatchNotification.
	// Created in the constructor and never reassigned.
	done      chan struct{}
	closeOnce sync.Once

	// Symbol metadata for labelling messages, keyed by symbol name as
	// configured. Filled from SubscribeResult in notification mode; filled
	// lazily via Symbol() on first use in pull mode.
	meta map[string]symbolMeta

	loadSymbols bool
	localMode   bool

	// enums selects how an enum value renders in the message body; see the
	// "enums" config field.
	enums enumMode

	// Route registration settings
	routeUsername    string
	routePassword    string
	routeHostAddress string

	adsLogger *slog.Logger

	// go-ads is fail-fast: a lost connection, a PLC restart or a program
	// download ends the Runtime, and Bento's own retry calls Connect again.
	// disconnects counts the Runtime ends, reconnects the Connects that succeed
	// after one, and runtimeEnds labels each end with its cause
	// (classifyRuntimeEnd).
	disconnects *service.MetricCounter
	reconnects  *service.MetricCounter
	runtimeEnds *service.MetricCounter

	// adsConnected is the current transport state (1 connected, 0 not), as
	// opposed to disconnects/reconnects above which count the transitions.
	// "ads_connected == 0" is a direct alerting condition; a counter alone
	// cannot express "down right now".
	adsConnected *service.MetricGauge

	// reconnectFailures counts the Connects that fail after a Runtime ended (a
	// failed first connect is not a reconnect). The incident this was added for
	// saw repeated SumRead timeouts with no disconnect ever declared, so this and
	// the read metrics below are what would have moved instead.
	reconnectFailures *service.MetricCounter

	// reads/readErrors/symbolsFailed instrument ReadBatchPull (readType:
	// interval) only -- notification mode has no discrete PLC read to count.
	// lastReadSuccess is also updated from ReadBatchNotification: it is a
	// data-liveness signal ("is anything still arriving"), not a read-outcome
	// counter, so it applies to both modes.
	reads           *service.MetricCounter
	readErrors      *service.MetricCounter
	symbolsFailed   *service.MetricCounter
	lastReadSuccess *service.MetricGauge

	// plcRunning/plcState track the PLC runtime state, set from Info()
	// right after Connect and kept current via go-ads's
	// WithOnRuntimeStateChange. plcState is the numeric ams.State value --
	// see the README's metrics table for what each number means.
	plcRunning *service.MetricGauge
	plcState   *service.MetricGauge

	// symbolVersionChanges counts the Runtime ends caused by a program download
	// (plc.ErrSymbolsChanged). notificationsDropped adds up Update.Dropped, the
	// samples lost before an update reached this input. No symbol label on
	// notificationsDropped: one series per symbol would grow with the configured
	// symbol list, for a signal ("something is being dropped") that does not
	// need per-symbol detail to act on.
	symbolVersionChanges *service.MetricCounter
	notificationsDropped *service.MetricCounter

	// tracer and readLatency instrument the PLC read itself (interval mode
	// only); see ReadBatchPull.
	tracer      trace.Tracer
	readLatency *service.MetricTimer
}

var adsConf = service.NewConfigSpec().
	Summary("Creates an input that reads data from Beckhoff PLCs using ADS protocol. Based on benthosADS by Daniel Helmersson.").
	Description("This input plugin enables Bento to read data directly from Beckhoff PLCs using the ADS protocol. " +
		"Configure the plugin by specifying the PLC's IP address, runtime port, target AMS net ID, etc. " +
		"With localMode the input goes through the AMS router on this machine (TwinCAT). Otherwise (peer mode) it runs an AMS router " +
		"inside the process, which dials the PLC's AMS router at targetIP:targetPort; every ads input in the process shares that " +
		"router, with one link per PLC, so several inputs may read the same PLC or several PLCs.").
	Field(service.NewStringField("targetIP").Description("Address of the PLC's AMS router (peer mode). Not used with localMode.")).
	Field(service.NewStringField("targetAMS").Description("AMS Net ID of the PLC runtime's system.")).
	Field(service.NewIntField("targetPort").Description("TCP port of the PLC's AMS router (peer mode).").Default(48898)).
	Field(service.NewIntField("runtimePort").Description("Target runtime port. 851 for TwinCAT 3 (PLC1), 801 for TwinCAT 2.").Default(851)).
	Field(service.NewStringField("hostAMS").Description("AMS Net ID of the in-process AMS router (peer mode): the PLC's route must name it. " +
		"'auto' derives it from the local IPv4 address that reaches targetIP, plus .1.1. One per process: every ads input in peer mode " +
		"must give the same value, or 'auto'. Not used with localMode, where the TwinCAT router grants the address.").Default("auto")).
	Field(service.NewStringField("readType").Description("Read type, interval or notification (default).").Default("notification")).
	Field(service.NewIntField("maxDelay").Description("Max delay time after value change before PLC should send message, in milliseconds.").Default(100)).
	Field(service.NewIntField("cycleTime").Description("Requested read interval for PLC to scan for changes (notification mode), in milliseconds.").Default(1000)).
	Field(service.NewIntField("intervalTime").Description("Interval between reads in milliseconds for interval read type.").Default(1000)).
	Field(service.NewStringField("logLevel").Description("go-ads log level: trace, debug, info, warn, error, or disabled. " +
		"disabled drops everything, including link loss, the PLC leaving RUN and restart detection, so it is " +
		"rarely what you want; records are also subject to Bento's own logger.level.").Default("warn")).
	Field(service.NewIntField("requestTimeout").Description("Timeout for individual ADS requests in milliseconds.").Default(5000)).
	Field(service.NewStringField("transmissionMode").Description("Notification transmission mode: serverOnChange (default), serverCycle, serverOnChange2, serverCycle2.").Default("serverOnChange")).
	Field(service.NewStringField("routeUsername").Description("Username for UDP route registration on the PLC (peer mode). If set with routePassword, the route is registered when the PLC has none for hostAMS, on the first connect and on every redial of the link.").Default("")).
	Field(service.NewStringField("routePassword").Description("Password for UDP route registration on the PLC.").Default("")).
	Field(service.NewStringField("routeHostAddress").Description("The address the PLC should use to reach this client. Auto-detected from outbound connection if empty.").Default("")).
	Field(service.NewBoolField("loadSymbols").Description("Download the full symbol and datatype table from the PLC on connect. Required for struct and array symbols. May cause a brief real-time jitter on the PLC; use with care on large programs.").Default(false)).
	Field(service.NewStringEnumField("enums", "number", "name", "both").Description("How an enum value renders in the message body. 'number' is its declared integer value (default, unchanged from before go-ads decoded enums at all). 'name' is its declared constant name, or the number for a value the PLC holds that the enum doesn't declare. 'both' is {\"name\": ..., \"value\": ...}, name omitted when unknown.").Default("number")).
	Field(service.NewBoolField("localMode").Description("Connect through the AMS router on this machine (TwinCAT: 127.0.0.1:48898 on Windows; the AMS router socket on Linux) and let it assign the local AMS address, instead of the in-process router. Use for a runtime on the same host, or a remote PLC the TwinCAT router here already has a route to; targetAMS is the runtime's NetID. Required on a host where TwinCAT's router runs: peer mode would take over its link.").Default(false).Advanced()).
	Field(service.NewStringListField("symbols").Description("Symbols to read. Format: 'MAIN.var' or 'MAIN.var:maxDelayMs:cycleTimeMs'. " +
		"Examples: 'MAIN.counter', '.globalCounter', 'MAIN.var:50:100'"))

func newAdsCommInput(conf *service.ParsedConfig, mgr *service.Resources) (service.BatchInput, error) {
	m, err := adsCommInputFromConfig(conf, mgr)
	if err != nil {
		return nil, err
	}
	return service.AutoRetryNacksBatched(m), nil
}

func adsCommInputFromConfig(conf *service.ParsedConfig, mgr *service.Resources) (*adsCommInput, error) {
	logLevel, err := conf.FieldString("logLevel")
	if err != nil {
		return nil, err
	}
	adsLogger := slog.New(&bentoLogHandler{
		logger: mgr.Logger(),
		level:  slogLevelFromString(logLevel),
	})

	targetIP, err := conf.FieldString("targetIP")
	if err != nil {
		return nil, err
	}

	targetAMS, err := conf.FieldString("targetAMS")
	if err != nil {
		return nil, err
	}

	if addr, perr := netip.ParseAddr(targetIP); perr != nil || !addr.Is4() {
		return nil, fmt.Errorf("targetIP: %q is not a valid IPv4 address", targetIP)
	}
	targetNetID, err := ams.ParseNetID(targetAMS)
	if err != nil {
		return nil, fmt.Errorf("targetAMS: %w", err)
	}

	targetPort, err := conf.FieldInt("targetPort")
	if err != nil {
		return nil, err
	}

	runtimePort, err := conf.FieldInt("runtimePort")
	if err != nil {
		return nil, err
	}
	if runtimePort < 0 || runtimePort > 65535 {
		return nil, fmt.Errorf("runtimePort %d out of range 0–65535", runtimePort)
	}

	hostAMS, err := conf.FieldString("hostAMS")
	if err != nil {
		return nil, err
	}
	var hostNetID ams.NetID
	if hostAMS != "auto" && hostAMS != "" {
		if hostNetID, err = ams.ParseNetID(hostAMS); err != nil {
			return nil, fmt.Errorf("hostAMS: %w", err)
		}
	}

	readType, err := conf.FieldString("readType")
	if err != nil {
		return nil, err
	}
	if readType != "notification" && readType != "interval" {
		return nil, errors.New("readType must be 'notification' or 'interval'")
	}

	maxDelay, err := conf.FieldInt("maxDelay")
	if err != nil {
		return nil, err
	}

	cycleTime, err := conf.FieldInt("cycleTime")
	if err != nil {
		return nil, err
	}

	symbols, err := conf.FieldStringList("symbols")
	if err != nil {
		return nil, err
	}

	intervalTimeInt, err := conf.FieldInt("intervalTime")
	if err != nil {
		return nil, err
	}

	requestTimeoutInt, err := conf.FieldInt("requestTimeout")
	if err != nil {
		return nil, err
	}

	transmissionModeStr, err := conf.FieldString("transmissionMode")
	if err != nil {
		return nil, err
	}
	var transmissionMode ams.TransMode
	if err = transmissionMode.UnmarshalText([]byte(transmissionModeStr)); err != nil {
		return nil, fmt.Errorf("transmissionMode: %w", err)
	}

	routeUsername, err := conf.FieldString("routeUsername")
	if err != nil {
		return nil, err
	}

	routePassword, err := conf.FieldString("routePassword")
	if err != nil {
		return nil, err
	}

	routeHostAddress, err := conf.FieldString("routeHostAddress")
	if err != nil {
		return nil, err
	}

	loadSymbols, err := conf.FieldBool("loadSymbols")
	if err != nil {
		return nil, err
	}

	localMode, err := conf.FieldBool("localMode")
	if err != nil {
		return nil, err
	}

	enums, err := conf.FieldString("enums")
	if err != nil {
		return nil, err
	}

	symbolList := createSymbolList(symbols, cycleTime, maxDelay)
	m := &adsCommInput{
		targetIP:         targetIP,
		targetAMS:        targetAMS,
		targetNetID:      targetNetID,
		targetPort:       targetPort,
		runtimePort:      runtimePort,
		hostNetID:        hostNetID,
		readType:         readType,
		maxDelay:         maxDelay,
		cycleTime:        cycleTime,
		symbols:          symbolList,
		log:              mgr.Logger(),
		intervalTime:     time.Duration(intervalTimeInt) * time.Millisecond,
		requestTimeout:   time.Duration(requestTimeoutInt) * time.Millisecond,
		notificationChan: make(chan plc.Update, 4096),
		done:             make(chan struct{}),
		transmissionMode: transmissionMode,
		loadSymbols:      loadSymbols,
		localMode:        localMode,
		enums:            enumMode(enums),
		routeUsername:    routeUsername,
		routePassword:    routePassword,
		routeHostAddress: routeHostAddress,
		adsLogger:        adsLogger,
		disconnects:      mgr.Metrics().NewCounter("ads_disconnects"),
		reconnects:       mgr.Metrics().NewCounter("ads_reconnects"),
		runtimeEnds:      mgr.Metrics().NewCounter("ads_runtime_ends", "cause"),
		tracer:           mgr.OtelTracer().Tracer(tracerName),
		readLatency:      mgr.Metrics().NewTimer("ads_read_latency_ns"),

		adsConnected:      mgr.Metrics().NewGauge("ads_connected"),
		reconnectFailures: mgr.Metrics().NewCounter("ads_reconnect_failures"),
		reads:             mgr.Metrics().NewCounter("ads_reads", "result"),
		readErrors:        mgr.Metrics().NewCounter("ads_read_errors", "reason"),
		symbolsFailed:     mgr.Metrics().NewCounter("ads_symbols_failed"),
		lastReadSuccess:   mgr.Metrics().NewGauge("ads_last_read_success"),

		plcRunning:           mgr.Metrics().NewGauge("ads_plc_running"),
		plcState:             mgr.Metrics().NewGauge("ads_plc_state"),
		symbolVersionChanges: mgr.Metrics().NewCounter("ads_symbol_version_changes"),
		notificationsDropped: mgr.Metrics().NewCounter("ads_notifications_dropped"),
	}

	// Initialise every label series at zero so increase() can see the first
	// real increment instead of treating it as the series' birth.
	for _, result := range []string{readResultOK, readResultPartial, readResultError} {
		m.reads.Incr(0, result)
	}
	for _, reason := range allReadErrorReasons {
		m.readErrors.Incr(0, reason)
	}
	for _, cause := range allRuntimeEndCauses {
		m.runtimeEnds.Incr(0, cause)
	}
	// Unlabelled counters only get a series on their first Incr too, and these
	// are the ones alerts watch (disconnects, reconnect failures, drops).
	for _, c := range []*service.MetricCounter{
		m.disconnects, m.reconnects, m.reconnectFailures, m.symbolsFailed,
		m.symbolVersionChanges, m.notificationsDropped,
	} {
		c.Incr(0)
	}

	return m, nil
}

func init() {
	err := service.RegisterBatchInput(
		"ads", adsConf,
		func(conf *service.ParsedConfig, mgr *service.Resources) (service.BatchInput, error) {
			return newAdsCommInput(conf, mgr)
		})
	if err != nil {
		panic(err)
	}
}

// session returns the current handler, or nil when not connected.
func (g *adsCommInput) session() *plc.RuntimeService {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.handler
}

// dropSession clears handler if it is still sess and closes sess in the
// background (which ends its Subscriptions and closes its Connection). It is a
// no-op on the handler if Close or a reconnect already replaced it.
func (g *adsCommInput) dropSession(sess *plc.RuntimeService) {
	g.mu.Lock()
	if g.handler == sess {
		g.handler = nil
	}
	g.mu.Unlock()
	go func() { _ = sess.Close() }()
}

// onRuntimeEnded records the end of sess (Done is closed) and drops it, so the
// next ReadBatch returns ErrNotConnected and Bento calls Connect again. An end
// caused by this input's own Close is not counted.
func (g *adsCommInput) onRuntimeEnded(sess *plc.RuntimeService) {
	err := sess.Err()
	if !g.closed() {
		g.log.Warnf("PLC runtime connection ended: %v", err)
		g.disconnects.Incr(1)
		g.runtimeEnds.Incr(1, classifyRuntimeEnd(err))
		if errors.Is(err, plc.ErrSymbolsChanged) {
			g.symbolVersionChanges.Incr(1)
		}
		g.adsConnected.Set(0)
		g.mu.Lock()
		g.lost = true
		g.mu.Unlock()
	}
	g.dropSession(sess)
}

func (g *adsCommInput) closed() bool {
	select {
	case <-g.done:
		return true
	default:
		return false
	}
}

// onADSRuntimeStateChange backs go-ads's WithOnRuntimeStateChange. from is
// unused: the gauges only need where the PLC is now, not where it was.
func (g *adsCommInput) onADSRuntimeStateChange(_, to ams.State) {
	g.setPLCState(to)
}

// setPLCState sets both PLC-state gauges from one reading.
func (g *adsCommInput) setPLCState(state ams.State) {
	g.plcRunning.Set(plcRunningValue(state))
	g.plcState.Set(int64(state))
}

// peerConfig is what this input asks of the shared in-process AMS router.
func (g *adsCommInput) peerConfig() peerCfg {
	return peerCfg{
		url:              "ams://" + net.JoinHostPort(g.targetIP, strconv.Itoa(g.targetPort)),
		host:             g.targetIP,
		targetNetID:      g.targetNetID,
		hostNetID:        g.hostNetID,
		routeUsername:    g.routeUsername,
		routePassword:    g.routePassword,
		routeHostAddress: g.routeHostAddress,
	}
}

// newConnection returns an undialled Connection: to the AMS router on this
// machine in localMode, otherwise a client of the shared in-process router,
// which this input joins on its first call and leaves in Close.
func (g *adsCommInput) newConnection(ctx context.Context) (*adsclient.Connection, error) {
	opts := []adsclient.ConnectionOption{adsclient.WithLogger(g.adsLogger)}
	if g.requestTimeout > 0 {
		opts = append(opts, adsclient.WithRequestTimeout(g.requestTimeout))
	}
	if g.localMode {
		return adsclient.New(opts...)
	}

	g.mu.Lock()
	r := g.peer
	g.mu.Unlock()
	if r == nil {
		cfg := g.peerConfig()
		if cfg.routeUsername != "" && cfg.routePassword != "" {
			g.log.Infof("Route will be registered on %s if it has none", g.targetIP)
		}
		var release func()
		var err error
		if r, release, err = peers.acquire(ctx, cfg, g.adsLogger); err != nil {
			return nil, err
		}
		g.mu.Lock()
		if g.closed() {
			g.mu.Unlock()
			release()
			return nil, service.ErrEndOfInput
		}
		g.peer, g.releasePeer = r, release
		g.mu.Unlock()
	}
	return r.NewClient(opts...)
}

func (g *adsCommInput) Connect(ctx context.Context) error {
	if g.closed() {
		return service.ErrEndOfInput
	}
	if g.session() != nil {
		return nil
	}

	g.log.Infof("Creating new connection")
	err := g.connect(ctx)
	g.mu.Lock()
	lost := g.lost
	if err == nil {
		g.lost = false
	}
	g.mu.Unlock()
	switch {
	case err == nil:
		g.adsConnected.Set(1)
		if lost {
			g.reconnects.Incr(1)
		}
	case lost && !errors.Is(err, service.ErrEndOfInput):
		g.reconnectFailures.Incr(1)
	}
	return err
}

func (g *adsCommInput) connect(ctx context.Context) error {
	conn, err := g.newConnection(ctx)
	if err != nil {
		g.log.Errorf("Failed to create connection: %v", err)
		return err
	}

	// plc.Connect dials conn and owns it from here on (it closes it on failure).
	// ctx bounds only the dial and the Runtime's setup; the Runtime outlives it,
	// and Close ends it. It fails fast: a drop, a PLC restart or a download ends
	// the Runtime (Done, Err), and ReadBatch then hands Bento ErrNotConnected.
	g.log.Infof("Connecting to PLC")
	svc := conn.System(g.targetNetID).Port(ams.Port(g.runtimePort))
	sess, err := plc.Connect(ctx, svc,
		plc.WithLogger(g.adsLogger),
		plc.WithOnRuntimeStateChange(g.onADSRuntimeStateChange),
	)
	if err != nil {
		g.log.Errorf("Failed to connect to PLC %s:%d: %v", g.targetAMS, g.runtimePort, err)
		return err
	}

	success := false
	defer func() {
		if !success {
			_ = sess.Close()
		}
	}()

	if info := sess.Info(); info.RuntimeKnown {
		g.setPLCState(info.Runtime)
	}

	g.meta = make(map[string]symbolMeta, len(g.symbols))

	if g.loadSymbols {
		g.log.Infof("Loading symbol and datatype table from PLC (loadSymbols=true)")
		if err = sess.LoadSymbols(ctx); err != nil {
			g.log.Errorf("LoadSymbols failed: %v", err)
			return err
		}
		g.log.Infof("Symbol table loaded")
	}

	var subs []*plc.Subscription
	if g.readType == "notification" {
		configs := make([]plc.NotificationConfig, len(g.symbols))
		for i, symbol := range g.symbols {
			configs[i] = plc.NotificationConfig{
				Symbol:    symbol.name,
				MaxDelay:  symbol.maxDelay,
				CycleTime: symbol.cycleTime,
				Mode:      g.transmissionMode,
			}
		}

		// Registration is per item: a nil entry is a symbol that failed, with its
		// reason in the *adsclient.SubscribeAllError. A nil slice means nothing
		// could be attempted. Subscriptions end with the Runtime, so closing
		// sess (on failure below, or in dropSession/Close) closes them too.
		all, err := sess.SubscribeAll(ctx, configs)
		if all == nil && err != nil {
			g.log.Errorf("Batch subscribe failed: %v", err)
			return err
		}
		var subErr *adsclient.SubscribeAllError
		errors.As(err, &subErr)
		for i, sub := range all {
			if sub == nil {
				reason := err
				if subErr != nil && i < len(subErr.Errs) {
					reason = subErr.Errs[i]
				}
				g.log.Errorf("Notification symbol %q failed: %v", configs[i].Symbol, reason)
				continue
			}
			subs = append(subs, sub)
			g.meta[configs[i].Symbol] = symbolMetaFrom(sub.Symbol())
		}
		if len(subs) == 0 && len(configs) > 0 {
			return fmt.Errorf("no symbols registered for notifications (%d symbols all failed to resolve)", len(configs))
		}
		g.log.Infof("Registered %d/%d notification symbols", len(subs), len(configs))

		// TwinCAT sends each symbol's current value on subscribe; it becomes the
		// first ReadBatch, so the pipeline starts from the PLC's actual state.
	}

	// Publish under the lock, re-checking done so a Close that ran while we were
	// connecting can't miss this session and leak it.
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed() {
		return service.ErrEndOfInput
	}
	g.handler = sess
	success = true
	for _, sub := range subs {
		go g.forward(sub)
	}
	return nil
}

// forward moves one Subscription's updates into notificationChan, which every
// Subscription shares, until the Subscription ends (with its Runtime) or the
// input closes.
func (g *adsCommInput) forward(sub *plc.Subscription) {
	for u := range sub.C() {
		if u.Dropped > 0 {
			g.notificationsDropped.Incr(int64(u.Dropped))
		}
		select {
		case g.notificationChan <- u:
		case <-g.done:
			return
		}
	}
}

// makeMessage builds the message for one symbol's value: the value converted to
// Bento's types as structured content, the symbol's name and type as metadata,
// and ts (when the value was sampled) as the RFC 3339 "timestamp" metadata.
func (g *adsCommInput) makeMessage(symbol string, value any, ts time.Time) *service.Message {
	msg := service.NewMessage(nil)
	msg.SetStructuredMut(toBento(value, g.enums))
	msg.MetaSet("symbol_name", sanitize(symbol))
	msg.MetaSet("timestamp", ts.Format(time.RFC3339Nano))
	if m, ok := g.meta[symbol]; ok {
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
// with its target and request size. The returned context carries the span and
// should be passed to the read call itself.
func startADSReadSpan(ctx context.Context, tracer trace.Tracer, targetAMS, targetIP string, runtimePort, requested int) (context.Context, trace.Span) {
	return tracer.Start(ctx, "ads.read", trace.WithAttributes(
		attribute.String("ads.target.ams_net_id", targetAMS),
		attribute.String("ads.target.ip", targetIP),
		attribute.Int("ads.target.port", runtimePort),
		attribute.Int("ads.symbols.requested", requested),
	))
}

// finishADSReadSpan records a read's outcome and ends the span. err is nil on
// full success or a *plc.BatchError on a partial batch (see ReadValues);
// any other error means the read as a whole failed. A partial batch is
// recorded as an error on the span but only fails its status when nothing
// came back at all -- some data beats none.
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

func (g *adsCommInput) ReadBatchPull(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	g.log.Debugf("ReadBatchPull called")
	start := time.Now()
	sess := g.session()
	if sess == nil {
		return nil, nil, service.ErrNotConnected
	}

	names := make([]string, len(g.symbols))
	for i, symbol := range g.symbols {
		names[i] = symbol.name
	}

	// ads.read times and traces the PLC round trip itself; Bento's own
	// input_ads span and input_latency_ns timer start only once ReadBatch
	// returns, so on their own they measure read-to-acknowledge, not the read.
	readCtx, span := startADSReadSpan(ctx, g.tracer, g.targetAMS, g.targetIP, g.runtimePort, len(names))
	readStart := time.Now()
	values, err := sess.ReadValues(readCtx, names)
	g.readLatency.Timing(time.Since(readStart).Nanoseconds())
	// Span ends here, before any message is built from this read, so Bento's
	// InitSpan sees a non-recording span on the messages' context below and
	// creates input_ads as ads.read's child rather than reusing it.
	finishADSReadSpan(span, len(values), err)

	// A *BatchError names the symbols that failed and leaves the rest in values;
	// any other error means the read as a whole failed.
	var batchErr *plc.BatchError
	switch {
	case err == nil:
		g.reads.Incr(1, readResultOK)
	case errors.As(err, &batchErr):
		g.reads.Incr(1, readResultPartial)
		g.symbolsFailed.Incr(int64(len(batchErr.Items)))
		for _, item := range batchErr.Items {
			g.log.Warnf("Read failed: %v", item)
		}
	default:
		g.reads.Incr(1, readResultError)
		g.readErrors.Incr(1, classifyReadError(err))
		if g.closed() {
			return nil, nil, service.ErrEndOfInput
		}
		select {
		case <-sess.Done():
			g.onRuntimeEnded(sess)
			return nil, nil, service.ErrNotConnected
		default:
		}
		g.log.Warnf("Batch read failed (will retry): %v", err)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		return service.MessageBatch{}, func(_ context.Context, _ error) error { return nil }, nil
	}
	if len(values) > 0 {
		g.lastReadSuccess.Set(time.Now().Unix())
	}

	// Lazily populate type metadata on first use (a single-symbol lookup, no
	// extra round-trip once cached).
	for _, sym := range g.symbols {
		if _, ok := g.meta[sym.name]; !ok {
			if view, viewErr := sess.Symbol(ctx, sym.name); viewErr == nil {
				g.meta[sym.name] = symbolMetaFrom(view)
			}
		}
	}

	// A background context, not ctx, so a message's context does not inherit
	// ReadBatchPull's own cancellation once ReadBatch has returned.
	spanCtx := trace.ContextWithSpan(context.Background(), span)
	msgs := make(service.MessageBatch, 0, len(values))
	for _, symbol := range g.symbols {
		if val, ok := values[symbol.name]; ok {
			msg := g.makeMessage(symbol.name, val, start)
			msgs = append(msgs, msg.WithContext(spanCtx))
		}
	}

	if remaining := g.intervalTime - time.Since(start); remaining > 0 {
		select {
		case <-time.After(remaining):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return msgs, func(_ context.Context, _ error) error { return nil }, nil
}

// ReadBatchNotification has no PLC request to time or trace: it only drains
// updates the PLC already pushed to notificationChan, so it gets no ads.read
// span (see ReadBatchPull, interval mode, for that).
func (g *adsCommInput) ReadBatchNotification(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	g.log.Debugf("ReadBatchNotification called")

	// Short-lived context so ReadBatch returns periodically even with slow-changing symbols.
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// A nil session's Done channel is nil and never fires.
	sess := g.session()
	var sessDone <-chan struct{}
	if sess != nil {
		sessDone = sess.Done()
	}

	var first plc.Update
	select {
	case first = <-g.notificationChan:
	case <-g.done:
		return nil, nil, service.ErrEndOfInput
	case <-sessDone:
		g.onRuntimeEnded(sess)
		return nil, nil, service.ErrNotConnected
	case <-waitCtx.Done():
		return nil, func(_ context.Context, _ error) error { return nil }, nil
	}

	msgs := service.MessageBatch{g.makeMessage(first.Symbol, first.Value, first.Time)}
	// lastReadSuccess is a data-liveness signal, not a ReadBatchPull-only metric
	// (see the field's doc comment): a notification session that has gone
	// silent should trip the same staleness alert as a stalled interval read.
	g.lastReadSuccess.Set(time.Now().Unix())

	// Drain all pending notifications without blocking to keep the channel buffer available.
	for {
		select {
		case update := <-g.notificationChan:
			msgs = append(msgs, g.makeMessage(update.Symbol, update.Value, update.Time))
		default:
			return msgs, func(_ context.Context, _ error) error { return nil }, nil
		}
	}
}

func (g *adsCommInput) ReadBatch(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	g.log.Debugf("ReadBatch called")
	if g.readType == "notification" {
		return g.ReadBatchNotification(ctx)
	}
	return g.ReadBatchPull(ctx)
}

// Close shuts down the ADS connection.
//
//nolint:revive
func (g *adsCommInput) Close(ctx context.Context) error {
	g.log.Debugf("Close called")
	g.closeOnce.Do(func() { close(g.done) })
	g.adsConnected.Set(0)

	g.mu.Lock()
	sess := g.handler
	g.handler = nil
	release := g.releasePeer
	g.peer, g.releasePeer = nil, nil
	g.mu.Unlock()

	if sess != nil {
		g.log.Infof("Closing down, cleaning up PLC handles")
		if cerr := sess.Close(); cerr != nil && !errors.Is(cerr, plc.ErrClosed) {
			g.log.Warnf("Handler close error: %v", cerr)
		}
	}
	// After the Runtime, whose Connection is a client of the shared router.
	if release != nil {
		release()
	}
	return nil
}
