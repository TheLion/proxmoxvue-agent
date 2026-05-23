# proxmoxvue-agent codebase audit — 2026-05-23

Auditor: Explore agent (model: opus) · scope read-only · caveman style

## Executive summary

- Files scanned: ~26 production `.go` (~5k LOC in `internal/` + `cmd/`)
- Findings: **2 critical · 6 important · 7 nice**
- Top 3 risks:
  1. Concurrent refresh-token race in `supabase.Client.refresh()` → revokes session, requires manual re-enroll (`internal/supabase/client.go:212-220, 232-292`)
  2. Non-atomic `config.Save()` on agent start + first private-key generation → crash mid-write corrupteert config.yml, verliest private_key (HPKE passwords blijven undecryptable) of refresh_token (`internal/config/config.go:582-597`)
  3. HTTP observability server zonder `ReadHeaderTimeout`/`ReadTimeout`/`WriteTimeout` → Slowloris vanaf elk lokaal proces wedget `/health` + `/logs` (`internal/agenthttp/server.go:72`)

Codebase quality hoog: secret-redaction discipline consistent, claims atomic, ctx-cancellation gepropageerd, realtime channel reconnect met ack-lag-detectie, read-RPC endpoint-whitelist. Geen panics in production-code. Geen `fmt.Println`-leaks. Dispatcher fail-and-completes correct i.p.v. stuck.

## Critical

### C1 — Concurrent refresh-token race revokes sessie
- **File:** `internal/supabase/client.go:212-220` en `:232-292`
- **Severity:** critical
- **Issue:** `access()` releases `c.mu` VÓÓR `refresh()` aanroep. Twee callers die expired token zien (bv. read-RPC PATCH vanuit `read_dispatcher.Handle` + 30-min central refresh-loop tick, of 401-retry vanuit `patchWithAuth` parallel met `getRows`) doen beide POST `/auth/v1/token?grant_type=refresh_token` met dezelfde `refreshToken`. Supabase rotateert refresh-tokens; tweede call krijgt `refresh_token_already_used` → returns `ErrRefreshRevoked` → `main` exit code 78 → systemd `Restart=` policy excludes 78 → agent staat dood tot manual `--register`. Geen `singleflight.Group` of in-flight `sync.Mutex` om `refresh()`.
- **Why:** User's iOS-app stopt stil met cluster praten. Recovery: SSH naar host + re-pair. Race-window klein (paar honderd ms HTTP), maar refresh-loop tickt elke 30 min en elk read_command in dat raam triggert het.
- **Fix sketch:** Gate `refresh()` met `sync.Mutex` of `singleflight.Group`; tweede caller wacht en gebruikt fresh access-token. Re-check `c.expiresAt > refreshSkew` na de wait.
- **Baserow:** new.

### C2 — `config.Save()` non-atomic; crash mid-write verliest private_key/refresh_token
- **File:** `internal/config/config.go:582-597` (direct `os.WriteFile`)
- **Severity:** critical
- **Bypass-callers:**
  - `cmd/proxmoxvue-agent/main.go:111` (rewrite op elke start om defaults te vullen)
  - `cmd/proxmoxvue-agent/main.go:246, 285` (register / interactive prompt save)
  - `internal/keysync/keysync.go:51, 67` (save fresh HPKE private key)
- **Issue:** `os.WriteFile` truncates target → writes. SIGKILL/power-cut/reboot in ~1ms write-window → config.yml leeg of partial. Enige atomic-pad: `runtime.persistRefreshTo` (`runtime.go:498-519`).
- **Why:** Corrupte config.yml → agent weigert te starten. Erger: crash tijdens `EnsurePrivateKey` na generatie maar vóór write-complete → in-memory key weg, fresh `--run` ziet geen private_key, auto-heal genereert ANDERE keypair, upload ANDERE public key, en elke in-flight LXC-create password die nog naar OUDE key sealed is faalt voor altijd met `"hpke open"`-errors.
- **Fix sketch:** Hergebruik `persistRefreshTo`-pattern. Maak `config.Save` zelf atomic (write naar `path+".tmp"` in zelfde dir, `chmod 0600`, `os.Rename`). `persistRefreshTo` collapseert dan tot thin wrapper.
- **Baserow:** new.

