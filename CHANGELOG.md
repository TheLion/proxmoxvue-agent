# Changelog

All notable changes to `proxmoxvue-agent` will be documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.3.0] - 2026-05-22

### Added
- Opt-in HTTP observability server (#1635): two bearer-token
  authenticated endpoints, disabled by default. `/health` returns JSON
  (agent version, uptime, last Proxmox call, last Supabase push,
  per-table refresh times, realtime channel states) plus a computed
  `healthy`/`status` verdict, and responds HTTP 503 when no successful
  Proxmox poll happened within ~3× the poll interval. That way
  monitoring tools (Prometheus, Uptime Kuma) alert on a wedged poll
  loop, not just a dead process. `/logs` tails the rotated log file as
  plain text, filterable by level and line count, for remote debugging
  without SSH. Enable via the new `agent.http:` config section; binds
  to `127.0.0.1:9123` (localhost-only) by default.

### Changed
- Per-output log levels (#1637): stderr (`docker logs` / journalctl)
  and the rotated log file now have independent verbosity. stderr
  defaults to a compact `info`, the file to a verbose `debug`, so an
  at-a-glance `docker logs` stays readable while the full forensic
  trace is kept on disk. New `agent.log_level_stderr` and
  `agent.log_level_file` config keys; the legacy `agent.log_level` is
  copied to both when set, and `AGENT_LOG_LEVEL` still overrides both.

## [1.2.1] - 2026-05-22

### Fixed
- `backup.failed` webhook events did not fire: the agent requested
  `/cluster/tasks?typefilter=vzdump`, but that endpoint's schema
  rejects a `typefilter` parameter (Proxmox returns HTTP 400). The
  agent now requests `/cluster/tasks` without parameters and filters
  to `vzdump` tasks client-side. `node.offline` and `vm.stopped` were
  not affected.

## [1.2.0] - 2026-05-22

### Added
- Webhook event notifications (#1512): the agent sends a notification
  on cluster events (`node.offline`, `backup.failed`, `vm.stopped`) to
  user-configured targets. Two modes, routed on the URL scheme:
  Shoutrrr for native providers (Slack, Teams, Discord, Pushover, ntfy,
  OpsGenie, etc.) and generic HTTP-POST with a JSON payload for
  everything else (Apprise, n8n, PagerDuty incoming, etc.). Opt-in per
  event via the new `webhooks:` config section; per-target throttling
  of one message per 5 minutes. `backup.failed` reads `/cluster/tasks`,
  which needs `Sys.Audit` on the Proxmox API token.
- Stand-alone mode (#1512): the agent now runs without a Cloud account
  when only `proxmox:` and `webhooks:` are configured. Supabase
  enrollment becomes optional, so webhook notifications are usable as a
  stand-alone daemon. The startup log reports the active mode
  (`full-enrolled`, `cloud-only`, or `standalone`).

## [1.1.0] - 2026-05-14

### Added
- Allow `/api2/json/nodes/<node>/qemu/<vmid>/agent/get-fsinfo` on the
  read-endpoint whitelist so the iPad app can fetch real filesystem
  usage for QEMU VMs via the QEMU guest-agent. Only `get-fsinfo` is
  whitelisted; destructive agent endpoints (`exec`, `file-write`, etc.)
  remain denied.

### Changed
- Docker entrypoint default for `log_file_path` is now
  `${PROXMOXVUE_CONFIG_DIR}/proxmoxvue-agent.log` (was `agent.log`),
  matching the agent's compiled-in default filename. Only affects
  fresh installs; existing `config.yml` files are preserved.
- Docker `HEALTHCHECK` is now backed by a dedicated heartbeat file
  (`${PROXMOXVUE_CONFIG_DIR}/.last-poll`) that the agent touches on
  every poll attempt, instead of inferring liveness from log file
  mtime. Decouples the check from `AGENT_LOG_LEVEL`: the routine
  per-poll log line is at `Debug` by design, so info-level operators
  (the default) previously saw `unhealthy` after 2 minutes despite a
  working poll loop.

### Added
- HPKE keypair auto-heal at agent startup: when `supabase.private_key`
  is missing in config (e.g. installs from before #1476), the agent
  generates a fresh X25519 keypair, persists the private key to
  config.yml, and uploads the matching public key to
  `clusters.public_key`. Replaces the previous WARN log plus manual
  re-enrollment workaround. Idempotent on retry; upload failure is
  best-effort and re-attempted on next restart.
- New `--rotate-key` command: generates a fresh HPKE keypair and
  uploads the matching public key without re-running enrollment.
  Useful for explicit key rotation or for recovering from a missing
  private_key when Supabase enrollment fields are still valid.
- New `internal/keysync` package consolidates keypair lifecycle
  (`EnsurePrivateKey`, `RotateKey`, `UploadPublicKey`). Reused by
  `--register`, `--run` (auto-heal), and `--rotate-key`.
- End-to-end encryption of LXC create-passwords via HPKE (Curve25519
  with ChaCha20Poly1305, RFC 9180): `--register` generates an X25519
  keypair, uploads the public key to `clusters.public_key`, and the
  dispatcher decrypts `password_enc` with the private key stored in
  `config.yml`. Plaintext `password` remains as a fallback for one
  release with a WARN log, to support pre-#1476 iOS builds (#1476).
- Initial agent skeleton with `--register CODE` enrollment flow
- Config loading/saving (`/etc/proxmoxvue-agent/config.yml`, mode `0600`)
- Redacting `String()` methods on credential-bearing structs so
  `fmt.Printf("%+v", cfg)` never leaks the Supabase refresh token
- 30s status-snapshot push (`status_snapshots` INSERT via PostgREST)
- Proxmox REST adapter: `cluster/resources`, power-actions
  (start/stop/reboot/shutdown/suspend/resume) + UPID polling
- Supabase Realtime WS subscribe on `public.commands` with presence
  enabled (iOS clients can see the agent's WS-online state via
  `presence_join`/`presence_leave`, stricter than `last_seen_at`)
- Command dispatcher: atomic claim (conditional PATCH on
  `status=pending`), Proxmox dispatch, await UPID, result write-back
  with `exitstatus`. TTL-expired rows are marked `expired` so the
  iOS-UI can surface that state instead of hanging on `pending`
