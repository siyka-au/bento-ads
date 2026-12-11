# Changelog

Notable changes to bento-ads, grouped by topic.

## One ADS Connection per target, kept across Runtimes

- A target's Runtime that ends (a PLC download, a TwinCAT restart) is
  replaced on the same Connection, which is dialled again only when it went
  down. Before, each new Runtime made a new Connection, and in local mode a
  new AMS port on the router. The Connection closes with the input.
- Built on go-ads D51 (`plc.Connect` removed; `plc.NewRuntimeService` on a
  Service of a Connection the caller owns).

## Soak test

- `soak/run-soak.ps1` runs bento-ads for a set time (24 h by default) with a
  given config and env file. It builds the binary as `deploy.ps1` does, keeps
  the machine awake, and writes the data, the log, a per-minute process
  sample and the run details to a run directory.
- `soak/analyze-soak.ps1` summarises a run directory: gaps per symbol, every
  distinct WARN and ERROR, and the memory, handle and thread trend.

## Deploy script: blocks sent over stdin

- `deploy.ps1` sends each remote step's script over ssh's stdin, not on the
  command line. Windows' sshd cuts a remote command line off at about 8191
  characters, and the Inventory, Apply and Verify steps encode to more, so
  every deploy failed at Inventory with "Missing closing '}'", before changing
  anything.

## Routers, targets and the ads_router resource

The input now connects to a local AMS router and reads any number of PLC
runtimes through it. The in-process router became a resource of its own.
Needs the bento fork's plugin resources (`siyka/plugin-resources`).

### Breaking

- The `ads` config is replaced. `targetIP`, `targetAMS`, `targetPort`,
  `runtimePort`, `hostAMS`, `localMode`, `readType`, `maxDelay`, `cycleTime`,
  `intervalTime`, `transmissionMode`, `loadSymbols` and the `symbols` string list
  are gone. In their place:
  - `router` picks the local router: empty or `ams://` is TwinCAT's router on
    this machine (what `localMode: true` was), `ams+device:TcRouter` its kernel
    endpoint, `ams+unix:///path` a unix socket, and a label an `ads_router`.
  - `targets` lists the PLC runtimes. Each has an `address` (`NetID:port`), a
    `mode` (`notification` or `interval`), an `interval`, notification
    `defaults`, `load_symbols`, `enums`, and `symbols` as objects with a `name`
    and optional `cycle_time`, `max_delay` and `trans_mode`.
  - Fields are snake_case, and times are durations (`100ms`, `1s`), not
    millisecond integers. `logLevel` and `requestTimeout` are `log_level` and
    `request_timeout`.
- Peer mode (`localMode: false`) is now the `ads_router` resource: `net_id`,
  and `peers` with a `url` and the `net_ids` behind it. Several inputs name one
  router by label.
- Route registration is removed (`routeUsername`, `routePassword`,
  `routeHostAddress`). Beckhoff's route registration sends credentials in
  cleartext; make the route with the far router's own tools.
- Every metric has a `target` label, the target's AMS address.
- The `ads.read` span's `ads.target.ams_net_id`, `ads.target.ip` and
  `ads.target.port` attributes are replaced by `ads.router` and `ads.target`.
- Integration tests: `ADS_TARGET_IP`, `ADS_LOCAL_MODE` and `ADS_HOST_AMS` are
  replaced by `ADS_ROUTER`, `ADS_PEER` and `ADS_ROUTER_NET_ID`.
- `symbol_name` metadata is the symbol's name as declared (`MAIN.x`), not
  with every character outside `[a-zA-Z0-9_-]` replaced by `_` (`MAIN_x`). A
  config that needs the old form converts it with a mapping:
  `meta symbol_name = meta("symbol_name").re_replace_all("[^a-zA-Z0-9_-]", "_")`.

### Changed

- Targets connect and reconnect on their own, with backoff from 1 s to 30 s. A
  target that is down, restarting or being downloaded no longer holds up the
  rest; `Connect` returns at once.
- An `ads_router` peer that cannot be reached at startup no longer stops Bento:
  it is retried in the background, and its targets reconnect until it is up.
- A target whose Net ID no peer of its `ads_router` serves fails the config.

### Added

- `ads_target` metadata on every message.
- The router device: `router: ams+device:TcRouter`.

## Port to the go-ads v3 local-only, fail-fast API

### Breaking

- `hostPort` is removed. A config that still sets it fails to lint.
- Peer mode (`localMode: false`) now goes through an AMS router inside the
  bento-ads process. On a host that runs TwinCAT it is refused with an error
  naming `localMode: true`; use local mode there.
- Every peer-mode `ads` input in one process shares that router, so they must all
  use the same `hostAMS` (or `auto`). Two inputs to the same `targetIP` must also
  agree on `targetAMS` and the route settings.
- `ads_heartbeat_silences` is removed: go-ads no longer reports it.

### Changed

- A dropped connection, a PLC restart or a symbol download ends the connection
  to the PLC, and Bento's retry calls `Connect` again. go-ads no longer
  reconnects by itself.
- `ads_disconnects`, `ads_reconnects`, `ads_reconnect_failures`,
  `ads_symbol_version_changes` and `ads_notifications_dropped` keep their names
  and are now worked out from those connection ends and Bento's retries.

### Added

- `ads_runtime_ends{cause}` counts why each connection to the PLC ended:
  `disconnected`, `link_silent`, `plc_restarted`, `symbols_changed`,
  `no_route`, `closed` or `other`.
- Several peer-mode inputs, to one PLC or to many, work in one process.