## Important

### I1 — HTTP observability server zonder timeouts
- **File:** `internal/agenthttp/server.go:72` (`srv := &http.Server{Addr: s.bind, Handler: mux}`)
- **Severity:** important
- **Issue:** Geen `ReadHeaderTimeout`/`ReadTimeout`/`WriteTimeout`/`IdleTimeout`. Default = unbounded. Bearer-auth wrapper draait INSIDE `next`, na request-body-acceptance. Slowloris-style attacker (of buggy client) druppelt header-bytes 1/min, pint één connection per slow-client, uitput file-descriptors / goroutine-stacks.
- **Why:** Gedocumenteerd "opt-in localhost-only by default", maar operators die exposen aan LAN (normaal voor Uptime Kuma probe vanaf andere host) krijgen unauthenticated DoS-surface zelfs met valid bearer-token. Ook op 127.0.0.1: elk lokaal proces wedget hem.
- **Fix sketch:** `srv.ReadHeaderTimeout = 5*time.Second`, `srv.ReadTimeout = 10*time.Second`, `srv.WriteTimeout = 30*time.Second` (tail-of-logs mag even duren), `srv.IdleTimeout = 60*time.Second`. `agenthttp` importeert al `time`.
- **Baserow:** new.

### I2 — Geen `recover()` in long-lived goroutines; één panic kill de daemon
- **Files:** 10+ goroutine-sites in `internal/supabase/realtime.go` (`runSubscription`, heartbeat goroutine :314, central-refresh in `client.go:143`), `internal/runtime/runtime.go` (`runTasksWatcher`, twee `cmd`/`read`-loops :233/260, per-command `handleCommand` :226/235/253/262, http-server goroutine :143), `internal/webhook/dispatcher.go:97`
- **Severity:** important
- **Issue:** Elke panic in third-party lib (HPKE, Shoutrrr, `coder/websocket`), slice-OOB op malformed Proxmox response, of nil-deref op partial JSON-decode crasht hele proces. systemd restart, maar pathological input (bv. één tampered `commands.payload`-row) crash-loopt de agent infinitief.
- **Why:** Eén bad Supabase-row → agent offline voor elk command op die cluster. Realistic: malicious row via direct SQL/test, of toekomstige Proxmox-versie emit een payload-shape die de differ panicked.
- **Fix sketch:** Helper `defer recoverGoroutine("name")` die ERROR-logt met stack + `runtime/debug.Stack()`, dan return. Wrap elke top-level goroutine. Per-command goroutines: panic recovers + completes command status=failed.
- **Baserow:** new.

### I3 — Refresh-loop gebruikt `context.Background()` voor network-call
- **File:** `internal/supabase/client.go:163-192` (`refreshAndPushAll`)
- **Severity:** important
- **Issue:** `ctx := context.Background()` op regel 164; doorgegeven aan `c.refresh(ctx)`. Refresh-POST negeert agent-shutdown. 30s `httpClient.Timeout` cap per call, maar functie loopt tot completion bij elke tick zelfs als shutdown gevraagd is. Combineer met C1: in-flight `refresh` overlapt real caller's `refresh` → revoke-race triggered.
- **Why:** Graceful shutdown delayed tot 30s door in-flight refresh; binnen systemd's default 90s `TimeoutStopSec`, maar gecombineerd met HTTP-server 5s drain + andere shutdown-werk kan het overschrijden.
- **Fix sketch:** Thread parent `ctx` (saved in `startRefreshLoopFor`) door naar `refreshAndPushAll`, of pak `hbCtx`-analoog.
- **Baserow:** new.

