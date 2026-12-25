# Architecture

## What the agent does

The agent is a small Go daemon that runs on your Proxmox VE host or on
any Linux machine in the same network (e.g. a Raspberry Pi 4 or 5 on
your LAN). It bridges your Proxmox cluster to the ProxmoxVue Supabase
backend so the ProxmoxVue iPad app can manage the cluster from
anywhere, without opening the Proxmox web-UI to the internet.

## Data flow

```
┌───────────────┐                 ┌──────────────────┐               ┌────────────────────┐
│ iPad app      │ ─── Supabase ── │ Supabase         │ ─── WS/REST ──│ Agent              │
│ (Anonymous    │    Realtime     │ (Postgres + RLS) │    outbound   │ (Proxmox host or   │
│  Auth)        │                 │                  │   only        │  LAN machine / Pi) │
└───────────────┘                 └──────────────────┘               └──────────┬─────────┘
                                                                                │ localhost
                                                                                │ or LAN
                                                                                ▼
                                                                       ┌───────────────┐
                                                                       │ Proxmox VE    │
                                                                       │ REST API      │
                                                                       │ (api2/json)   │
                                                                       └───────────────┘
```

The agent makes only outbound connections. No port is opened on the
machine it runs on. When the agent runs off-host, the connection from
agent to Proxmox API stays inside your LAN over HTTPS (Proxmox's
self-signed cert by default, or a trusted cert if you've installed one).

## Event notifications (webhooks)

When `webhooks:` is configured the agent also runs an event-detection
path, independent of the Supabase push. It is enabled lazily: no
`webhooks:` means none of the machinery below is even constructed.

**Detection.** Two sources feed events:

- *Snapshot diff:* the main 30 s poll loop already fetches
  `/cluster/resources`. An in-memory `Differ` compares each snapshot to
  the previous one and emits `node.offline` (online → not-online) and
  `vm.stopped` (running → stopped). State is per-process and not
  persisted.
- *Tasks watcher:* a separate 60 s ticker polls `/cluster/tasks` and
  emits `backup.failed` for each finished `vzdump` task that failed;
  `WARNINGS: n` counts as success. `vzdump` tasks are filtered client-side because
  `/cluster/tasks` has no server-side type filter. The watcher
  de-duplicates on task UPID.

Both sources follow a baseline rule: the first poll only records state
and emits nothing. As a consequence, an event that begins before the
agent starts, or that spans an agent restart, is lost. This is an
accepted v1 limitation in exchange for not persisting state.

`vm.stopped` fires on the state transition alone; it cannot tell *how*
or *by whom* a guest was stopped. A graceful shutdown, a hard stop, and
a crash all look identical, and a stop issued from the ProxmoxVue app,
the Proxmox web-UI, or the CLI all surface the same `vm.stopped`. (The
post-action push in `handleCommand` skips the Differ, but that only
avoids a data race on the non-goroutine-safe Differ and a duplicate
detection; the next regular poll catches the transition regardless. It
does not suppress app-initiated stops.)

**Dispatch.** Each event is routed by URL scheme:
`http(s)://` → generic-mode (the agent POSTs a JSON payload itself);
a provider scheme (`slack://`, `teams://`, etc.) → Shoutrrr-mode
(`shoutrrr.Send` builds the provider payload). Delivery is
fire-and-forget: one goroutine per (event, target), 5 s timeout, one
retry on a network error or 5xx, no retry on 4xx. A throttle of one
message per 5 minutes is keyed on `(target, kind, subject)`. The
target is stored as an FNV hash so a URL secret never reaches a log
line or error path. Throttling is per-target: the same event still
reaches a second, independent destination.

## Bootstrap (remote-config)

Before the data flow above kicks in, the agent fetches a small JSON
config from `https://apps.mjconsultancy.nl/proxmoxvue/config/v1.json` to learn which
Supabase project to talk to. The endpoint returns:

| Field | Meaning |
|---|---|
| `schema_version` | `1`; bump on breaking changes |
| `supabase_base_url` | REST + Realtime base, e.g. `https://<ref>.supabase.co` |
| `supabase_publishable_key` | The `sb_publishable_…` key (NOT a service-role key) |
| `supabase_realtime_url` | Optional override for the WS URL |
| `min_agent_version` | Optional. If set and the running binary is older (semver), the agent refuses to start. Used as a soft kill-switch when a bad release needs to be retired. |
| `issued_at` | UTC ISO-8601 timestamp |

Loading priority on startup: live HTTP fetch (8 s timeout), then on-disk
cache (`/var/lib/proxmoxvue-agent/remote-config.json`), then the
baked-in default compiled into the binary. This guarantees that an
offline restart still works.

A background `RefreshLoop` re-fetches every 6 h. New values take effect
on the next `--register` or restart, not in-flight, since the Supabase
client is built once at start.

This indirection lets us rotate the backend (or block a buggy agent
build) without shipping a new binary release.

## Command flow

Commands are INSERTed into `public.commands` by the iOS app (the
owner). The agent subscribes via Supabase Realtime to INSERT events
filtered by `host_id=eq.<mine>`, claims the row atomically with a
PATCH conditional on `status=eq.pending`, runs the corresponding
Proxmox action, and writes the result back to the same row.

### Command contract

| Field | Value |
|---|---|
| `kind` | `start` \| `stop` \| `reboot` \| `shutdown` \| `suspend` \| `resume` |
| `payload.guest_kind` | `qemu` \| `lxc` |
| `payload.node` | Proxmox node name |
| `payload.vmid` | Numeric VMID |

Iteration 1 covers power actions only. Snapshot, create, delete, and
config-edit follow in later iterations.

### TTL (decision #196)

`expires_at` defaults to `now() + 30s`. A command that is past its
expiry at claim time is written off as `status=expired` and never
executed. This prevents an agent that comes back online after a long
network hiccup from running stale commands.

### Idempotency

The `ClaimCommand` PATCH sets `status=claimed` conditional on
`status=eq.pending`. PostgREST returns an empty array when the
condition does not match; the agent interprets that as "already
claimed". Two agents claiming the same row at the same time therefore
get an automatic winner/loser split.

### Catch-up and presence gating

Two mechanisms, answering different questions.

**Catch-up** answers "what did I miss". Realtime does not replay
INSERTs that fired while a subscription was down, so the agent
re-queries for `pending` rows. That runs on every successful (re)join,
and — since 1.3.3 — every 5 minutes regardless. The timer exists
because a rejoin is not guaranteed to happen: on 26 August 2026 the
backend was paused and resumed, after which both channels reported
`joined` and kept answering heartbeats while no INSERT ever arrived
again. No disconnect meant no rejoin meant no catch-up, and a command
created in that window stayed `pending` indefinitely. The query is
cheap and usually returns nothing; its second job is keeping
`last_refresh_per_table` in `/health` moving, which is the only outside
signal that the subscription is still delivering.

**Presence** answers "is the agent there right now". The agent enables
Supabase Realtime presence on its command channel and the iOS app
subscribes: while the WS is connected clients see `presence_join` and
enable enqueue actions; on a drop they get `presence_leave` within
~15 s and the UI disables them. Stricter than `hosts.last_seen_at`
(REST-based, misses WS-only disconnects).

Presence is a liveness signal, not a delivery signal — the outage above
is exactly the case where it stays green while nothing arrives. Do not
use it as evidence that data is flowing; that is what the timestamps in
`/health` are for. The 30 s command TTL remains the safety net for the
race where the WS drops between enqueue and execution.

## Outbound connections

| Target | Protocol | Purpose |
|---|---|---|
| `<project>.supabase.co:443` | HTTPS | REST calls: auth token refresh, INSERT status snapshots, UPDATE command results |
| `<project>.supabase.co:443` | WSS (WebSocket) | Realtime subscription on the `commands` table; receives app-to-agent commands with <1s latency |
| Proxmox API (`localhost:8006` or LAN address `:8006`) | HTTPS (Proxmox API) | Cluster/node/VM status and action execution (start, stop, reboot, snapshot). Reaches the Proxmox host directly when the agent is on-host, or over the LAN when the agent runs on a separate machine. |

## On-host files

| Path | Mode | Owner | Contents |
|---|---|---|---|
| `/usr/local/bin/proxmoxvue-agent` | `0755` | `root:root` | Binary |
| `/etc/proxmoxvue-agent/` | `0700` | `root:root` | Config directory |
| `/etc/proxmoxvue-agent/config.yml` | `0600` | `root:root` | Supabase refresh token + Proxmox API token |
| `/etc/systemd/system/proxmoxvue-agent.service` | `0644` | `root:root` | Systemd unit |
| `/var/lib/proxmoxvue-agent/` | `0700` | `root:root` | Cache directory |
| `/var/lib/proxmoxvue-agent/remote-config.json` | `0644` | `root:root` | Cached startup-config (Supabase URL/key/min version). Non-secret; rewritten on every successful fetch. |

## Credentials

The agent holds two credentials, both scoped to the single host it
runs on:

1. **Supabase refresh token.** Identifies this agent as the unique user
   linked to one `hosts` row via `agent_user_id`. RLS enforces that
   this user can only INSERT into `status_snapshots` and UPDATE
   `commands` rows where `host_id` matches its JWT claim.

2. **Proxmox VE API token.** A dedicated Proxmox token (not a root
   password) that you create during setup. The agent uses it for all
   local Proxmox calls. You control which actions it can perform
   through Proxmox's own ACL system.

Neither credential is hardcoded in the binary. Both live in
`/etc/proxmoxvue-agent/config.yml` at mode `0600`, readable only by
root.

## Token rotation

Supabase refresh tokens rotate on every refresh (roughly every hour
while the agent is running). The previous token is invalidated after
a 10-second reuse window. A backup of the config file taken more than
a few minutes ago therefore contains a token that no longer works;
Supabase's "detect and revoke compromised refresh tokens" feature
triggers and revokes the entire session chain if an old token is
replayed.

## Revocation

To revoke an agent from the cloud side:

1. Remove the host in the iPad app (Settings → Hosts → delete)
2. The app marks `hosts.agent_user_id = null` and deletes the
   corresponding `auth.users` row
3. The agent's next token-refresh attempt fails with
   `refresh_token_not_found` and the service exits; it will need to
   be re-enrolled with a fresh code

## What does NOT leave your host

- Proxmox root credentials (the agent never sees them)
- Proxmox VM contents (disk images, backups)
- Guest OS details beyond what the Proxmox API exposes (CPU/memory
  usage, running state)
- Log files from inside your VMs

Cluster status snapshots sent to Supabase contain node names, VM/LXC
IDs, CPU/memory usage, and storage-pool utilization: the same
information the Proxmox web-UI displays on its dashboard.

## Logging

The agent logs to stdout/stderr (captured by systemd-journald) and a
rotated file under `/var/log/proxmoxvue-agent/`. Credentials are never
logged:

- Config structs have custom `String()` methods that render tokens as
  `[REDACTED]` when formatted with `%+v`
- A unit test (`config_test.go`) enforces this so future refactors
  cannot accidentally leak tokens
- Log level defaults to `INFO`; enable `DEBUG` via `AGENT_LOG_LEVEL=debug`
  in the systemd unit (tokens remain redacted)

### Level allocation

Each level has a single intent so operators and developers can predict
where to look without scanning unrelated noise.

- **ERROR:** operator action required. Examples: command dispatch
  failure (Proxmox API), command claim/complete DB failure, Proxmox
  poll failure, Supabase push failure, session permanently revoked.
- **WARN:** transient condition that the agent recovers from
  automatically. Examples: realtime channel join rejected, WS frame
  decode skipped, transient HTTP retries.
- **INFO:** operator default; key events worth one line in journalctl.
  Examples: agent started/stopping, snapshot pushed (per push),
  command claimed/dispatched/done/expired, refresh token rotated.
- **DEBUG:** every observable agent activity, used for E2E
  troubleshooting and performance tuning. Includes: realtime WS
  dial/connect, channel join request and reply, presence track,
  heartbeat (every 25 s), postgres_changes events (pre-filter), HTTP
  request and response (method, URL, status; no bodies), snapshot
  fetch counts/size/duration, config load (path + mtime), command
  pipeline (claim attempt, payload validation, await-poll tick).

If you find yourself adding a `slog.Info` for a high-volume happy-path
event (more than once per minute), it almost certainly belongs at
DEBUG instead.
