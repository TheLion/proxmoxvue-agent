// Package runtime drives the long-running agent process: auth loop,
// Proxmox poll, Supabase push, graceful shutdown.
package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/agenthttp"
	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
	"github.com/TheLion/proxmoxvue-agent/internal/commands"
	"github.com/TheLion/proxmoxvue-agent/internal/config"
	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
	"github.com/TheLion/proxmoxvue-agent/internal/keysync"
	"github.com/TheLion/proxmoxvue-agent/internal/proxmox"
	"github.com/TheLion/proxmoxvue-agent/internal/remoteconfig"
	"github.com/TheLion/proxmoxvue-agent/internal/supabase"
	"github.com/TheLion/proxmoxvue-agent/internal/webhook"
	"golang.org/x/sync/semaphore"
)

const defaultPollInterval = 30 * time.Second

// tasksWatchInterval is the cadence of the vzdump backup-failure poll.
// It runs on its own ticker, separate from the snapshot push loop.
const tasksWatchInterval = 60 * time.Second

// catchUpInterval is how often the command catch-ups re-query on their
// own, independent of a Realtime rejoin. Commands carry a 30s TTL, so a
// row picked up this late is usually already expired — the point is not
// to execute it but to stop a silently dead subscription from going
// unnoticed indefinitely, and to keep /health's last_refresh honest.
const catchUpInterval = 5 * time.Minute

// maxConcurrentCommands gates concurrent handleCommand / handleReadCommand
// invocations across both realtime + catch-up paths. Without this cap a
// catch-up of 200 queued commands spawns 200 simultaneous Proxmox
// connections and triggers 429s (I6). 8 is conservative for a homelab
// host; tune later if needed.
const maxConcurrentCommands = 8

// commandSlots is the package-level semaphore enforcing maxConcurrentCommands.
var commandSlots = semaphore.NewWeighted(maxConcurrentCommands)

