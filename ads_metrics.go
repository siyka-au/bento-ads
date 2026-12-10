package bentoads

import (
	"context"
	"errors"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/plc"

	"github.com/warpstreamlabs/bento/public/service"
)

// Read result labels for the ads_reads counter.
const (
	readResultOK      = "ok"
	readResultPartial = "partial"
	readResultError   = "error"
)

// Bounded reasons for the ads_read_errors counter. Kept small and fixed so the
// metric's cardinality never grows with the PLC's vocabulary of ADS return
// codes -- a dashboard or alert written against these five values never needs
// to change.
const (
	readErrorTimeout  = "timeout"
	readErrorRouter   = "router"
	readErrorDevice   = "device"
	readErrorCanceled = "canceled"
	readErrorOther    = "other"
)

// allReadErrorReasons lists every value classifyReadError can return, for
// initialising the counter's label series at construction. Prometheus's
// increase() cannot see a counter's first increment if the series does not
// already exist at zero.
var allReadErrorReasons = []string{
	readErrorTimeout, readErrorRouter, readErrorDevice, readErrorCanceled, readErrorOther,
}

// classifyReadError maps a ReadValues failure to one of the reasons above.
//
// Order matters. ams.RouterError is checked before any ReturnCode check: it
// deliberately does not unwrap to ams.ReturnCode (see go-ads' RouterError.Is),
// specifically so a router-level rejection -- the request never reaching a
// service that could answer -- is never mistaken for a per-item PLC verdict.
// The incident this metric exists for was exactly a RouterError: "AMS router:
// 0x001A: TCP send error".
func classifyReadError(err error) string {
	if err == nil {
		return readErrorOther
	}
	if errors.Is(err, context.Canceled) {
		return readErrorCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return readErrorTimeout
	}
	var routerErr ams.RouterError
	if errors.As(err, &routerErr) {
		return readErrorRouter
	}
	// ADS-level timeouts the PLC or the sync client itself reports as a return
	// code, as opposed to the Go context deadline checked above. Checked only
	// after the RouterError branch: a router rejection can carry any code, and
	// must stay "router" rather than fall into "timeout" by coincidence of the
	// code it happened to carry.
	if errors.Is(err, ams.ReturnCodeDeviceTimeout) ||
		errors.Is(err, ams.ReturnCodeClientSyncTimeout) ||
		errors.Is(err, ams.ReturnCodeWsaeTimedOut) {
		return readErrorTimeout
	}
	var rc ams.ReturnCode
	if errors.As(err, &rc) {
		return readErrorDevice
	}
	return readErrorOther
}

// plcRunningValue is the ads_plc_running gauge's value for a given runtime
// state: 1 only in ams.StateRun, 0 for everything else (CONFIG, STOP, an
// unknown/unread state, ...). ads_plc_state carries the numeric state itself
// for anyone who needs the detail.
func plcRunningValue(state ams.State) int64 {
	if state == ams.StateRun {
		return 1
	}
	return 0
}

// Bounded causes for the ads_runtime_ends counter: why a PLC Runtime ended
// (go-ads is fail-fast, so every loss ends the Runtime and Bento reconnects).
const (
	runtimeEndDisconnected   = "disconnected"
	runtimeEndLinkSilent     = "link_silent"
	runtimeEndPLCRestarted   = "plc_restarted"
	runtimeEndSymbolsChanged = "symbols_changed"
	runtimeEndNoRoute        = "no_route"
	runtimeEndClosed         = "closed"
	runtimeEndOther          = "other"
)

// allRuntimeEndCauses lists every value classifyRuntimeEnd can return, for
// initialising the counter's label series at zero.
var allRuntimeEndCauses = []string{
	runtimeEndDisconnected, runtimeEndLinkSilent, runtimeEndPLCRestarted,
	runtimeEndSymbolsChanged, runtimeEndNoRoute, runtimeEndClosed, runtimeEndOther,
}

