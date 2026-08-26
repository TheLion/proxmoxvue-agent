# Troubleshooting

## The app shows nothing new, but the agent looks fine

Work through these in order. Each step narrows where the break is:
Proxmox → agent → backend.

### 1. Read `/health`

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:9123/health | jq
```

Two timestamps carry the diagnosis:

- `last_proxmox_call` — the agent can reach Proxmox. Stale means
  credentials, network, or a wedged poll loop.
- `last_supabase_push` — a snapshot actually landed in the backend.
  Stale while `last_proxmox_call` is fresh means the agent is collecting
  data it cannot deliver.

Both are held to the same staleness window (~3× the poll interval), and
either one going stale makes `/health` return 503 with a `status` naming
the fault.

**Agents up to and including 1.3.2 only checked the poll.** On those, a
backend that rejects every push still reports `healthy: true, status:
ok` — the push timestamp is in the body but does not count. If you are
on such a version, read `last_supabase_push` yourself before trusting
the verdict, and upgrade.

### 2. Read `/logs`

A failing push is logged at ERROR on every tick, with the backend's own
response in it:

```sh
curl -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:9123/logs?level=error&limit=50"
```

The line to look for is `msg="push snapshot failed"`. Whatever the
backend returned — HTTP status and body — is in the `err` field. That is
usually the whole answer.

### 3. Only then look at the backend

If the agent's log already quotes a backend error, start from that error
rather than from the Supabase dashboard. The dashboard can look entirely
healthy while pushes fail; see below for why.

## Known failure: `PGRST303 "JWT issued at future"`

On 25 August 2026 every snapshot push was rejected for 13 hours. The log
line was:

```
level=ERROR msg="push snapshot failed" err="push snapshot: unexpected status 401: {\"code\":\"PGRST303\",\"details\":null,\"hint\":null,\"message\":\"JWT issued at future\"}"
```

PostgREST refused every access token issued after a certain moment,
claiming its `iat` claim lay in the future. Tokens minted *before* that
moment kept working until they expired — which is why the agent carried
on for another half hour on the token it already held, and only then
went dark.

What makes this one hard to spot from the backend side:

- **Auth kept working.** `POST /auth/v1/token` returned 200 on every
  refresh. The agent got a valid token each time; only the REST call
  rejected it.
- **Static keys kept working.** A request with the legacy anon key (its
  `iat` months in the past) got a normal 200 from the same PostgREST.
- **The dashboard and SQL editor were fine.** They do not carry a
  freshly issued JWT through PostgREST, so nothing looked wrong there.
- **The database clock was correct**, to the second.

How to confirm it in a minute: call the same table with the project's
static anon key, which no client refreshes.

```sh
curl -s -o /dev/null -w '%{http_code}\n' \
  "https://<project>.supabase.co/rest/v1/status_snapshots?select=captured_at&limit=1" \
  -H "apikey: $ANON_KEY" -H "Authorization: Bearer $ANON_KEY"
```

A 200 there while the agent's freshly issued token gets a 401 with
`PGRST303` places the fault in token validation, not in credentials, RLS
or the table.

**What cleared it:** restarting the Supabase project (Project Settings →
General → Restart project). A PostgREST process restart alone did not.
Why the token validation drifted was never established with Supabase, so
treat a recurrence as possible.

## Known failure: channels `joined`, nothing arriving

A second shape of the same problem, seen the same day. `/health` reports
both realtime channels as `joined`, the debug log shows heartbeats being
acknowledged (`sent=276 acked=275 lag=1`), and yet a command created in
the app is never picked up: its row stays `pending` with `claimed_at`
empty. The socket is alive; the subscription behind it is not.

Realtime does not replay INSERTs that fired while a subscription was
down, so the agent catches up by re-querying — and until now it only did
that after a *rejoin*. No disconnect, no rejoin, no catch-up. The tell is
`last_refresh_per_table` in `/health`: if those timestamps are stuck at
the moment the agent started, nothing has re-queried since.

Since the timer was added this bounds itself to about five minutes. On
older agents, restarting the container forces a rejoin and the catch-up
picks up whatever piled up — look for `read_commands catch-up rows=N` in
the log. Commands carry a 30s TTL, so anything old comes back `expired`;
that is the correct outcome, not a second fault.

## Missed snapshots are not resent

A push that fails is logged and dropped — there is no disk buffer and no
catch-up. Whatever window the backend was unreachable stays empty in the
app's history, even after the agent recovers. Detection speed is
therefore the only thing that limits the size of the gap, which is why
`/health` is worth wiring into a monitor rather than checking by hand.

An HTTP monitor that treats 503 as down catches this on its own. A
content-aware monitor (for example an Uptime Kuma JSON query on
`status`, with 503 in the accepted status codes) additionally puts the
reason string in the alert.