### I4 — `webhook.Dispatcher` in-flight deliveries abandoned op shutdown
- **File:** `internal/webhook/dispatcher.go:96-101` + `internal/runtime/runtime.go:160-170` (geen `dispatcher.Wait()` op ctx.Done)
- **Severity:** important
- **Issue:** `Dispatcher` doet `wg.Add` per delivery (line 96) maar runtime roept nooit `Wait()`. Op SIGTERM keert main-loop direct terug, ctx cancelt, maar in-flight Shoutrrr `sender.Send` (synchronous, geen ctx) voor slack/teams/pushover loopt door. 5s `genericTimeout` covers HTTP, maar Shoutrrr is provider-afhankelijk; sommige calls blokken op TCP-connect tot OS-default ~75s.
- **Why:** Alert-storm bij shutdown → notifications silently lost. Stuck Shoutrrr-call op wedged Slack-webhook → process leeft door systemd's kill-window → SIGKILL → "agent stopping"-log nooit naar disk.
- **Fix sketch:** In `runtime.Start` na main-loop exit: `webhookDispatcher.Wait()` binnen `select` met hard 5s deadline. Drop goroutine als deadline fires.
- **Baserow:** new.

### I5 — Unbounded `io.ReadAll` op elke Supabase-response
- **Files:** `internal/supabase/client.go:256`, `internal/supabase/rest.go:48, 99`, `internal/supabase/commands.go:130` (in `attempt`)
- **Severity:** important
- **Issue:** Elke Supabase-response body via `io.ReadAll`, geen `LimitReader`. Pending-commands GET (`limit=200`) bij grote payload, of misconfigured/MITM-proxy met multi-GB stream → OOM. `remoteconfig` limit correct 64KB; Supabase-paths niet.
- **Why:** Niet exploitable vanuit iOS (RLS filtert payloads), maar operationeel risico. Proxmox-host met 1-2GB RAM (small homelab) → OOM-kill agent. Recovery automatisch via systemd, maar zelfde call herhaalt.
- **Fix sketch:** Wrap `resp.Body` in `io.LimitReader(resp.Body, 2*1024*1024)` (of 16MB voor snapshot-endpoints; snapshot-push side is bounded door Proxmox `/cluster/resources` ~100KB op grote clusters). Idem Proxmox-client (`proxmox/client.go:123, 148, 178, 213, 247`).
- **Baserow:** new.

### I6 — `runtime` spawnt onbounded goroutine per command
- **File:** `internal/runtime/runtime.go:226, 235, 253, 262` (`go handleCommand(...)`, `go handleReadCommand(...)` in tight `for cmd := range cmdCh`-loop)
- **Severity:** important
- **Issue:** Elk realtime-event én elk catch-up-row launches fresh goroutine. Met `ActionTimeout=5min` per command → malicious actor (of real cluster-recovery die 1000 queued commands feuert) spawnt 1000+ goroutines die elk een Proxmox-API HTTP-connection vasthouden tot 5min. Proxmox default conn-limit → 429s en hele batch faalt.
- **Why:** Degraded service onder load. `handleCommand` roept `pushOnce` na `waitForClusterStateMatch` aan, die zelf polls `/cluster/resources` elke 500ms — fan-out 100 concurrent commands → 200 r/s tegen Proxmox.
- **Fix sketch:** Bound concurrency met worker-pool (`semaphore.NewWeighted(8)` of channel-pool); claim is al geserialiseerd door Supabase, queue-drop kost niets.
- **Baserow:** new.

## Nice-to-have

### N1 — Proxmox `AwaitTaskCompletion` gebruikt `time.After` in loop (timer-leak)
- **File:** `internal/proxmox/actions.go:307-311`
- **Issue:** `time.After(pollInterval)` cre fresh `*time.Timer` per tick. Tot 500ms passeert houdt elke één een reference; bij 5min wait = 600 niet-gereclaimde timers worst-case. Memory triviaal, idiom is `time.NewTimer + .Stop()` of `time.NewTicker`.
- **Fix sketch:** `t := time.NewTicker(pollInterval); defer t.Stop()` + `<-t.C`.