// Start runs until ctx is cancelled. Returns ErrRefreshRevoked if the
// Supabase session was revoked, so the caller can exit with a distinct
// code and systemd's restart policy doesn't hammer a dead session.
//
// `version` is logged at startup so a journalctl grep immediately
// reveals which build is running (injected via ldflags in release
// builds). `rc` is the remote-config snapshot taken at boot; Start
// uses it for the Supabase URL/key. A new value picked up by the
// background RefreshLoop only takes effect on the next restart.
func Start(ctx context.Context, configPath, version string, rc remoteconfig.Config) error {
	// Child context so an internal subsystem (the opt-in HTTP server)
	// can tear the whole agent down on a fatal error, not just the
	// caller's signal handler.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if info, statErr := os.Stat(configPath); statErr == nil {
		slog.Debug("config loaded", "path", configPath, "mtime", info.ModTime().UTC().Format(time.RFC3339), "size", info.Size())
		// Mode-check (M3): config.yml contains refresh_token + private_key.
		// Group/world-readable means any local user can exfiltrate them.
		// WARN rather than refuse so existing operators are nudged, not blocked.
		mode := info.Mode().Perm()
		if mode&0o077 != 0 {
			slog.Warn("INSECURE: config.yml is world/group-readable — run `chmod 0600` to protect refresh_token and HPKE private_key",
				"path", configPath, "mode", fmt.Sprintf("%04o", mode))
		}
	}
	mode, err := validateConfig(cfg)
	if err != nil {
		return fmt.Errorf("config invalid: %w", err)
	}

	// Heartbeat file lives next to config.yml. The agent touches it on
	// every poll attempt so a Docker HEALTHCHECK (or any external
	// monitor) can distinguish "loop alive" from "process up but loop
	// frozen" without depending on a particular log level.
	heartbeatPath := filepath.Join(filepath.Dir(configPath), ".last-poll")

	// Live state behind the /health endpoint (#1635). Updated by the
	// poll/push loop, the catch-up paths, and (via sb.SetState) the
	// realtime subscriptions.
	state := agentstate.New(version)

	pve := proxmox.New(proxmox.Config{
		APIURL:         cfg.Proxmox.APIURL,
		APITokenID:     cfg.Proxmox.APITokenID,
		APITokenSecret: cfg.Proxmox.APITokenSecret,
		VerifyTLS:      cfg.Proxmox.VerifyTLS,
	})
	if !cfg.Proxmox.VerifyTLS {
		slog.Warn("INSECURE: Proxmox TLS verification disabled — API token vulnerable to man-in-the-middle. Set `proxmox.verify_tls: true` in config.yml once Proxmox has a trusted cert (Let's Encrypt or your CA). Self-signed certs require manually trusting the CA on this host.",
			"config_path", configPath)
	}

	// Webhook event-detection (#1512). Wired only when at least one
	// destination is configured: no Differ, no tasks-watcher ticker,
	// no dispatch overhead for users who do not use the feature. When
	// these are nil the poll loop skips event-detection entirely.
	var differ *eventdetect.Differ
	var webhookDispatcher *webhook.Dispatcher
	if len(cfg.Webhooks) > 0 {
		differ = eventdetect.NewDiffer()
		webhookDispatcher = webhook.New(cfg.Webhooks, version)
		// Drain in-flight webhook deliveries on shutdown. Shoutrrr
		// senders are synchronous and not ctx-aware; a stuck
		// Slack/Teams TCP-connect could hold systemd's kill-window
		// past the deadline. 5s hard cap beats either dropping
		// deliveries silently or hanging forever (I4).
		defer func() {
			drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer drainCancel()
			done := make(chan struct{})
			go func() {
				defer RecoverGoroutine("webhook-drain")
				webhookDispatcher.Wait()
				close(done)
			}()
			select {
			case <-done:
				slog.Info("webhook dispatcher drained")
			case <-drainCtx.Done():
				slog.Warn("webhook dispatcher drain timeout — dropping in-flight deliveries")
			}
		}()
	}

	// Fail fast on bad Proxmox creds before we start polling. This
	// check runs in every mode.
	if _, err := pve.Version(ctx); err != nil {
		return fmt.Errorf("proxmox version check: %w", err)
	}

	// Supabase is skipped entirely in stand-alone mode (#1512): the
	// agent then talks only to Proxmox and the configured webhook
	// targets, never to the Cloud backend.
	var sb *supabase.Client
	if mode != config.ModeStandalone {
		sb, err = supabase.New(rc.SupabaseBaseURL, rc.SupabasePublishableKey, rc.SupabaseRealtimeURL, cfg.Supabase.RefreshToken, persistRefreshTo(configPath))
		if err != nil {
			return fmt.Errorf("build supabase client: %w", err)
		}
		// Wire realtime channel-state tracking before any subscription.
		sb.SetState(state)
		if err := sb.Ping(ctx); err != nil {
			return fmt.Errorf("supabase initial auth: %w", err)
		}
	}
	slog.Info("agent started", "mode", mode.String(), "version", version, "cluster_id", cfg.Supabase.ClusterID, "proxmox", cfg.Proxmox.APIURL)

	// vzdump backup-failure watcher on its own 60s ticker. Started only
	// when webhooks are configured; shares the dispatcher with the
	// snapshot-loop differ.
	if webhookDispatcher != nil {
		go func() {
			defer RecoverGoroutine("tasks-watcher")
			runTasksWatcher(ctx, eventdetect.NewTasksWatcher(pve), webhookDispatcher)
		}()
	}

	interval := defaultPollInterval
	if cfg.Agent.PollIntervalSeconds > 0 {
		interval = time.Duration(cfg.Agent.PollIntervalSeconds) * time.Second
	}

	// The Supabase-coupled pipelines below (keypair auto-heal, command
	// dispatch, read-RPC) are skipped in stand-alone mode (#1512).
	if mode != config.ModeStandalone {
		if err := startSupabasePipelines(ctx, cfg, configPath, pve, sb, heartbeatPath, state); err != nil {
			return err
		}
	}

	// HTTP observability server (#1635). Opt-in; runs in every mode so
	// stand-alone deploys get /health and /logs too. A fatal server
	// error (e.g. the bind address is already in use) cancels ctx and
	// tears the agent down. The operator explicitly enabled it, so a
	// silent degrade would hide a real misconfiguration.
	if cfg.Agent.HTTP.Enabled {
		srv := agenthttp.New(cfg.Agent.HTTP, state, agenthttp.LogReadConfig{
			FilePath: cfg.Agent.EffectiveLogRotation().FilePath,
		}, interval, mode != config.ModeStandalone)
		go func() {
			defer RecoverGoroutine("agenthttp-server")
			if err := srv.Run(ctx); err != nil {
				slog.Error("agent http server stopped", "err", err)
				cancel()
			}
		}()
	}

	// First push happens immediately so the cluster has a snapshot
	// right after boot without waiting a full tick.
	pushOnce(ctx, pve, sb, cfg.Supabase.ClusterID, heartbeatPath, differ, webhookDispatcher, state)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("agent stopping", "reason", ctx.Err())
			return nil
		case <-ticker.C:
			if err := pushOnce(ctx, pve, sb, cfg.Supabase.ClusterID, heartbeatPath, differ, webhookDispatcher, state); err != nil {
				if errors.Is(err, supabase.ErrRefreshRevoked) {
					return err
				}
			}
		}
	}
}

