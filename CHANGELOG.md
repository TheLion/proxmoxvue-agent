# Changelog

All notable changes to `proxmoxvue-agent` will be documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.3.4] - 2026-12-25

### Fixed
- **A task that ends with `WARNINGS: n` now counts as successful.**
  Proxmox uses that exit status for a task that did its work but logged
  warnings. The agent treated everything other than `OK` as a failure,
  so a good backup with a warning sent a `backup.failed` notification,
  and a Cloud command such as starting a VM was stored as `failed`.

## [1.3.3] - 2026-08-26

Two blind spots of the same shape, both found while diagnosing a 13-hour
outage: a signal that measured *presence* was being read as proof of
*delivery*. The agent kept polling Proxmox while every push was rejected
and reported itself healthy; its Realtime channels kept answering
heartbeats while no command arrived. Neither is visible from the outside
unless something checks the result rather than the connection.

### Fixed
- **The command catch-ups now also run on a timer**, every 5 minutes,
  instead of only after a Realtime rejoin. That wiring assumed a dead
  subscription announces itself as a disconnect. It does not always: on
  26 August 2026, after the backend was paused and resumed, both
  channels reported `joined` and kept answering heartbeats while no
  INSERT arrived again. A read command created in that window sat
  `pending` until the agent was restarted — the code comment predicted
  exactly this ("without catch-up, missed events stay pending forever"),
  it just assumed the gap would be visible. Realtime still carries every
  normal command; the timer bounds a silent stall to minutes and keeps
  `last_refresh_per_table` in `/health` moving, which is the signal that
  exposed the stall.
- **`/health` now covers the Supabase push, not just the Proxmox poll.**
  A Cloud-coupled agent that polls Proxmox fine but has every snapshot
  push rejected used to report `healthy: true, status: ok`, because the
  verdict rested on `last_proxmox_call` alone — `last_supabase_push` was
  in the body but counted for nothing. On 25 August 2026 that hid a
  13-hour outage: Supabase refused every freshly issued JWT (PostgREST
  `PGRST303`, "JWT issued at future"), no snapshot reached the cluster,
  and the Uptime Kuma monitor watching `/health` stayed green the whole
  time. The push is now held to the same staleness window as the poll —
  they share one tick in `pushOnce`, so there is no second knob — and a
  stale push yields HTTP 503 with a reason naming Supabase. Stand-alone
  agents (#1512) are exempt: they have no Cloud account and never push.

## [1.3.2] - 2026-07-22

The ProxmoxVue website moved to `apps.mjconsultancy.nl/proxmoxvue/` and the
old `proxmoxvue.app` domain will be retired. Nothing breaks on older
agents, but upgrading restores the ability to re-point the backend.

### Changed
- **Remote-config endpoint** now defaults to
  `https://apps.mjconsultancy.nl/proxmoxvue/config/v1.json`. Agents on
  1.3.1 and older keep reaching the old URL through a path-preserving
  301 until the domain lapses; after that their fetch simply fails and
  `Load` falls through to the cache, and then to `BakedInDefault` —
  which holds the current production Supabase URL and publishable key.
  So they keep running. What they lose is the point of server-driven
  config: we can no longer move them to a different backend without
  shipping a new binary. Upgrade to get that back.
- Documentation, `docker-compose.example.yml` and the systemd unit now
  reference the new URLs.

## [1.3.1] - 2026-05-24

Hardening release — 3 critical + 7 important + 8 nice fixes from the
2026-05-23 codebase audit. No API or config changes; safe drop-in.

### Fixed
- **Refresh-token rotation race (C1)**: two concurrent callers hitting
  an expired access-token both POSTed the same `refresh_token` to
  Supabase, the second hit `refresh_token_already_used`, and the agent
  exited with `ErrRefreshRevoked`. `refresh()` is now gated by a
  `singleflight.Group` so concurrent callers share a single in-flight
  refresh.
- **Atomic `config.Save` (C2)**: `os.WriteFile` truncated then wrote,
  so a crash mid-write left an empty/partial `config.yml` — losing the
  rotated refresh-token or HPKE private-key irrecoverably. `Save` now
  writes to a sibling temp file, `fsync`s, then renames.
- **systemd restart-loop on revoked refresh-token (M1)**: bare
  `scripts/proxmoxvue-agent.service` was missing
  `RestartPreventExitStatus=78`. `cp`-deployed agents restart-looped on
  exit-78 and hammered Supabase auth. `install.sh` already had the
  directive; the bare unit file now matches.
- **HTTP `/health` + `/logs` Slowloris hardening (I1)**: ReadHeader /
  Read / Write / Idle timeouts set on the observability server.
- **panic-recovery on every long-lived goroutine (I2)**: a panic in a
  third-party library or on a malformed payload no longer takes the
  whole agent down. Wrapped 11 goroutine sites across runtime, supabase
  (realtime + central refresh), and webhook dispatcher.
- **graceful shutdown for refresh-loop (I3)**: central refresh now uses
  the parent ctx; SIGTERM mid-refresh cancels the POST instead of
  delaying shutdown by up to 30s.
- **Webhook drain on shutdown (I4)**: in-flight Shoutrrr deliveries get
  a 5s drain window before the agent exits, so a Slack/Teams notification
  isn't silently dropped.
- **`io.LimitReader` on every external HTTP response (I5)**: 2 MB cap
  for metadata endpoints, 16 MB for payload endpoints (resources,
  snapshots). Prevents OOM on a pathological server response.
- **Bounded concurrent command handlers (I6)**: catch-up of 200 queued
  commands previously spawned 200 simultaneous Proxmox connections and
  could trigger 429s. Capped at 8 via `semaphore.NewWeighted(8)`.
- **`verify_tls` security default + WARN (M2)**: interactive `--register`
  default flipped from `N` to `Y`. Startup logs a prominent INSECURE
  warning when `verify_tls: false` so it's visible in production logs.
- **Config-mode permission check (M3)**: WARN at start if `config.yml`
  is group/world-readable — `chmod 0600` protects the refresh-token and
  HPKE private-key from local users on shared hosts.
- **`enroll` honours SIGINT (M4)**: `--register` HTTP POST now uses
  `NewRequestWithContext` so Ctrl-C cancels the request instead of
  blocking until the 30s timeout.
- **`read_command` invariant (N6)**: reject `status=done` with `nil`
  result early — prevents iOS from rendering an empty cluster-view as
  if it were authoritative.

### Changed
- **`await-task` poll uses a ticker (N1)**: replaces `time.After` which
  leaked a timer per iteration on long-running awaits.
- **Realtime dial-URL var renamed (N4)**: defuses log-shadow risk;
  the URL embeds the publishable key.
- **Throttle-cleanup scaling note (N5)**: O(n) per dispatch is fine at
  homelab scale (hundreds of guests, dozens of webhooks). Documented
  the limit for future >1000-key deployments.
- **Preventive redaction note on Proxmox error body (N2)**: today the
  truncated body cannot leak the API token (auth lives in the header,
  not the URL), but the note guides future maintainers if an endpoint
  ever mirrors auth-related fields back.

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
