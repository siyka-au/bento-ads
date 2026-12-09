# Changelog

Notable changes to bento-ads, grouped by topic.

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