// startSupabasePipelines runs the Cloud-coupled background work: HPKE
// keypair auto-heal, the command-dispatch subscription, and the
// read-RPC subscription. It is never called in stand-alone mode. A
// setup error is fatal: same contract as before this code was
// extracted from Start, the caller propagates it and the agent exits.
func startSupabasePipelines(ctx context.Context, cfg config.File, configPath string, pve *proxmox.Client, sb *supabase.Client, heartbeatPath string, state *agentstate.State) error {
	// === HPKE keypair auto-heal ===
	// Pre-#1476 installs (and any config that lost its private_key) need
	// a keypair before the dispatcher can decrypt LXC create-passwords.
	// Auto-heal: generate locally, persist, upload the matching public
	// key. Same effect as `--rotate-key`, just driven by an empty
	// private_key field instead of an explicit user request.
	privateKeyB64, generated, ksErr := keysync.EnsurePrivateKey(&cfg, configPath)
	if ksErr != nil {
		return fmt.Errorf("ensure private key: %w", ksErr)
	}
	if generated {
		slog.Info("private_key was missing; generated new keypair, uploading public key")
		if upErr := keysync.UploadPublicKey(ctx, sb, cfg.Supabase.ClusterID, privateKeyB64); upErr != nil {
			// Best-effort: agent keeps running, but iOS LXC creates will
			// fail until the public key is uploaded. Retry happens at
			// next restart since the upload is idempotent.
			slog.Warn("failed to upload public key after auto-heal", "error", upErr.Error())
		} else {
			slog.Info("public key uploaded; LXC create-passwords can now be decrypted")
		}
	}

	// === Command pipeline (alongside the status-push ticker). ===
	dispatcher := commands.New(pve, sb)
	privBytes, decodeErr := base64.StdEncoding.DecodeString(privateKeyB64)
	if decodeErr != nil {
		return fmt.Errorf("decode supabase.private_key: %w", decodeErr)
	}
	dispatcher.PrivateKey = privBytes

	// onConnected callbacks: after every successful Realtime (re)join,
	// catch up on rows that piled up while the WS was down. INSERTs
	// that fired during a WS gap are NOT replayed by Realtime; only
	// NEW inserts after join are. Without catch-up, missed events stay
	// `pending` forever.
	cmdCatchUp := func(cbCtx context.Context) {
		rows, err := sb.PendingCommands(cbCtx, cfg.Supabase.ClusterID)
		if err != nil {
			slog.Warn("commands catch-up query failed", "err", err)
			return
		}
		state.RecordRefresh("commands")
		if len(rows) == 0 {
			return
		}
		slog.Info("commands catch-up", "rows", len(rows))
		for _, cmd := range rows {
			cmdCopy := cmd
			if err := commandSlots.Acquire(cbCtx, 1); err != nil {
				return // ctx cancelled during shutdown
			}
			go func() {
				defer commandSlots.Release(1)
				defer RecoverGoroutine("handleCommand-catchup")
				handleCommand(cbCtx, dispatcher, pve, sb, cfg.Supabase.ClusterID, heartbeatPath, cmdCopy, state)
			}()
		}
	}
	cmdCh, err := sb.SubscribeCommands(ctx, cfg.Supabase.ClusterID, cmdCatchUp)
	if err != nil {
		return fmt.Errorf("subscribe commands: %w", err)
	}
	go func() {
		defer RecoverGoroutine("cmd-channel-loop")
		for cmd := range cmdCh {
			cmdCopy := cmd
			if err := commandSlots.Acquire(ctx, 1); err != nil {
				return // ctx cancelled during shutdown
			}
			go func() {
				defer commandSlots.Release(1)
				defer RecoverGoroutine("handleCommand")
				handleCommand(ctx, dispatcher, pve, sb, cfg.Supabase.ClusterID, heartbeatPath, cmdCopy, state)
			}()
		}
	}()

	// === Read-RPC pipeline (cluster overview/details on-demand). ===
	readDispatcher := commands.NewReadDispatcher(pve, sb)
	readCatchUp := func(cbCtx context.Context) {
		rows, err := sb.PendingReadCommands(cbCtx, cfg.Supabase.ClusterID)
		if err != nil {
			slog.Warn("read_commands catch-up query failed", "err", err)
			return
		}
		state.RecordRefresh("read_commands")
		if len(rows) == 0 {
			return
		}
		slog.Info("read_commands catch-up", "rows", len(rows))
		for _, cmd := range rows {
			cmdCopy := cmd
			if err := commandSlots.Acquire(cbCtx, 1); err != nil {
				return
			}
			go func() {
				defer commandSlots.Release(1)
				defer RecoverGoroutine("handleReadCommand-catchup")
				handleReadCommand(cbCtx, readDispatcher, cmdCopy)
			}()
		}
	}
	readCh, err := sb.SubscribeReadCommands(ctx, cfg.Supabase.ClusterID, readCatchUp)
	if err != nil {
		return fmt.Errorf("subscribe read_commands: %w", err)
	}

	// Second caller for both catch-ups, on a timer. They were wired to
	// the Realtime onConnected callback alone, which assumes a dead
	// subscription announces itself as a disconnect. It does not always:
	// on 26 August 2026, after the backend was paused and resumed, both
	// channels reported `joined` and kept answering heartbeats
	// (sent=276 acked=275) while no INSERT ever arrived again. A command
	// created in that window sat `pending` until the agent was
	// restarted, because without a rejoin nothing ever re-queried.
	//
	// Polling every catchUpInterval bounds that to minutes instead of
	// forever. It is a safety net, not the mechanism: Realtime still
	// carries every normal command, and a query returning zero rows is
	// cheap. It also keeps `last_refresh_per_table` in /health moving,
	// which is what made the stall visible in the first place.
	go func() {
		defer RecoverGoroutine("catchup-ticker")
		ticker := time.NewTicker(catchUpInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cmdCatchUp(ctx)
				readCatchUp(ctx)
			}
		}
	}()
	go func() {
		defer RecoverGoroutine("read-channel-loop")
		for cmd := range readCh {
			cmdCopy := cmd
			if err := commandSlots.Acquire(ctx, 1); err != nil {
				return
			}
			go func() {
				defer commandSlots.Release(1)
				defer RecoverGoroutine("handleReadCommand")
				handleReadCommand(ctx, readDispatcher, cmdCopy)
			}()
		}
	}()

	return nil
}

