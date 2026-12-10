# bento-ads

A [Bento](https://github.com/warpstreamlabs/bento) input plugin that reads data from
Beckhoff PLCs over ADS, built on [go-ads](https://github.com/nepionic/go-ads)
(`github.com/nepionic/go-ads/v3`).

Started as a port of [benthosADS](https://github.com/RuneRoven/benthosADS) by
Daniel Helmersson (MIT), moved from the Benthos/Redpanda plugin API to Bento's
`github.com/warpstreamlabs/bento/public/service`.

## Build

```sh
go build -o bento-ads ./cmd/bento-ads
cp .env.example .env   # then set your PLC's IP, NetID and port
./bento-ads -e .env -c example/config.yaml
```

The example configs read the connection from `ADS_TARGET_NET_ID`, `ADS_TARGET_PORT`
and `ADS_ROUTER`. `.env` is gitignored, so machine-specific
values stay out of the repo.

## Running as a service

`bento-ads` can install and manage itself as an OS service, via
[kardianos/service](https://github.com/kardianos/service): a real Windows
service, a systemd/Upstart/SysV/OpenRC service on Linux, or a FreeBSD rc.d
service -- not a third-party wrapper, so stopping it runs Bento's own
graceful shutdown rather than a hard kill. OpenBSD and NetBSD aren't
supported by the underlying library.

```sh
bento-ads service install -c C:\path\to\config.yaml -e C:\path\to\.env
bento-ads service start
bento-ads service stop
bento-ads service restart
bento-ads service uninstall
```

`-c`/`-e` are only needed (and only read) at `install` time -- they're
resolved to absolute paths and baked into the service definition, since the
OS starts the service from a working directory you don't control. The other
actions just operate on the already-installed service.

Installing a service generally needs elevated privileges (an Administrator
shell on Windows, `sudo` on Linux/FreeBSD).

Running `bento-ads` directly -- interactively, or as the entrypoint of a
container -- is unaffected and behaves exactly as in [Build](#build) above;
the service machinery only activates for the `service` subcommand and when
actually launched by the OS service manager.

When launched by the OS service manager, service mode now runs through
exactly the same startup path as an interactive run -- Bento's own CLI,
given the same `-c`/`-e` flags baked in at install time -- rather than a
separate, narrower code path, so a config that relies on CLI-only sections
(`telemetry_resources`, `error_handling`, `logger.file`, metrics/tracer
resources, etc.) works identically whichever way `bento-ads` was started.

Service mode writes to the OS's system log -- the Windows Event Log
(Application log, source `bento-ads`) on Windows, syslog/journald on Linux --
but only what would otherwise be lost, since that log is shared with every
other program on the machine and capped at a fixed size (20 MB by default on
Windows); a chatty `DEBUG` config can fill that in well under an hour and
evict everyone else's events with it. Specifically:

* Anything that fails before Bento's own logger exists (a bad `-c`/`-e`
  path, a config that fails to parse or lint, ...) always goes to the
  system log, at `ERROR` -- a service manager discards stdout/stderr, so
  without this a broken install would have nowhere to report to at all.
* `bento-ads` itself logs its own service lifecycle directly to the system
  log, a handful of lines per start/stop: starting (with the `-c`/`-e`
  paths and build version), stopping, stopped, and a graceful-shutdown
  timeout or an unrequested exit, both at `ERROR`.
* Everything Bento's own configured `logger` emits is sent to the system
  log too, filtered by `logger.level` as usual, but **only when the config
  has no `logger.file` path set**. With `logger.file` configured, every one
  of those records is already being kept on disk (and, in most setups,
  shipped on to Grafana/Loki from there), so the system log doesn't need a
  second copy -- it would only drown out everyone else's events. Without
  `logger.file`, a service's stdout is discarded and nothing else keeps
  those records, so they go to the system log instead. A `DEBUG`-level line
  only reaches the system log once `logger.level` is `DEBUG` (or `TRACE`,
  which the system log can't distinguish from `DEBUG`), same as always.

Known gap: if `logger.file` is configured but fails at runtime (e.g. the
disk fills up), that failure isn't detected or mirrored to the system log --
the log file is assumed to work once it's configured.

## Tests

```sh
go test .                          # unit tests, no PLC needed
go test -run Integration -v .      # against a PLC, using .env
```

The integration tests expect the `AdsClient_DeterministicTester` PLC project,
part of the [ads-client-tester](https://github.com/siyka-au/ads-client-tester)
TwinCAT solution, and are skipped when `ADS_TARGET_NET_ID` is unset. They reach it
through the router `ADS_ROUTER` names (empty is the router on this machine), or,
with `ADS_PEER` set (e.g. `ams://10.10.107.78`), through an `ads_router` with that
peer and the Net ID `ADS_ROUTER_NET_ID` (empty is auto). See `.env.example`.

`cmd/bento-ads` bundles every standard Bento component plus the `ads` input and the
`ads_router` resource. To add
the input to your own Bento build, blank-import the package:

```go
import _ "github.com/siyka-au/bento-ads"
```

go-ads is taken from the local fork at `../../nepionic/go-ads` through a `replace` directive in
`go.mod`. Change or drop that line to use a published version.

## Configuration

See `example/config.yaml`.

The `ads` input connects to a **local AMS router** and reads each target through
it. The router is chosen by `router`:

| `router` | The router |
|---|---|
| empty (default), `ams://` | TwinCAT's router on this machine: `127.0.0.1:48898` on Windows, the router's unix socket on Linux and TwinCAT/BSD |
| `ams://127.0.0.1:port` | A router on another loopback port |
| `ams+unix:///path` | A router on a unix socket |
| `ams+device:TcRouter` | TwinCAT's kernel endpoint on Windows, the path Beckhoff's own tools use, with no TCP port |
| a label, e.g. `plant` | An `ads_router` resource (below) |

A remote router is never named here: TwinCAT's router reaches remote systems
through its own routes, and an `ads_router` through its peers.

```yaml
input:
  ads:
    router: ams+device:TcRouter
    targets:
      - address: 10.10.107.78.1.1:851
        load_symbols: true
        enums: name
        defaults: { cycle_time: 100ms, max_delay: 0s, trans_mode: serverOnChange }
        symbols:
          - name: MAIN.a
          - name: MAIN.b
            cycle_time: 10ms
            trans_mode: serverCycle
      - address: 199.4.42.250.1.1:852
        mode: interval
        interval: 1s
        symbols:
          - name: MAIN.c
```

Each target is a PLC runtime, read on its own: it connects, and after a dropped
link, a PLC restart or a program download reconnects, with backoff from 1 s to
30 s, without holding up the other targets.

| Field | Default | Description |
|---|---|---|
| `router` | empty | The local AMS router, as above |
| `targets[].address` | | AMS address of the PLC runtime, Net ID and port (851 = first TwinCAT 3 PLC, 801 = TwinCAT 2) |
| `targets[].mode` | `notification` | `notification` (the PLC sends values) or `interval` (the input polls) |
| `targets[].interval` | `1s` | Time between reads in `interval` mode |
| `targets[].defaults.cycle_time` | `1s` | Notification cycle time for symbols that do not set their own |
| `targets[].defaults.max_delay` | `100ms` | Notification max delay for symbols that do not set their own |
| `targets[].defaults.trans_mode` | `serverOnChange` | `serverOnChange`, `serverCycle`, `serverOnChange2`, `serverCycle2` |
| `targets[].symbols[].name` | | Symbol name, e.g. `MAIN.counter` or `.globalCounter` |
| `targets[].symbols[].cycle_time`, `max_delay`, `trans_mode` | | Override the target's defaults for this symbol (notification mode) |
| `targets[].load_symbols` | `false` | Download the full symbol and datatype table on connect (needed for structs and arrays) |
| `targets[].enums` | `number` | How an enum value renders: `number` (its declared integer value), `name` (its declared constant name, or the number for an undeclared value), or `both` (`{"name": ..., "value": ...}`, `name` omitted when unknown) |
| `request_timeout` | `5s` | Per-request timeout |
| `log_level` | `warn` | go-ads log level: `trace`, `debug`, `info`, `warn`, `error`, `disabled`. `disabled` drops everything, including link loss, the PLC leaving RUN and restart detection; records are also subject to Bento's own `logger.level` |

### The `ads_router` resource

On a host without TwinCAT, an `ads_router` resource is the local router: an AMS
router inside the bento-ads process (go-ads' `amsrouter`) with links, its
**peers**, to remote AMS routers. Every input that names its label shares it.

```yaml
resources:
  - label: plant
    ads_router:
      net_id: auto
      peers:
        - url: ams://10.10.107.78
          net_ids: [ 10.10.107.78.1.1 ]

input:
  ads:
    router: plant
    targets:
      - address: 10.10.107.78.1.1:851
        symbols: [ { name: MAIN.a } ]
```

| Field | Default | Description |
|---|---|---|
| `net_id` | `auto` | The router's AMS Net ID, which the far routers' routes must name. `auto` is the local IPv4 address that reaches the first peer, plus `.1.1` |
| `peers[].url` | | The remote AMS router, `ams://host` or `ams://host:port` (port 48898 by default) |
| `peers[].net_ids` | the peer's IPv4 address plus `.1.1` | The Net IDs behind the peer: requests to them go over its link |
| `log_level` | `warn` | go-ads log level for the router |

- **Routes are not created.** Each far router must already have a route for the
  router's Net ID and this host's IP address. Beckhoff's route registration
  sends credentials in cleartext, so it is left to the far router's own tools.
- A target whose Net ID no peer serves fails the config.
- A peer that cannot be reached at startup does not stop Bento: it is retried in
  the background (1 s to 30 s). A link that drops is redialled by the router.
  Meanwhile requests to its Net IDs fail with 0x7 and the targets reconnect.
- On a host where TwinCAT's router runs, a peer is refused: the far router keeps
  one link per remote IP, so the peer would take over TwinCAT's link. Use
  TwinCAT's router there (`router: ams://` or `ams+device:TcRouter`).
- On a host with TwinCAT installed but stopped, `net_id: auto` usually gives
  TwinCAT's own Net ID (the IP plus `.1.1`). The far router may then hold a route
  for that Net ID that makes it answer on a connection it opens back to this
  host, which nothing accepts, so every request times out. Set `net_id` to a Net
  ID the far router has a plain route for.

## Metrics

Alongside Bento's own component metrics (`input_ads`, `input_latency_ns`, ...),
the `ads` input emits the metrics below. Every one has a `target` label, the
target's AMS address (e.g. `10.10.107.78.1.1:851`), before the labels listed.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `ads_disconnects` | counter | | Incremented each time the connection to the PLC runtime ends: go-ads fails fast, so a dropped link, a PLC restart or a program download ends it, and the target reconnects |
| `ads_reconnects` | counter | | Incremented each time a connect succeeds after such an end |
| `ads_runtime_ends` | counter | `cause` = `disconnected`\|`link_silent`\|`plc_restarted`\|`symbols_changed`\|`no_route`\|`closed`\|`other` | Why each connection counted by `ads_disconnects` ended. `no_route` is the router answering 0x7, e.g. an `ads_router` whose link to the PLC dropped; `link_silent` is a link that stopped answering; `symbols_changed` is a program download |
| `ads_connected` | gauge | | `1` while connected to the PLC runtime (since the last successful connect), `0` after it ended or `Close`. A direct "is it down right now" signal, where the counters above only say how often it has changed |
| `ads_reconnect_failures` | counter | | Incremented for each connect that fails after the connection ended (a failed first connect is not counted). The target retries with backoff from 1 s to 30 s |
| `ads_reads` | counter | `result` = `ok`\|`partial`\|`error` | One increment per interval read (`mode: interval`). `partial` is a `*plc.BatchError` (the PLC answered per-item and at least one item failed); `error` is everything else, including a transport failure such as a router rejection or a timed-out sum read |
| `ads_read_errors` | counter | `reason` = `timeout`\|`router`\|`device`\|`canceled`\|`other` | Only incremented alongside `ads_reads{result="error"}`; classifies *why*. See [Read error classification](#read-error-classification) below |
| `ads_symbols_failed` | counter | | Number of symbols named in a partial batch's failed items (`ads_reads{result="partial"}`) |
| `ads_last_read_success` | gauge | | Unix seconds of the last read (`interval` mode) or drained notification (`notification` mode) that produced at least one value. A staleness alert (see below) is the main reason this exists |
| `ads_read_latency_ns` | timer | | The PLC round trip for one interval read (`mode: interval`), in nanoseconds -- just the read, unlike `input_latency_ns`'s read-to-acknowledge |
| `ads_plc_running` | gauge | | `1` while the PLC runtime is known to be in RUN, `0` otherwise (including "not known yet") |
| `ads_plc_state` | gauge | | The numeric `ams.State` last observed -- see [PLC runtime states](#plc-runtime-states) below for what each value means |
| `ads_symbol_version_changes` | counter | | Incremented each time the connection ends because the PLC program was downloaded and its symbols changed (`ads_runtime_ends{cause="symbols_changed"}`) |
| `ads_notifications_dropped` | counter | | Samples lost before they reached this input: go-ads' per-subscription queue overflowed because the consumer fell behind, or a sample was undecodable (`Update.Dropped`). No per-symbol label: one series per symbol would grow with the symbol list |

go-ads logs the link, runtime-state and detector events itself (subject to
`log_level`); the input logs one warning per connection end, with its cause.

With the fork's OTel metrics exporter, a counter named `ads_foo` above appears
in Prometheus as `ads_foo_total`.

Example alert expressions:

```promql
# No data for about two minutes, in either read mode. Metrics are pushed
# periodically (push_interval, e.g. 60s), so this value lags by up to one
# interval even when reads are healthy: keep the threshold above it.
time() - ads_last_read_success > 120

# A target is down right now.
ads_connected == 0

# Reads are failing at more than 0 per second, broken down by cause.
sum by (reason) (rate(ads_read_errors_total[5m])) > 0

# The PLC itself has left RUN (CONFIG, STOP, a restart, ...).
ads_plc_running == 0
```

### Read error classification

`ads_read_errors`'s `reason` label is deliberately a small, fixed set so the
metric's cardinality never grows and a dashboard built against it never needs
to change. `classifyReadError` (in `ads_metrics.go`) maps the error
an interval read got from `ReadValues` using `errors.Is`/`errors.As` against
go-ads/`ams` error types, never by matching message text:

| `reason` | Matches |
|---|---|
| `timeout` | `context.DeadlineExceeded`, or an ADS-level timeout return code (`ams.ReturnCodeDeviceTimeout`, `ReturnCodeClientSyncTimeout`, `ReturnCodeWsaeTimedOut`) |
| `router` | `ams.RouterError` -- a rejection from the AMS router itself, never a per-item PLC verdict. This is the incident that motivated this metric: `SumRead failed: context deadline exceeded` followed by `AMS router: 0x001A: TCP send error`, with go-ads never declaring a disconnect |
| `device` | Any other `ams.ReturnCode` -- the PLC answered with a per-item ADS error |
| `canceled` | `context.Canceled` (e.g. shutdown) |
| `other` | Everything else, including go-ads's own `ErrDisconnected`/`ErrTransportClosed`/`ErrRuntimeNotRunning` |

`ams.RouterError` is checked before any `ams.ReturnCode` check: go-ads's own
`RouterError.Is` deliberately does not unwrap to `ReturnCode`, precisely so a
router-level rejection is never read as a verdict about the symbols requested
-- a `RouterError` is classified `router` however it is wrapped, regardless of
which code it happens to carry.

### PLC runtime states

`ads_plc_state`'s value is go-ads' `ams.State`, the device's own ADS state
code (from `ams/state.go`):

| Value | State | Value | State |
|---|---|---|---|
| 0 | Invalid (not known yet) | 9 | PowerFailure |
| 1 | Idle | 10 | PowerGood |
| 2 | Reset | 11 | Error |
| 3 | Init | 12 | Shutdown |
| 4 | Start | 13 | Suspend |
| 5 | Run | 14 | Resume |
| 6 | Stop | 15 | Config |
| 7 | SaveCfg | 16 | Reconfig |
| 8 | LoadCfg | 255 | MaxStates |

Only `Run` (5) counts as "running" for `ads_plc_running`. `Config` (15) and
`Reconfig` (16) are the two states go-ads itself treats as provably not
serving a runtime port; everything else (including `Stop`) is permitted
rather than refused, since go-ads has only measured those two in the field --
see go-ads' `runtimeDefinitelyNotServing`.

### Tracing

In `interval` mode, each PLC read gets its own `ads.read` span, started before
the read and ended as soon as it returns -- before Bento's own `input_ads`
span exists, so `input_ads` is created as `ads.read`'s child (one trace per
read: `ads.read` -> `input_ads` -> processors -> output). `notification` mode
has no discrete request to time or trace, so it gets no `ads.read` span.

`ads.read`'s attributes:

| Attribute | Meaning |
|---|---|
| `ads.router` | `router`, or "the local router" when empty |
| `ads.target` | The target's AMS address |
| `ads.symbols.requested` | Number of symbols asked for |
| `ads.symbols.returned` | Number of symbols that came back with a value |
| `ads.symbols.failed` | Only set on a partial batch error: number of symbols that failed |

A partial batch error (some symbols failed, others still returned a value) is
recorded on the span but does not mark it failed -- some data beats none. The
span is only marked failed when the read fails outright, or a batch error
leaves no symbols with a value at all.

## Messages

Each message is one symbol's value as structured content, with metadata
`ads_target` (the target's AMS address), `symbol_name`, `data_type` (as TwinCAT reports it), `base_type`, `data_size` and
`timestamp`. `timestamp` is when the value was sampled, as RFC 3339 with
nanoseconds: the PLC's own time for notifications, and the start of the read for
interval reads. It is metadata, so the body is unchanged. To put it in the
payload, map it in the pipeline, e.g. `root.timestamp = meta("timestamp")`.

`symbol_name` is the symbol's name as declared, dots included
(`Main.mach.heater.status`). Where an output needs other characters, convert it
in the pipeline, e.g. every character outside `[a-zA-Z0-9_-]` to `_`:

```yaml
pipeline:
  processors:
    - mapping: |
        meta symbol_name = meta("symbol_name").re_replace_all("[^a-zA-Z0-9_-]", "_")
```

go-ads returns values as Go types; the input converts them to Bento's own types
and does no further formatting:

| PLC type | Message value |
|---|---|
| `BOOL`, integers, `REAL`/`LREAL`, `STRING`/`WSTRING` | the Go type as is (`bool`, `int16`, `uint32`, `float32`, `string`, ...) |
| `DT`, `LDT` | timestamp (`time.Time`, UTC) |
| `DATE`, `LDATE` | timestamp at midnight UTC |
| `TIME`, `LTIME` | integer nanoseconds, as Bloblang's `parse_duration` gives |
| `TOD`, `LTOD` | integer nanoseconds since midnight |
| struct | object keyed by member name |
| array | array in index order, nested per dimension |

How a value is rendered is left to the pipeline, for example:

```yaml
pipeline:
  processors:
    - mapping: |
        root.value = match {
          meta("data_type") == "DATE_AND_TIME" => this.ts_format("2006-01-02T15:04:05Z07:00"),
          meta("data_type") == "TIME" => this / 1000000,   # milliseconds
          _ => this,
        }
```

Use `match` without an expression, as here: `match meta("data_type") { ... }`
rebinds `this` to the data type string.

A timestamp left as is is written as RFC 3339 when the message is serialised.

## License

MIT. See `LICENSE`.