### N2 — Proxmox raw GET response body verbatim in error messages
- **File:** `internal/proxmox/client.go:128, 153, 183, 218, 252`
- **Issue:** `fmt.Errorf("status %d: %s", resp.StatusCode, truncate(string(body), 200))`. Proxmox error-bodies echoen soms URL+query terug; future endpoints kunnen token-IDs echoen. 200-char truncate helpt maar redact niet. Vandaag geen leak.
- **Fix sketch:** Houd as-is + TODO. Niet exploitable in huidig pad.

### N3 — `tmp.Close()` error genegeerd in `persistRefreshTo`
- **File:** `internal/runtime/runtime.go:504`
- **Issue:** Ignored close-error. Harmless vandaag omdat `config.Save` truncates-and-writes, maar als `config.Save` later append/O_EXCL gebruikt wordt het stille close-error een real bug.
- **Fix sketch:** `if err := tmp.Close(); err != nil { return fmt.Errorf("close temp: %w", err) }`.

### N4 — Realtime URL-log shadow-var risico
- **File:** `internal/supabase/realtime.go:175` (`slog.Debug("realtime ws dial", "table", table, "url", c.realtimeURL)`)
- **Issue:** `c.realtimeURL` is bare wss-URL; apikey-query wordt op regel 174 toegevoegd in lokale `url` (`url := fmt.Sprintf("%s?apikey=%s&vsn=1.0.0", ...)`). Lokale var shadows. Vandaag fine. Risico: refactor logt per ongeluk lokale `url` → publishable key leak (low impact: publishable key is client-shared, maar discipline).
- **Fix sketch:** Rename lokale var naar `dialURL` of `wsURL`.

### N5 — `webhook.Dispatcher.cleanupLocked` walks volledige map per Dispatch
- **File:** `internal/webhook/dispatcher.go:110-116`
- **Issue:** O(n) cleanup per event. Met honderden guests crashing in seconden → cleanup zelf O(n²) in throttle-table size. Fine voor homelab, flag voor larger deploys.
- **Fix sketch:** Time-bucket eviction met heap, of accept + documenteer.

### N6 — `readCommand.CompleteReadCommand` accepts `result==nil` silently
- **File:** `internal/supabase/read_commands.go:65-82`
- **Issue:** Op `status="done"` met `result==nil` → row krijgt `result: null` (key wordt omitted). iOS-side kan key wel/niet verwachten; verify row-contract / iOS-decoder.
- **Fix sketch:** Enforce `result != nil` wanneer `status == "done"`, anders explicit error.

### N7 — Snapshot-name pattern accepteert uppercase
- **File:** `internal/proxmox/actions.go:262`
- **Issue:** Regex `^[a-zA-Z][a-zA-Z0-9_-]{1,39}$` matcht uppercase. Proxmox PVE::JSONSchema `/i`-suffix = case-insensitive, dus uppercase werkt. Comment + code stemmen overeen; confidence medium — verify op live PVE.
- **Fix sketch:** Test tegen live PVE; geen change als bevestigd.

## Baserow cross-ref

- Already-tracked overlap: geen — alle findings nieuw t.o.v. #1364 (guest config-edit), #1422 (iOS-side race), #1468 (--register cluster-rejoin)
- Suggested new: 8 (C1, C2, I1–I6). N1–N7 vouwbaar in één "Agent: small Go hygiene cleanups"-backlog-item

## Review annotations

Te vullen in Step 2.
 (2026-05-23)

Reviewer: Explore agent · spot-checked all findings + scanned for missed categories

### Per-finding verdict

