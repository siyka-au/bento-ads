package bentoads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/plc"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/warpstreamlabs/bento/public/service"
)

// newTestTracer returns a tracer backed by an in-memory SpanRecorder, for
// asserting on ads.read's name, attributes and status without a PLC.
func newTestTracer() (trace.Tracer, *tracetest.SpanRecorder) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	return tp.Tracer("test"), sr
}

func attrsOf(t *testing.T, span sdktrace.ReadOnlySpan) map[string]any {
	t.Helper()
	m := make(map[string]any, len(span.Attributes()))
	for _, kv := range span.Attributes() {
		m[string(kv.Key)] = kv.Value.AsInterface()
	}
	return m
}

func TestADSReadSpan_Success(t *testing.T) {
	tracer, sr := newTestTracer()
	_, span := startADSReadSpan(context.Background(), tracer, "plant", "1.2.3.4.1.1:851", 3)
	finishADSReadSpan(span, 3, nil)

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("got %d ended spans, want 1", len(ended))
	}
	got := ended[0]
	if got.Name() != "ads.read" {
		t.Errorf("span name = %q, want ads.read", got.Name())
	}

	attrs := attrsOf(t, got)
	want := map[string]any{
		"ads.router":            "plant",
		"ads.target":            "1.2.3.4.1.1:851",
		"ads.symbols.requested": int64(3),
		"ads.symbols.returned":  int64(3),
	}
	for k, wantV := range want {
		if attrs[k] != wantV {
			t.Errorf("attribute %s = %v, want %v", k, attrs[k], wantV)
		}
	}
	if got.Status().Code != codes.Unset {
		t.Errorf("status = %v, want Unset", got.Status().Code)
	}

	// Messages built from this read attach a background context carrying the
	// span, per readOnce -- check that context round-trips the SpanContext and
	// that the span is no longer recording, which is what lets Bento's InitSpan
	// start input_ads as ads.read's child instead of reusing it.
	msgCtx := trace.ContextWithSpan(context.Background(), span)
	fromMsg := trace.SpanFromContext(msgCtx)
	wantSC := span.SpanContext()
	gotSC := fromMsg.SpanContext()
	if gotSC.TraceID() != wantSC.TraceID() || gotSC.SpanID() != wantSC.SpanID() {
		t.Error("message context does not carry the read span's SpanContext")
	}
	if fromMsg.IsRecording() {
		t.Error("span is still recording after finishADSReadSpan, want ended")
	}
}

func TestADSReadSpan_LocalRouterName(t *testing.T) {
	tracer, sr := newTestTracer()
	_, span := startADSReadSpan(context.Background(), tracer, "", "1.2.3.4.1.1:851", 1)
	finishADSReadSpan(span, 1, nil)
	if got := attrsOf(t, sr.Ended()[0])["ads.router"]; got != "the local router" {
		t.Errorf("ads.router = %v, want the local router", got)
	}
}

func TestADSReadSpan_FatalErrorNoValues(t *testing.T) {
	tracer, sr := newTestTracer()
	_, span := startADSReadSpan(context.Background(), tracer, "plant", "1.2.3.4.1.1:851", 2)
	readErr := errors.New("transport failure")
	finishADSReadSpan(span, 0, readErr)

	got := sr.Ended()[0]
	if got.Status().Code != codes.Error {
		t.Errorf("status code = %v, want Error", got.Status().Code)
	}
	if got.Status().Description != readErr.Error() {
		t.Errorf("status description = %q, want %q", got.Status().Description, readErr.Error())
	}
	if len(got.Events()) == 0 {
		t.Error("RecordError did not add an event to the span")
	}
}

// A partial BatchError with some values still returned must be recorded on
// the span but must not fail its status -- some data beats none.
func TestADSReadSpan_PartialBatchErrorStillReturnsStatusOK(t *testing.T) {
	tracer, sr := newTestTracer()
	_, span := startADSReadSpan(context.Background(), tracer, "plant", "1.2.3.4.1.1:851", 3)
	batchErr := &plc.BatchError{
		Op: "read", Requested: 3, Succeeded: 2,
		Items: []plc.BatchItemError{{Symbol: "MAIN.x"}},
	}
	finishADSReadSpan(span, 2, batchErr)

	got := sr.Ended()[0]
	if got.Status().Code == codes.Error {
		t.Error("partial batch with some values returned marked the span failed, want Unset")
	}
	if len(got.Events()) == 0 {
		t.Error("partial batch error was not recorded on the span")
	}
	attrs := attrsOf(t, got)
	if attrs["ads.symbols.failed"] != int64(1) {
		t.Errorf("ads.symbols.failed = %v, want 1", attrs["ads.symbols.failed"])
	}
}