func handleCommand(ctx context.Context, d *commands.Dispatcher, pve *proxmox.Client, sb *supabase.Client, clusterID, heartbeatPath string, cmd supabase.Command, state *agentstate.State) {
	if err := d.Handle(ctx, cmd); err != nil {
		slog.Error("command handle failed", "id", cmd.ID, "err", err)
		return
	}
	// /cluster/resources is eventually consistent; empirically 1–7 s
	// behind task completion. A direct push after CompleteCommand
	// therefore typically still carries the old state. Actively wait
	// until Proxmox' aggregate cache reflects the new state, then push.
	// On timeout we push anyway (UX degradation to the routine 30 s
	// tick, no correctness issue).
	waitForClusterStateMatch(ctx, pve, cmd)
	// nil differ/dispatcher: event-detection runs only from the main
	// poll loop. The Differ is not goroutine-safe, and this push is for
	// a user-initiated action that must not surface as a crash event.
	if err := pushOnce(ctx, pve, sb, clusterID, heartbeatPath, nil, nil, state); err != nil {
		slog.Warn("post-action snapshot push failed", "id", cmd.ID, "err", err)
	}
}

// runTasksWatcher polls vzdump task results on tasksWatchInterval and
// dispatches any backup.failed events. The first poll establishes the
// baseline and emits nothing. Exits on ctx cancellation.
func runTasksWatcher(ctx context.Context, tw *eventdetect.TasksWatcher, dispatcher *webhook.Dispatcher) {
	dispatchTasks := func() {
		events, err := tw.Poll(ctx)
		if err != nil {
			slog.Warn("tasks-watcher poll failed", "err", err)
			return
		}
		for _, ev := range events {
			dispatcher.Dispatch(ctx, ev)
		}
	}
	dispatchTasks() // baseline poll

	ticker := time.NewTicker(tasksWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			dispatchTasks()
		}
	}
}