| ID | Verdict | Note |
|----|---------|------|
| C1 | confirmed | No `singleflight.Group` / `sync.Mutex` around `refresh()` (grep `internal/supabase/*.go`: only `c.mu` for state, not refresh-gating). `access()` releases `c.mu` before calling `refresh()` at `client.go:219-220`. `ErrRefreshRevoked` defined at `client.go:209`, surfaced to main at `main.go:170-172`, exits with `exitRevoked=78` at `main.go:43`. **Blast-radius asymmetry**: `scripts/install.sh:108` has `RestartPreventExitStatus=78` → install.sh-deployed agents stay dead until manual `--register`. But `scripts/proxmoxvue-agent.service` does NOT (see M1) → cp-deployed agents enter restart-loop hammering Supabase. |
| C2 | confirmed | `config.go:582-597`: direct `os.WriteFile`, no temp+rename. Bypass-callers confirmed at `main.go:111, 246, 285` and `keysync/keysync.go:51, 67`. Only `runtime.go:498-519` (`persistRefreshTo`) uses atomic temp+chmod+rename pattern. |
| I1 | confirmed | `agenthttp/server.go:72`: `srv := &http.Server{Addr: s.bind, Handler: mux}` — no `ReadHeaderTimeout`/`ReadTimeout`/`WriteTimeout`/`IdleTimeout`. Defaults bind to `127.0.0.1:9123` (`config.go:310`) which limits remote DoS, but does not block local process Slowloris. |
| I2 | confirmed | Spot-checked: `realtime.go:68,92,314`, `runtime.go:143,226,233,235,253,260,262`, `webhook/dispatcher.go:97`, `client.go:143`. Zero `recover()` calls in production code (grep `internal/ cmd/` excluding `_test.go`). |
| I3 | confirmed | `client.go:163-164`: `ctx := context.Background()` in `refreshAndPushAll`; passed to `c.refresh(ctx)`. Refresh-POST ignores parent ctx cancellation. Combined with C1 makes the race more likely (in-flight refresh overlaps real caller refresh). |
| I4 | confirmed | `dispatcher.go:96-101`: `d.wg.Add(1)` per delivery; `Wait()` at line 106 commented "Used by tests; the runtime treats delivery as fire-and-forget and never calls it". Verified `runtime.go:160-170` has no `Wait()` call on shutdown. |
| I5 | confirmed | `supabase/client.go:256`, `supabase/rest.go:48,99`, `supabase/commands.go:130`, `proxmox/client.go:123,148,178,213,247`, `enroll/enroll.go:57` all `io.ReadAll` without `LimitReader`. Only `remoteconfig/fetcher.go:111` uses `LimitReader(resp.Body, 64*1024)`. |
| I6 | confirmed | `runtime.go:226,235,253,262` `go handleCommand(...)` / `go handleReadCommand(...)` in tight loops. The realtime channel buffer is `make(chan ..., 16)` (`realtime.go:66,90`) which backpressures the WS read-loop, but catch-up via `PendingCommands` returns up to 200 rows (`commands.go:53`) and the catch-up loop at `runtime.go:225-227` spawns one goroutine per row with no semaphore. Claim is atomic (serializes WORK) but does NOT bound SPAWN. |
| N1 | confirmed | `proxmox/actions.go:307-311`: `time.After(pollInterval)` in poll loop. Worst-case 600 unreclaimed timers over 5min wait; trivial memory but non-idiomatic. |
| N2 | confirmed, severity adjust→nice (as-is) | `proxmox/client.go:128,153,183,218,252`: `truncate(string(body), 200)`. Verified: Proxmox auth lives in `Authorization: PVEAPIToken=...` header (`client.go:58, 113, 138, 168, 202, 237`), NOT URL. `slog.Debug("proxmox HTTP", "url", req.URL.String(), ...)` cannot leak token. Audit phrasing already cautious. |
| N3 | confirmed | `runtime.go:504`: `tmp.Close()` ignored. Harmless given current `config.Save` truncates; latent bug if Save semantics change. |
| N4 | confirmed | `realtime.go:174-175`: local `url` includes `?apikey=...`; `slog.Debug` uses `c.realtimeURL` (without key). Currently safe; rename to `dialURL` to harden against refactor. |
| N5 | confirmed | `dispatcher.go:110-116`: full map walk per `Dispatch`. O(n²) worst-case under flood. Fine for homelab. |
| N6 | confirmed | `read_commands.go:65-82`: `result != nil` conditionally added. iOS-side decoder behavior unverified from agent side. |
| N7 | needs more context | `actions.go:262`: `^[a-zA-Z][a-zA-Z0-9_-]{1,39}$`. Cannot verify against live PVE from review. Audit's recommendation (test on live PVE) stands. |