// A BatchError where nothing came back at all must fail the span: all data
// is missing, so this is indistinguishable from a wholly failed read.
func TestADSReadSpan_BatchErrorNoValuesReturnedFailsSpan(t *testing.T) {
	tracer, sr := newTestTracer()
	_, span := startADSReadSpan(context.Background(), tracer, "plant", "1.2.3.4.1.1:851", 2)
	batchErr := &plc.BatchError{
		Op: "read", Requested: 2, Succeeded: 0,
		Items: []plc.BatchItemError{{Symbol: "MAIN.x"}, {Symbol: "MAIN.y"}},
	}
	finishADSReadSpan(span, 0, batchErr)

	got := sr.Ended()[0]
	if got.Status().Code != codes.Error {
		t.Errorf("status code = %v, want Error", got.Status().Code)
	}
}

func testResources(opts ...service.MockResourcesOptFn) *service.Resources {
	if os.Getenv("ADS_TEST_TRACE") != "" {
		opts = append(opts, service.MockResourcesOptUseSlogger(
			slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	}
	return service.MockResources(opts...)
}

func parseTestInputWith(t *testing.T, yaml string, res *service.Resources) *adsInput {
	t.Helper()
	conf, err := adsConf.ParseYAML(yaml, nil)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	in, err := adsInputFromConfig(conf, res)
	if err != nil {
		t.Fatalf("build input: %v", err)
	}
	t.Cleanup(func() { _ = in.Close(context.Background()) })
	return in
}

func parseTestInput(t *testing.T, yaml string) *adsInput {
	t.Helper()
	return parseTestInputWith(t, yaml, testResources())
}

const minimalConfig = `
targets:
  - address: 127.0.0.1.1.1:851
    symbols:
      - name: MAIN.x
`

// targetYAML is a one-target config with extra target fields.
func targetYAML(address, extra string) string {
	return "targets:\n  - address: " + address + "\n" + extra
}

const oneSymbol = "    symbols: [ { name: a } ]\n"

func TestConfigDefaults(t *testing.T) {
	in := parseTestInput(t, minimalConfig)
	if in.router != "" {
		t.Errorf("router = %q, want empty (the local router)", in.router)
	}
	if in.requestTimeout != 5*time.Second {
		t.Errorf("request_timeout = %v, want 5s", in.requestTimeout)
	}
	if len(in.targets) != 1 {
		t.Fatalf("%d targets, want 1", len(in.targets))
	}
	tc := in.targets[0].conf
	if tc.addr.String() != "127.0.0.1.1.1:851" {
		t.Errorf("address = %v", tc.addr)
	}
	if tc.mode != "notification" || tc.interval != time.Second || tc.loadSymbols || tc.enums != enumModeNumber {
		t.Errorf("target defaults = %+v", tc)
	}
	want := symbolConf{name: "MAIN.x", cycleTime: time.Second, maxDelay: 100 * time.Millisecond, transMode: ams.TransModeServerOnChange}
	if tc.symbols[0] != want {
		t.Errorf("symbol = %+v, want %+v", tc.symbols[0], want)
	}
}

// Symbol settings fall back to the target's defaults, field by field.
func TestConfigSymbolOverrides(t *testing.T) {
	in := parseTestInput(t, targetYAML("1.2.3.4.1.1:851", `    defaults:
      cycle_time: 250ms
      max_delay: 0s
      trans_mode: serverCycle
    symbols:
      - name: MAIN.a
      - name: MAIN.b
        cycle_time: 10ms
      - name: MAIN.c
        max_delay: 50ms
        trans_mode: serverOnChange2
`))
	got := in.targets[0].conf.symbols
	want := []symbolConf{
		{"MAIN.a", 250 * time.Millisecond, 0, ams.TransModeServerCycle},
		{"MAIN.b", 10 * time.Millisecond, 0, ams.TransModeServerCycle},
		{"MAIN.c", 250 * time.Millisecond, 50 * time.Millisecond, ams.TransModeServerOnChange2},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("symbol %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestConfigTransModes(t *testing.T) {
	for name, want := range map[string]ams.TransMode{
		"serverOnChange":  ams.TransModeServerOnChange,
		"serverCycle":     ams.TransModeServerCycle,
		"serverOnChange2": ams.TransModeServerOnChange2,
		"serverCycle2":    ams.TransModeServerCycle2,
	} {
		in := parseTestInput(t, targetYAML("1.2.3.4.1.1:851", "    defaults: { trans_mode: "+name+" }\n"+oneSymbol))
		if got := in.targets[0].conf.symbols[0].transMode; got != want {
			t.Errorf("trans_mode %q = %v, want %v", name, got, want)
		}
	}
}

// log_level defaults to warn (not disabled) so go-ads errors reach Bento's
// logger by default.
func TestConfigDefaults_LogLevel(t *testing.T) {
	in := parseTestInput(t, minimalConfig)
	if !in.adsLog.Enabled(context.Background(), slog.LevelWarn) {
		t.Error("default log_level does not enable warn records")
	}
	if in.adsLog.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("default log_level enables info records, want warn and above only")
	}
}

func TestConfigLogLevel_Disabled(t *testing.T) {
	in := parseTestInput(t, minimalConfig+"log_level: disabled\n")
	if in.adsLog.Enabled(context.Background(), slog.LevelError) {
		t.Error("log_level: disabled still enables error records")
	}
}

func TestConfigMultipleTargets(t *testing.T) {
	in := parseTestInput(t, `
targets:
  - address: 10.10.107.78.1.1:851
    symbols: [ { name: MAIN.a } ]
  - address: 199.4.42.250.1.1:852
    mode: interval
    interval: 250ms
    symbols: [ { name: MAIN.b }, { name: MAIN.c } ]
`)
	if len(in.targets) != 2 {
		t.Fatalf("%d targets, want 2", len(in.targets))
	}
	if in.targets[0].label != "10.10.107.78.1.1:851" || in.targets[1].label != "199.4.42.250.1.1:852" {
		t.Errorf("labels = %q, %q", in.targets[0].label, in.targets[1].label)
	}
	if c := in.targets[1].conf; c.mode != "interval" || c.interval != 250*time.Millisecond || len(c.symbols) != 2 {
		t.Errorf("second target = %+v", c)
	}
}

func TestConfigValidation(t *testing.T) {
	addr := "1.2.3.4.1.1:851"
	for name, yaml := range map[string]string{
		"no targets":            "targets: []",
		"bad address":           targetYAML("1.2.3.4.1:851", oneSymbol),
		"address without port":  targetYAML("1.2.3.4.1.1", oneSymbol),
		"port 0":                targetYAML("1.2.3.4.1.1:0", oneSymbol),
		"duplicate target":      targetYAML(addr, oneSymbol) + "  - address: " + addr + "\n" + oneSymbol,
		"no symbols":            targetYAML(addr, "    symbols: []\n"),
		"duplicate symbol":      targetYAML(addr, "    symbols: [ { name: a }, { name: a } ]\n"),
		"empty symbol name":     targetYAML(addr, "    symbols: [ { name: \"\" } ]\n"),
		"bad trans_mode":        targetYAML(addr, "    defaults: { trans_mode: onChange }\n"+oneSymbol),
		"bad symbol trans_mode": targetYAML(addr, "    symbols: [ { name: a, trans_mode: x } ]\n"),
		"zero interval":         targetYAML(addr, "    mode: interval\n    interval: 0s\n"+oneSymbol),
		"remote router url":     "router: ams://10.10.107.78\n" + targetYAML(addr, oneSymbol),
		"unknown resource":      "router: plant\n" + targetYAML(addr, oneSymbol),
		"other device":          "router: ams+device:Other\n" + targetYAML(addr, oneSymbol),
		"reserved scheme":       "router: ams+tls://1.2.3.4\n" + targetYAML(addr, oneSymbol),
	} {
		t.Run(name, func(t *testing.T) {
			conf, err := adsConf.ParseYAML(yaml, nil)
			if err != nil {
				return // refused by the spec itself
			}
			if in, err := adsInputFromConfig(conf, testResources()); err == nil {
				_ = in.Close(context.Background())
				t.Error("expected an error, got nil")
			}
		})
	}
}

// The router field picks the Connection: a URL for a router on this machine.
func TestLocalRouterConnector(t *testing.T) {
	for router, want := range map[string]adsclient.Transport{
		"":                             adsclient.TransportTCP,
		"ams://":                       adsclient.TransportTCP,
		"ams://localhost":              adsclient.TransportTCP,
		"ams+unix:///var/run/ams.sock": adsclient.TransportUnix,
		"ams+device:TcRouter":          adsclient.TransportDevice,
	} {
		t.Run(router, func(t *testing.T) {
			c, err := localRouterConnector(router)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := c()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if got := conn.Router().Transport; got != want {
				t.Errorf("transport = %v, want %v", got, want)
			}
		})
	}
}

// A loopback router URL with a port dials that port.
func TestLocalRouterConnector_LoopbackPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan struct{})
	go func() {
		if c, err := ln.Accept(); err == nil {
			close(accepted)
			_ = c.Close()
		}
	}()
	for _, router := range []string{"ams://127.0.0.1:%d", "ams://:%d"} {
		router = fmt.Sprintf(router, ln.Addr().(*net.TCPAddr).Port)
		c, err := localRouterConnector(router)
		if err != nil {
			t.Fatalf("%s: %v", router, err)
		}
		conn, err := c(adsclient.WithRequestTimeout(time.Second))
		if err != nil {
			t.Fatalf("%s: %v", router, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = conn.Connect(ctx) // the listener speaks no AMS: only the dial matters
		cancel()
		_ = conn.Close()
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: nothing dialled the listener's port", router)
		}
		accepted = make(chan struct{})
		go func() {
			if c, err := ln.Accept(); err == nil {
				close(accepted)
				_ = c.Close()
			}
		}()
	}
}

func TestIsRouterURL(t *testing.T) {
	for s, want := range map[string]bool{
		"ams://": true, "ams+unix:///x": true, "ams+device:TcRouter": true, "AMS+DEVICE:": true,
		"plant": false, "my_router": false,
	} {
		if got := isRouterURL(s); got != want {
			t.Errorf("isRouterURL(%q) = %v, want %v", s, got, want)
		}
	}
}

type notARouter struct{}

func (notARouter) Close(context.Context) error { return nil }

// A target must be served by a peer of the named ads_router.
func TestConfigRouterResource(t *testing.T) {
	r := &adsRouter{peers: []peerConf{{url: "ams://10.10.107.78", netIDs: []ams.NetID{ams.NewNetID(10, 10, 107, 78, 1, 1)}}}}
	res := testResources(service.MockResourcesOptAddResource("plant", r))

	in := parseTestInputWith(t, "router: plant\n"+targetYAML("10.10.107.78.1.1:851", oneSymbol), res)
	if in.router != "plant" {
		t.Errorf("router = %q", in.router)
	}

	conf, err := adsConf.ParseYAML("router: plant\n"+targetYAML("5.6.7.8.1.1:851", oneSymbol), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adsInputFromConfig(conf, res); err == nil || !strings.Contains(err.Error(), "5.6.7.8.1.1") {
		t.Errorf("unserved net ID: err = %v, want one naming 5.6.7.8.1.1", err)
	}

	res = testResources(service.MockResourcesOptAddResource("other", notARouter{}))
	conf, err = adsConf.ParseYAML("router: other\n"+targetYAML("5.6.7.8.1.1:851", oneSymbol), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adsInputFromConfig(conf, res); err == nil {
		t.Error("a resource that is not an ads_router was accepted")
	}
}

// Close must unblock a read that is waiting for data, and every read after it
// must report end of input rather than block.
func TestCloseUnblocksRead(t *testing.T) {
	in := parseTestInput(t, minimalConfig)

	errc := make(chan error, 1)
	go func() {
		_, _, err := in.ReadBatch(context.Background())
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := in.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, service.ErrEndOfInput) {
			t.Errorf("ReadBatch after Close = %v, want ErrEndOfInput", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ReadBatch did not return within 1s of Close")
	}
	if _, _, err := in.ReadBatch(context.Background()); !errors.Is(err, service.ErrEndOfInput) {
		t.Errorf("second ReadBatch after Close = %v, want ErrEndOfInput", err)
	}
}

func TestConnectAfterClose(t *testing.T) {
	in := parseTestInput(t, minimalConfig)
	_ = in.Close(context.Background())
	if err := in.Connect(context.Background()); !errors.Is(err, service.ErrEndOfInput) {
		t.Errorf("Connect after Close = %v, want ErrEndOfInput", err)
	}
}

// A target whose router refuses keeps retrying in the background; Close stops
// it promptly. The router here is a loopback port with nothing listening.
func TestTargetRetriesUntilClose(t *testing.T) {
	defer func(i, m time.Duration) { targetRetryInitial, targetRetryMax = i, m }(targetRetryInitial, targetRetryMax)
	targetRetryInitial, targetRetryMax = 10*time.Millisecond, 20*time.Millisecond

	in := parseTestInput(t, "router: ams://127.0.0.1:1\n"+minimalConfig)
	if err := in.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := in.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// Concurrent Close calls must not panic on a double channel close. Run with
// -race to also check the shared state.
func TestConcurrentClose(t *testing.T) {
	in := parseTestInput(t, minimalConfig)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = in.Close(context.Background())
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, _, _ = in.ReadBatch(ctx)
		}()
	}
	wg.Wait()
}

// ReadBatch merges everything the targets have queued into one batch.
func TestReadBatchMergesQueuedBatches(t *testing.T) {
	in := parseTestInput(t, minimalConfig)
	for i := range 3 {
		in.msgs <- service.MessageBatch{service.NewMessage([]byte(fmt.Sprint(i)))}
	}
	batch, _, err := in.ReadBatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 3 {
		t.Errorf("batch of %d, want 3", len(batch))
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestSymbolMetaFrom_Range(t *testing.T) {
	t.Run("with range", func(t *testing.T) {
		m := symbolMetaFrom(plc.SymbolView{DataType: "INT", Length: 2, RangeMin: ptrTo(int64(-10)), RangeMax: ptrTo(int64(10))})
		if m.rangeMin == nil || m.rangeMax == nil || *m.rangeMin != -10 || *m.rangeMax != 10 {
			t.Errorf("rangeMin/rangeMax = %v/%v, want -10/10", m.rangeMin, m.rangeMax)
		}
	})
	t.Run("without range", func(t *testing.T) {
		m := symbolMetaFrom(plc.SymbolView{DataType: "INT", Length: 2})
		if m.rangeMin != nil || m.rangeMax != nil {
			t.Errorf("rangeMin/rangeMax = %v/%v, want nil/nil", m.rangeMin, m.rangeMax)
		}
	})
}

// makeMessage carries the target and symbol, and the sample time as an RFC 3339
// "timestamp" metadata key, so the body stays unchanged.
func TestMakeMessage_Metadata(t *testing.T) {
	tg := parseTestInput(t, minimalConfig).targets[0]
	sampled := time.Date(2026, 10, 5, 12, 0, 0, 123456789, time.UTC)

	msg := tg.makeMessage("MAIN.x", int16(5), sampled)
	if v, _ := msg.MetaGet("ads_target"); v != "127.0.0.1.1.1:851" {
		t.Errorf("ads_target = %q", v)
	}
	if v, _ := msg.MetaGet("symbol_name"); v != "MAIN_x" {
		t.Errorf("symbol_name = %q", v)
	}
	v, ok := msg.MetaGet("timestamp")
	if !ok {
		t.Fatal("timestamp metadata absent")
	}
	got, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		t.Fatalf("timestamp %q is not RFC 3339: %v", v, err)
	}
	if !got.Equal(sampled) {
		t.Errorf("timestamp = %v, want %v", got, sampled)
	}
}

func TestMakeMessage_RangeMetadataOnlyWhenPresent(t *testing.T) {
	tg := parseTestInput(t, minimalConfig).targets[0]

	t.Run("with range", func(t *testing.T) {
		tg.meta = map[string]symbolMeta{"MAIN.x": {dataType: "INT", size: 2, rangeMin: ptrTo(int64(-10)), rangeMax: ptrTo(int64(10))}}
		msg := tg.makeMessage("MAIN.x", int16(5), time.Time{})
		if v, ok := msg.MetaGet("range_min"); !ok || v != "-10" {
			t.Errorf("range_min = %q, %v, want \"-10\", true", v, ok)
		}
		if v, ok := msg.MetaGet("range_max"); !ok || v != "10" {
			t.Errorf("range_max = %q, %v, want \"10\", true", v, ok)
		}
	})
	t.Run("without range", func(t *testing.T) {
		tg.meta = map[string]symbolMeta{"MAIN.x": {dataType: "INT", size: 2}}
		msg := tg.makeMessage("MAIN.x", int16(5), time.Time{})
		if _, ok := msg.MetaGet("range_min"); ok {
			t.Error("range_min present, want absent for a symbol with no declared subrange")
		}
		if _, ok := msg.MetaGet("range_max"); ok {
			t.Error("range_max present, want absent for a symbol with no declared subrange")
		}
	})
}