// waitForClusterStateMatch polls /cluster/resources until the target
// guest is in the expected status or the per-kind timeout elapses.
// No-op for commands with an unknown kind or an unparseable payload.
func waitForClusterStateMatch(ctx context.Context, pve *proxmox.Client, cmd supabase.Command) {
	expected, timeout, ok := commands.ExpectedStateFor(cmd.Kind)
	if !ok {
		return
	}
	ref, ok := commands.ParseGuestRef(cmd)
	if !ok {
		return
	}

	deadline := time.Now().Add(timeout)
	pollInterval := 500 * time.Millisecond
	for time.Now().Before(deadline) {
		resources, err := pve.ClusterResources(ctx)
		if err == nil && hasGuestState(resources, ref.VMID, expected) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
	slog.Info("post-action state-match timeout; pushing current state", "id", cmd.ID, "vmid", ref.VMID, "expected", expected)
}

// hasGuestState parses the raw /cluster/resources payload and checks
// whether the guest with `vmid` is in the `expected` status. The
// payload array contains nodes/qemu/lxc/storage/network entries with
// variable fields; a minimal `[{vmid, status}]` decode is enough.
func hasGuestState(resources json.RawMessage, vmid int, expected string) bool {
	var entries []struct {
		VMID   int    `json:"vmid"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(resources, &entries); err != nil {
		return false
	}
	for _, e := range entries {
		if e.VMID == vmid && e.Status == expected {
			return true
		}
	}
	return false
}

func handleReadCommand(ctx context.Context, d *commands.ReadDispatcher, cmd supabase.ReadCommand) {
	if err := d.Handle(ctx, cmd); err != nil {
		slog.Error("read_command handle failed", "id", cmd.ID, "err", err)
	}
}

func pushOnce(ctx context.Context, pve *proxmox.Client, sb *supabase.Client, clusterID, heartbeatPath string, differ *eventdetect.Differ, dispatcher *webhook.Dispatcher, state *agentstate.State) error {
	touchHeartbeat(heartbeatPath)
	fetchStart := time.Now()
	resources, err := pve.ClusterResources(ctx)
	if err != nil {
		slog.Error("poll proxmox failed", "err", err)
		return err
	}
	state.RecordProxmoxCall()
	fetchDuration := time.Since(fetchStart)
	nodes, qemu, lxc, storage := countSnapshotEntries(resources)
	slog.Debug("snapshot fetch",
		"bytes", len(resources),
		"nodes", nodes, "qemu", qemu, "lxc", lxc, "storage", storage,
		"duration_ms", fetchDuration.Milliseconds())

	// Webhook event-detection (#1512). differ/dispatcher are nil when
	// no webhooks are configured or when called from handleCommand.
	// Diff failure is logged and ignored; it must never block the
	// snapshot push. NB: a stop done outside the app (PVE web UI /
	// CLI) surfaces as vm.stopped; v1 cannot tell that from a crash
	// (see eventdetect/differ.go).
	if differ != nil && dispatcher != nil {
		if events, derr := differ.Diff(resources); derr != nil {
			slog.Warn("event-diff failed", "err", derr)
		} else {
			for _, ev := range events {
				dispatcher.Dispatch(ctx, ev)
			}
		}
	}

	// sb is nil in stand-alone mode (#1512): no Cloud account, so the
	// snapshot is detected-on for webhooks above but never pushed.
	if sb == nil {
		return nil
	}
	if err := sb.PushSnapshot(ctx, clusterID, resources); err != nil {
		slog.Error("push snapshot failed", "err", err)
		return err
	}
	state.RecordSupabasePush()
	// DEBUG: routine 30s pushes would otherwise drown out the
	// read_command lines you actually want to see while debugging.
	// Push failures stay at ERROR.
	slog.Debug("snapshot pushed", "bytes", len(resources))
	return nil
}

// touchHeartbeat updates the mtime of the heartbeat file so external
// monitors (Docker HEALTHCHECK, Uptime Kuma probe) can detect a
// frozen poll loop. Best-effort: write failure is logged at Debug and
// otherwise ignored. A wedged filesystem will manifest as `unhealthy`
// after a few intervals, which is the desired signal.
func touchHeartbeat(path string) {
	if path == "" {
		return
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		slog.Debug("heartbeat touch failed", "path", path, "err", err)
	}
}

// countSnapshotEntries returns the count of node / qemu / lxc / storage
// entries in a /cluster/resources payload. Failure to parse returns
// zeroes; the DEBUG line is best-effort observability and must never
// affect the push path.
func countSnapshotEntries(resources []byte) (nodes, qemu, lxc, storage int) {
	var entries []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(resources, &entries); err != nil {
		return
	}
	for _, e := range entries {
		switch e.Type {
		case "node":
			nodes++
		case "qemu":
			qemu++
		case "lxc":
			lxc++
		case "storage":
			storage++
		}
	}
	return
}

// validateConfig checks the loaded config and returns the operating
// mode. ValidateMode replaces the old hard Supabase-presence gate: a
// config with only proxmox: + webhooks: is valid (#1512, stand-alone
// mode). Proxmox credentials are required in every mode.
func validateConfig(cfg config.File) (config.Mode, error) {
	mode, err := cfg.ValidateMode()
	if err != nil {
		return 0, err
	}
	if err := cfg.ValidateWebhooks(); err != nil {
		return 0, err
	}
	if err := cfg.Agent.ValidateHTTP(); err != nil {
		return 0, err
	}
	pvCfg := proxmox.Config{
		APIURL:         cfg.Proxmox.APIURL,
		APITokenID:     cfg.Proxmox.APITokenID,
		APITokenSecret: cfg.Proxmox.APITokenSecret,
	}
	if err := pvCfg.Valid(); err != nil {
		return 0, err
	}
	return mode, nil
}

// persistRefreshTo returns a PersistRefreshFunc that updates the
// supabase.refresh_token field in the on-disk config. config.Save is
// itself atomic (temp + fsync + rename, see C2), so this is a thin
// wrapper: reload, mutate, save.
func persistRefreshTo(path string) supabase.PersistRefreshFunc {
	return func(newToken string) error {
		current, err := config.Load(path)
		if err != nil {
			return fmt.Errorf("reload config: %w", err)
		}
		current.Supabase.RefreshToken = newToken
		if err := config.Save(path, current); err != nil {
			return fmt.Errorf("save refresh token: %w", err)
		}
		return nil
	}
}
