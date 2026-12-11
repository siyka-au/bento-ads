package bentoads

// Integration tests against the AdsClient_DeterministicTester PLC project,
// part of the AdsClient_Tester TwinCAT solution
// (https://github.com/siyka-au/ads-client-tester). Every output of Main.fbTypeTest is a
// deterministic function of nSeed, so each test writes a seed and checks the
// messages the ads input emits: their structured content against the Go value
// the PLC holds, converted as toBento converts it, and their metadata.
//
// Skipped unless ADS_TARGET_NET_ID is set, in the environment or in a .env
// file at the repo root (see .env.example):
//
//	go test -run Integration -v .

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	"github.com/nepionic/go-ads/v3/adsclient"
	"github.com/nepionic/go-ads/v3/ams"
	"github.com/nepionic/go-ads/v3/amsrouter"
	"github.com/nepionic/go-ads/v3/plc"

	"github.com/warpstreamlabs/bento/public/service"
)

const fb = "Main.fbTypeTest."

// ctl is where the tester project keeps its seed controls: Main.nSeed (ULINT),
// which every test FB derives its outputs from, and Main.bAutoMode, which makes
// the PLC increment nSeed by itself.
const ctl = "Main."

// plcEnv is where the tests find the PLC.
type plcEnv struct {
	target ams.Address
	// router is the input's router field: a local router URL, or "" for the
	// router on this machine. Unused when peer is set.
	router string
	// peer, when set, makes the tests reach the PLC through an ads_router with
	// this remote AMS router as its peer, and routerNetID is that router's Net
	// ID (empty is auto).
	peer, routerNetID string
}

// loadDotEnv sets KEY=VALUE pairs from path that are not already in the
// environment. A missing file is not an error.
func loadDotEnv(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			t.Setenv(k, v)
		}
	}
}

func integrationEnv(t *testing.T) plcEnv {
	t.Helper()
	loadDotEnv(t, ".env")
	netID := os.Getenv("ADS_TARGET_NET_ID")
	if netID == "" {
		t.Skip("ADS_TARGET_NET_ID not set (environment or .env)")
	}
	port := "851"
	if v := os.Getenv("ADS_TARGET_PORT"); v != "" {
		port = v
	}
	var e plcEnv
	var err error
	if e.target, err = ams.ParseAddress(netID + ":" + port); err != nil {
		t.Fatalf("ADS_TARGET_NET_ID/ADS_TARGET_PORT: %v", err)
	}
	e.router = os.Getenv("ADS_ROUTER")
	e.peer = os.Getenv("ADS_PEER")
	e.routerNetID = os.Getenv("ADS_ROUTER_NET_ID")
	return e
}

// testRouterLabel is the label of the ads_router the peer-mode tests use.
const testRouterLabel = "plc_router"