### Missed findings

#### M1 — systemd unit file ships without `RestartPreventExitStatus=78`
- File: `scripts/proxmoxvue-agent.service:10`
- Severity: critical (compounds C1)
- Issue: caveman audit said systemd "excludes 78" but file no exclude. `install.sh` embed exclude inline at line 108, but separate `.service` file in `scripts/` no have it. Operator who `cp scripts/proxmoxvue-agent.service /etc/systemd/system/` get restart-loop on ErrRefreshRevoked exit-78 instead of dead-stop. With C1 race triggering: agent crash-loop hammering Supabase auth endpoint, possibly triggering Supabase rate-limit on whole project. **Worse than C1 audit described for cp-deployed agents.**
- Evidence: `grep RestartPreventExitStatus scripts/*` returns only `install.sh:108`. `scripts/proxmoxvue-agent.service` reads fully — has `Restart=on-failure`, `RestartSec=5`, but no `RestartPreventExitStatus`.

#### M2 — `verify_tls` defaults to false (insecure)
- File: `internal/config/config.go:221`, `internal/proxmox/client.go:53`
- Severity: important
- Issue: `VerifyTLS bool` zero-value = false. Fresh `--register` without operator setting `verify_tls: true` runs `InsecureSkipVerify: true`. Interactive prompt at `main.go:359` defaults to "N" (insecure). Audit task explicitly called out "TLS verification toggle default (must be ON; opt-out only for self-signed)" — exactly this miss. MITM on Proxmox API token possible.
- Evidence: `config.go:221`: `VerifyTLS bool yaml:"verify_tls"` no default. `client.go:53`: `InsecureSkipVerify: !cfg.VerifyTLS`. `EnsureDefaults` at `config.go:433` does not touch `Proxmox.VerifyTLS`.

#### M3 — No runtime file-mode enforcement on config.yml
- File: `internal/runtime/runtime.go:50-56`, `internal/config/config.go:599-609`
- Severity: nice
- Issue: `config.Load` does `os.ReadFile` no mode check. `runtime.go:54` does `os.Stat` only for mtime/size logging. Daemon happily starts with `chmod 0644 config.yml` exposing refresh_token + private_key to all local users. `install.sh:93` sets `/etc/proxmoxvue-agent` dir to 0700 but config.yml itself not enforced at start.
- Evidence: `grep "Mode\|0600" internal/config internal/runtime`: file-write uses 0o600 but no read-side enforcement.

#### M4 — `enroll/enroll.go:44` HTTP request lacks context
- File: `internal/enroll/enroll.go:44`
- Severity: nice
- Issue: `http.NewRequest` not `NewRequestWithContext`. `--register` flow has 30s `httpClient.Timeout` but cannot be cancelled by SIGINT mid-call. Operator hits Ctrl-C during enroll, process hangs up to 30s. Cosmetic only on a CLI register flow.
- Evidence: `enroll.go:44`: `req, err := http.NewRequest("POST", endpoint, ...)`. All other HTTP sites in repo use `NewRequestWithContext`.

### Net result

- Confirmed critical: 2 (C1 + C2)
- Confirmed important: 6 (I1, I2, I3, I4, I5, I6)
- Confirmed nice: 6 (N1, N2, N3, N4, N5, N6) + 1 needs-context (N7)
- New (M*): 4 (M1 critical, M2 important, M3 nice, M4 nice)
- False positives removed: 0