// classifyRuntimeEnd maps a Runtime's Err to one of the causes above.
//
// Order matters: the specific verdicts are checked before ErrDisconnected,
// which a silent link (and other transport losses) also wrap. no_route is the
// in-process AMS router answering 0x7 because its link to the PLC dropped.
func classifyRuntimeEnd(err error) string {
	switch {
	case err == nil:
		return runtimeEndOther
	case errors.Is(err, plc.ErrClosed), errors.Is(err, adsclient.ErrClosed):
		return runtimeEndClosed
	case errors.Is(err, plc.ErrSymbolsChanged):
		return runtimeEndSymbolsChanged
	case errors.Is(err, plc.ErrPLCRestarted):
		return runtimeEndPLCRestarted
	case errors.Is(err, adsclient.ErrLinkSilent):
		return runtimeEndLinkSilent
	case errors.Is(err, ams.ErrNoRoute):
		return runtimeEndNoRoute
	case errors.Is(err, adsclient.ErrDisconnected), errors.Is(err, adsclient.ErrTransportClosed):
		return runtimeEndDisconnected
	}
	return runtimeEndOther
}

// inputMetrics are the ads input's metrics. Each has a "target" label, the
// target's AMS address, first; the series of a target start at zero
// (initTarget) so increase() sees the first real increment.
type inputMetrics struct {
	// go-ads is fail-fast: a lost connection, a PLC restart or a program download
	// ends the Runtime, and the target connects again. disconnects counts the
	// Runtime ends, reconnects the connects that succeed after one,
	// reconnectFailures those that fail after one, and runtimeEnds labels each end
	// with its cause (classifyRuntimeEnd).
	disconnects       *service.MetricCounter
	reconnects        *service.MetricCounter
	reconnectFailures *service.MetricCounter
	runtimeEnds       *service.MetricCounter

	// adsConnected is the current state (1 connected, 0 not): "ads_connected ==
	// 0" is a direct alerting condition, which a counter cannot express.
	adsConnected *service.MetricGauge

	// reads, readErrors, symbolsFailed and readLatency instrument interval reads.
	// lastReadSuccess is a data-liveness signal for both modes.
	reads           *service.MetricCounter
	readErrors      *service.MetricCounter
	symbolsFailed   *service.MetricCounter
	readLatency     *service.MetricTimer
	lastReadSuccess *service.MetricGauge

	// plcRunning and plcState track the PLC runtime state (ams.State).
	plcRunning *service.MetricGauge
	plcState   *service.MetricGauge

	// symbolVersionChanges counts the Runtime ends caused by a program download;
	// notificationsDropped adds up Update.Dropped, samples lost before an update
	// reached the input.
	symbolVersionChanges *service.MetricCounter
	notificationsDropped *service.MetricCounter
}

func newInputMetrics(m *service.Metrics) *inputMetrics {
	return &inputMetrics{
		disconnects:          m.NewCounter("ads_disconnects", "target"),
		reconnects:           m.NewCounter("ads_reconnects", "target"),
		reconnectFailures:    m.NewCounter("ads_reconnect_failures", "target"),
		runtimeEnds:          m.NewCounter("ads_runtime_ends", "target", "cause"),
		adsConnected:         m.NewGauge("ads_connected", "target"),
		reads:                m.NewCounter("ads_reads", "target", "result"),
		readErrors:           m.NewCounter("ads_read_errors", "target", "reason"),
		symbolsFailed:        m.NewCounter("ads_symbols_failed", "target"),
		readLatency:          m.NewTimer("ads_read_latency_ns", "target"),
		lastReadSuccess:      m.NewGauge("ads_last_read_success", "target"),
		plcRunning:           m.NewGauge("ads_plc_running", "target"),
		plcState:             m.NewGauge("ads_plc_state", "target"),
		symbolVersionChanges: m.NewCounter("ads_symbol_version_changes", "target"),
		notificationsDropped: m.NewCounter("ads_notifications_dropped", "target"),
	}
}

// initTarget starts every counter series of a target at zero.
func (m *inputMetrics) initTarget(target string) {
	for _, result := range []string{readResultOK, readResultPartial, readResultError} {
		m.reads.Incr(0, target, result)
	}
	for _, reason := range allReadErrorReasons {
		m.readErrors.Incr(0, target, reason)
	}
	for _, cause := range allRuntimeEndCauses {
		m.runtimeEnds.Incr(0, target, cause)
	}
	for _, c := range []*service.MetricCounter{
		m.disconnects, m.reconnects, m.reconnectFailures, m.symbolsFailed,
		m.symbolVersionChanges, m.notificationsDropped,
	} {
		c.Incr(0, target)
	}
	m.adsConnected.Set(0, target)
}