// integrationResources are the resources the input under test and the control
// session share: in peer mode, one ads_router to the PLC (a second router to
// the same PLC would take over the first one's link).
func integrationResources(t *testing.T, e plcEnv) (*service.Resources, *adsRouter) {
	t.Helper()
	if e.peer == "" {
		return testResources(), nil
	}
	yaml := fmt.Sprintf("peers:\n  - url: %s\n    net_ids: [ %s ]\n", e.peer, e.target.NetID)
	if e.routerNetID != "" {
		yaml += "net_id: " + e.routerNetID + "\n"
	}
	rc, err := parseRouterYAML(t, yaml)
	if err != nil {
		t.Fatalf("ads_router config: %v", err)
	}
	r, err := startADSRouter(rc, testResources().Logger(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("ads_router: %v", err)
	}
	t.Cleanup(func() { _ = r.Close(context.Background()) })
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := r.peerStatus(e.peer)
		if err == nil {
			break
		}
		if errors.Is(err, amsrouter.ErrTakeover) {
			t.Skipf("peer mode needs a host without a TwinCAT router: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("peer %s not added: %v", e.peer, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return testResources(service.MockResourcesOptAddResource(testRouterLabel, r)), r
}

// controlSession opens a plain go-ads Runtime used to drive the PLC, and
// restores nSeed and bAutoMode when the test ends.
func controlSession(t *testing.T, e plcEnv, r *adsRouter) *plc.RuntimeService {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var conn *adsclient.Connection
	var err error
	if r != nil {
		conn, err = r.newConnection()
	} else {
		var c connector
		if c, err = localRouterConnector(e.router); err == nil {
			conn, err = c()
		}
	}
	if err != nil {
		t.Fatalf("control connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() }) // after the Runtime's Close: the test owns conn
	if err := conn.Connect(ctx); err != nil {
		t.Fatalf("control dial: %v", err)
	}
	sess, err := plc.NewRuntimeService(ctx, conn.System(e.target.NetID).Port(e.target.Port))
	if err != nil {
		t.Fatalf("control connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	saved, err := sess.ReadValues(ctx, []string{ctl + "nSeed", ctl + "bAutoMode"})
	if err != nil {
		t.Fatalf("read seed state: %v", err)
	}
	t.Cleanup(func() {
		if _, err := sess.WriteValues(context.Background(), saved); err != nil {
			t.Errorf("restore nSeed/bAutoMode: %v", err)
		}
	})
	return sess
}

// setup is the PLC environment, the shared resources and a control session.
func setup(t *testing.T) (plcEnv, *service.Resources, *plc.RuntimeService) {
	t.Helper()
	e := integrationEnv(t)
	res, r := integrationResources(t, e)
	return e, res, controlSession(t, e, r)
}

// setSeed stops auto-increment, writes nSeed, and waits until both the write
// (nSeed reads back) and a PLC cycle with it (nUdintVar, derived from nSeed)
// are visible.
func setSeed(t *testing.T, sess *plc.RuntimeService, seed uint32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sess.WriteValue(ctx, ctl+"bAutoMode", false); err != nil {
		t.Fatalf("write bAutoMode: %v", err)
	}
	if err := sess.WriteValue(ctx, ctl+"nSeed", uint64(seed)); err != nil {
		t.Fatalf("write nSeed: %v", err)
	}
	for ctx.Err() == nil {
		v, err := sess.ReadValues(ctx, []string{ctl + "nSeed", fb + "nUdintVar"})
		if err == nil && v[ctl+"nSeed"] == uint64(seed) && v[fb+"nUdintVar"] == seed {
			if os.Getenv("ADS_TEST_TRACE") != "" {
				t.Logf("%s seed %d applied", time.Now().Format("05.000"), seed)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("PLC did not apply seed %d", seed)
}

// newIntegrationInput starts an ads input reading symbols from the test PLC in
// mode, with extra target fields.
func newIntegrationInput(t *testing.T, e plcEnv, res *service.Resources, mode string, extra string, symbols []string) *adsInput {
	t.Helper()
	var b strings.Builder
	router := e.router
	if e.peer != "" {
		router = testRouterLabel
	}
	fmt.Fprintf(&b, "router: %q\n", router)
	if os.Getenv("ADS_TEST_TRACE") != "" {
		b.WriteString("log_level: debug\n")
	}
	fmt.Fprintf(&b, "targets:\n  - address: %s\n    mode: %s\n    interval: 100ms\n", e.target, mode)
	b.WriteString("    defaults: { cycle_time: 10ms, max_delay: 0s }\n")
	if extra != "" {
		fmt.Fprintf(&b, "    %s\n", extra)
	}
	b.WriteString("    symbols:\n")
	for _, s := range symbols {
		fmt.Fprintf(&b, "      - name: %q\n", s)
	}
	in := parseTestInputWith(t, b.String(), res)
	if err := in.Connect(context.Background()); err != nil {
		t.Fatalf("input Connect: %v", err)
	}
	return in
}

type sample struct {
	value                        any
	timestamp                    time.Time
	dataType, baseType, dataSize string
	rangeMin, rangeMax           string
}

// collect reads batches until every symbol has been seen with accept()
// returning true, or the timeout passes. Keyed by symbol_name metadata.
func collect(t *testing.T, in *adsInput, symbols []string, accept func(name string, value any) bool) map[string]sample {
	t.Helper()
	got := map[string]sample{}
	deadline := time.Now().Add(20 * time.Second) // includes the first connect
	for time.Now().Before(deadline) && len(got) < len(symbols) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		batch, ack, err := in.ReadBatch(ctx)
		cancel()
		if err != nil {
			t.Fatalf("ReadBatch: %v", err)
		}
		for _, msg := range batch {
			v, err := msg.AsStructured()
			if err != nil {
				t.Fatalf("message content is not structured: %v", err)
			}
			name, _ := msg.MetaGet("symbol_name")
			if os.Getenv("ADS_TEST_TRACE") != "" {
				t.Logf("%s recv %s = %#v", time.Now().Format("05.000"), name, v)
			}
			if accept != nil && !accept(name, v) {
				continue
			}
			s := sample{value: v}
			ts, ok := msg.MetaGet("timestamp")
			if !ok {
				t.Fatalf("%s: timestamp metadata absent", name)
			}
			if s.timestamp, err = time.Parse(time.RFC3339Nano, ts); err != nil {
				t.Fatalf("%s: timestamp %q is not RFC 3339: %v", name, ts, err)
			}
			s.dataType, _ = msg.MetaGet("data_type")
			s.baseType, _ = msg.MetaGet("base_type")
			s.dataSize, _ = msg.MetaGet("data_size")
			s.rangeMin, _ = msg.MetaGet("range_min")
			s.rangeMax, _ = msg.MetaGet("range_max")
			got[name] = s
		}
		if ack != nil {
			_ = ack(context.Background(), nil)
		}
	}
	return got
}

type scalarCase struct {
	field, dataType string
	size            int
	// value is the Go value the PLC holds for seed s, as go-ads returns it.
	value func(s uint32) any
}

func unixDateTime(sec int64) civil.DateTime { return civil.DateTimeOf(time.Unix(sec, 0).UTC()) }

func timeOfDay(d time.Duration) civil.Time {
	return civil.Time{Hour: int(d / time.Hour), Minute: int(d % time.Hour / time.Minute),
		Second: int(d % time.Minute / time.Second), Nanosecond: int(d % time.Second)}
}

// data_type is what TwinCAT reports: the long names for TOD and DT, and STRING
// without its length (go-ads normalises STRING(n)).
var scalarCases = []scalarCase{
	{"bBoolVar", "BOOL", 1, func(s uint32) any { return s%2 == 0 }},
	{"nSintVar", "SINT", 1, func(s uint32) any { return int8(s) }},
	{"nUsintVar", "USINT", 1, func(s uint32) any { return uint8(s) }},
	{"nByteVar", "BYTE", 1, func(s uint32) any { return uint8(s) }},
	{"nIntVar", "INT", 2, func(s uint32) any { return int16(s) }},
	{"nUintVar", "UINT", 2, func(s uint32) any { return uint16(s) }},
	{"nWordVar", "WORD", 2, func(s uint32) any { return uint16(s) }},
	{"nDintVar", "DINT", 4, func(s uint32) any { return int32(s) }},
	{"nUdintVar", "UDINT", 4, func(s uint32) any { return s }},
	{"nDwordVar", "DWORD", 4, func(s uint32) any { return s }},
	{"nLintVar", "LINT", 8, func(s uint32) any { return int64(s) }},
	{"nUlintVar", "ULINT", 8, func(s uint32) any { return uint64(s) }},
	{"nLwordVar", "LWORD", 8, func(s uint32) any { return uint64(s) }},
	{"fRealVar", "REAL", 4, func(s uint32) any { return float32(s) }},
	{"fLrealVar", "LREAL", 8, func(s uint32) any { return float64(s) }},
	{"tTimeVar", "TIME", 4, func(s uint32) any { return time.Duration(s) * time.Millisecond }},
	{"tdTimeOfDayVar", "TIME_OF_DAY", 4, func(s uint32) any { return timeOfDay(time.Duration(s%86_400_000) * time.Millisecond) }},
	{"dDateVar", "DATE", 4, func(s uint32) any { return unixDateTime(int64(s)).Date }}, // UDINT_TO_DATE keeps the day
	{"dtDateTimeVar", "DATE_AND_TIME", 4, func(s uint32) any { return unixDateTime(int64(s)) }},
	{"tLtimeVar", "LTIME", 8, func(s uint32) any { return time.Duration(s) }},
	{"tdLTimeOfDayVar", "LTIME_OF_DAY", 8, func(s uint32) any { return timeOfDay(time.Duration(s)) }},
	{"dLDateVar", "LDATE", 8, func(s uint32) any { return civil.DateOf(time.Unix(0, int64(s)).UTC()) }},
	{"dtLDateTimeVar", "LDATE_AND_TIME", 8, func(s uint32) any { return civil.DateTimeOf(time.Unix(0, int64(s)).UTC()) }},
	{"sStringVar", "STRING", 256, func(s uint32) any { return "S=" + strconv.FormatUint(uint64(s), 10) }},
}

// nSubRangeCase covers Main.fbTypeTest.nSubRange, an INT(-10..10) subrange.
// It is top-level-only -- unlike every scalarCases entry, it is not a member
// of ST_TypeTestStruct -- so it is tracked separately rather than folded into
// scalarCases, which would break TestIntegrationStruct's per-field struct
// check.
var nSubRangeCase = scalarCase{"nSubRange", "INT", 2, func(s uint32) any { return int16(int32(s%21) - 10) }}

// nSubRangeMin/nSubRangeMax are nSubRange's declared bounds, expected as
// go-ads's recovered range_min/range_max metadata.
var nSubRangeMin, nSubRangeMax = ptrTo(int64(-10)), ptrTo(int64(10))

// topLevelCases is every top-level scalar under fbTypeTest: scalarCases (also
// shared with the struct-field check) plus nSubRangeCase.
var topLevelCases = append(append([]scalarCase{}, scalarCases...), nSubRangeCase)

func scalarSymbols() []string {
	out := make([]string, len(topLevelCases))
	for k, c := range topLevelCases {
		out[k] = fb + c.field
	}
	return out
}

// Seeds cover the sign wrap of each narrow type, a TIME over 24 h, a TOD with
// seconds and milliseconds, and the top of UDINT.
var seeds = []uint32{0, 1, 200, 40000, 100_001, 90_061_001, 4_000_000_000}

// wantRangeMeta gives the expected range_min/range_max metadata strings for
// field, or "" for a field with no declared subrange (every field except
// nSubRange).
func wantRangeMeta(field string) (min, max string) {
	if field != "nSubRange" {
		return "", ""
	}
	return strconv.FormatInt(*nSubRangeMin, 10), strconv.FormatInt(*nSubRangeMax, 10)
}

func checkScalars(t *testing.T, seed uint32, got map[string]sample) {
	t.Helper()
	for _, c := range topLevelCases {
		s, ok := got[fb+c.field]
		if !ok {
			t.Errorf("%s: no message", c.field)
			continue
		}
		if want := toBento(c.value(seed), enumModeNumber); !reflect.DeepEqual(s.value, want) {
			t.Errorf("%s (%s): %#v (%T), want %#v (%T)", c.field, c.dataType, s.value, s.value, want, want)
		}
		if s.dataType != c.dataType {
			t.Errorf("%s: data_type %q, want %q", c.field, s.dataType, c.dataType)
		}
		if s.dataSize != strconv.Itoa(c.size) {
			t.Errorf("%s: data_size %q, want %d", c.field, s.dataSize, c.size)
		}
		if s.baseType == "" {
			t.Errorf("%s: base_type missing", c.field)
		}
		wantMin, wantMax := wantRangeMeta(c.field)
		if s.rangeMin != wantMin || s.rangeMax != wantMax {
			t.Errorf("%s: range_min/range_max = %q/%q, want %q/%q", c.field, s.rangeMin, s.rangeMax, wantMin, wantMax)
		}
	}
}

func TestIntegrationScalarsInterval(t *testing.T) {
	e, res, ctl := setup(t)
	symbols := scalarSymbols()
	in := newIntegrationInput(t, e, res, "interval", "", symbols)

	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			setSeed(t, ctl, seed)
			// Only a batch read after the seed landed counts.
			got := collect(t, in, symbols, func(name string, v any) bool {
				return name != fb+"nUdintVar" || v == seed
			})
			checkScalars(t, seed, got)
		})
	}
}

func TestIntegrationScalarsNotification(t *testing.T) {
	e, res, ctl := setup(t)
	setSeed(t, ctl, 1)
	symbols := scalarSymbols()
	in := newIntegrationInput(t, e, res, "notification", "", symbols)

	// Every symbol changes between these two seeds, so on-change notifications
	// must deliver all of them; accept only the new values.
	const seed = 100_002
	setSeed(t, ctl, seed)
	got := collect(t, in, symbols, func(name string, v any) bool {
		for _, c := range topLevelCases {
			if fb+c.field == name {
				return reflect.DeepEqual(v, toBento(c.value(seed), enumModeNumber))
			}
		}
		return false
	})
	checkScalars(t, seed, got)
}

// The first value of each symbol is the PLC's sample on subscribe. It must
// reach the pipeline even if nothing changes afterwards.
func TestIntegrationNotificationInitialSample(t *testing.T) {
	e, res, ctl := setup(t)
	setSeed(t, ctl, 7)

	symbols := []string{fb + "nUdintVar", fb + "tTimeVar"}
	in := newIntegrationInput(t, e, res, "notification", "", symbols)
	got := collect(t, in, symbols, nil)
	want := map[string]any{
		fb + "nUdintVar": uint32(7),
		fb + "tTimeVar":  int64(7 * time.Millisecond),
	}
	for name, w := range want {
		if s, ok := got[name]; !ok {
			t.Errorf("%s: initial value never reached ReadBatch", name)
		} else if s.value != w {
			t.Errorf("%s = %#v, want %#v", name, s.value, w)
		}
	}
}

// One misspelt symbol must not cost the whole poll.
func TestIntegrationIntervalPartialFailure(t *testing.T) {
	e, res, ctl := setup(t)
	setSeed(t, ctl, 5)

	good := fb + "nUdintVar"
	in := newIntegrationInput(t, e, res, "interval", "", []string{good, fb + "doesNotExist"})
	got := collect(t, in, []string{good}, nil)
	if v := got[good].value; v != uint32(5) {
		t.Errorf("%s = %#v alongside a bad symbol, want uint32(5)", good, v)
	}
}

func TestIntegrationStruct(t *testing.T) {
	e, res, ctl := setup(t)
	const seed = 100_001
	setSeed(t, ctl, seed)

	sym := fb + "stStructVar"
	in := newIntegrationInput(t, e, res, "interval", "load_symbols: true", []string{sym})
	got := collect(t, in, []string{sym}, nil)
	s, ok := got[sym]
	if !ok {
		t.Fatal("no message for struct")
	}
	if s.dataType != "ST_TypeTestStruct" {
		t.Errorf("data_type %q, want ST_TypeTestStruct", s.dataType)
	}
	fields, ok := s.value.(map[string]any)
	if !ok {
		t.Fatalf("struct content is %T, want map[string]any", s.value)
	}
	if fields["nSeed"] != uint32(seed) {
		t.Errorf("nSeed = %#v, want uint32(%d)", fields["nSeed"], seed)
	}
	for _, c := range scalarCases {
		if want := toBento(c.value(seed), enumModeNumber); !reflect.DeepEqual(fields[c.field], want) {
			t.Errorf("stStructVar.%s = %#v (%T), want %#v (%T)", c.field, fields[c.field], fields[c.field], want, want)
		}
	}
}

func TestIntegrationArrays(t *testing.T) {
	e, res, ctl := setup(t)
	const seed = 32_760 // INT elements cross 32767 → -32768
	setSeed(t, ctl, seed)

	arr1, arr2d := fb+"aIntArray", fb+"aIntArray2d"
	in := newIntegrationInput(t, e, res, "interval", "load_symbols: true", []string{arr1, arr2d})
	got := collect(t, in, []string{arr1, arr2d}, nil)

	want1 := make([]any, 10)
	for k := range uint32(10) {
		want1[k] = int16(seed + k)
	}
	want2 := make([]any, 3)
	for a := range uint32(3) {
		row := make([]any, 3)
		for b := range uint32(3) {
			row[b] = int16(seed + a*3 + b)
		}
		want2[a] = row
	}
	for sym, want := range map[string][]any{arr1: want1, arr2d: want2} {
		if v := got[sym].value; !reflect.DeepEqual(v, want) {
			t.Errorf("%s = %#v, want %#v", sym, v, want)
		}
	}
}
