package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// TestSupabaseConfigStringRedactsToken guards against accidentally reintroducing
// plain-token rendering in logs via %+v formatting.
func TestSupabaseConfigStringRedactsToken(t *testing.T) {
	cfg := SupabaseConfig{
		ClusterID:    "cluster-uuid",
		RefreshToken: "super-secret-token-xyz",
	}
	rendered := fmt.Sprintf("%+v", cfg)
	if strings.Contains(rendered, "super-secret-token-xyz") {
		t.Fatalf("refresh_token leaked in Stringer: %s", rendered)
	}
	if !strings.Contains(rendered, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker, got: %s", rendered)
	}
}

func TestProxmoxConfigStringRedactsSecret(t *testing.T) {
	cfg := ProxmoxConfig{
		APIURL:         "https://pve.local:8006",
		APITokenID:     "token-id",
		APITokenSecret: "super-secret-api-token",
	}
	rendered := fmt.Sprintf("%+v", cfg)
	if strings.Contains(rendered, "super-secret-api-token") {
		t.Fatalf("api_token_secret leaked in Stringer: %s", rendered)
	}
}

func TestUnsetTokenShowsUnset(t *testing.T) {
	cfg := SupabaseConfig{ClusterID: "abc"}
	rendered := cfg.String()
	if !strings.Contains(rendered, "<unset>") {
		t.Fatalf("expected <unset> marker for empty token, got: %s", rendered)
	}
}

// TestLoad_IgnoresLegacyFields verifies that a config.yml left over from
// an older agent (with base_url / project_ref) loads cleanly: yaml.v3
// silently discards unknown fields, so an in-place upgrade just leaves
// the legacy keys on disk until the next --register rewrites the file.
func TestLoad_IgnoresLegacyFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	legacy := []byte(`supabase:
  base_url: https://abc.supabase.co
  project_ref: abc
  cluster_id: uuid
  refresh_token: x
`)
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("legacy config rejected: %v", err)
	}
	if got.Supabase.ClusterID != "uuid" || got.Supabase.RefreshToken != "x" {
		t.Errorf("expected fields not preserved: %+v", got.Supabase)
	}
}

func TestEffectiveLogRotation_DefaultsApplied(t *testing.T) {
	r := AgentConfig{}.EffectiveLogRotation()
	if r.FilePath != DefaultLogFilePath {
		t.Errorf("FilePath=%q want %q", r.FilePath, DefaultLogFilePath)
	}
	if r.MaxSizeMB != 10 || r.MaxBackups != 5 || r.MaxAgeDays != 30 {
		t.Errorf("defaults wrong: %+v", r)
	}
}

func TestEffectiveLogRotation_UserValuesPreserved(t *testing.T) {
	r := AgentConfig{
		LogFilePath:   "/tmp/custom.log",
		LogMaxSizeMB:  25,
		LogMaxBackups: 2,
		LogMaxAgeDays: 7,
	}.EffectiveLogRotation()
	if r.FilePath != "/tmp/custom.log" || r.MaxSizeMB != 25 || r.MaxBackups != 2 || r.MaxAgeDays != 7 {
		t.Errorf("user values not preserved: %+v", r)
	}
}

func TestValidateLogging_NegativesRejected(t *testing.T) {
	cases := []AgentConfig{
		{LogMaxSizeMB: -1},
		{LogMaxBackups: -1},
		{LogMaxAgeDays: -1},
	}
	for _, c := range cases {
		if err := c.ValidateLogging(); err == nil {
			t.Errorf("expected error for %+v", c)
		}
	}
}

func TestValidateLogging_ZeroIsValid(t *testing.T) {
	if err := (AgentConfig{}).ValidateLogging(); err != nil {
		t.Errorf("zero values should be valid (fall back to defaults), got %v", err)
	}
}

func TestEnsureDefaults(t *testing.T) {
	cfg := File{}
	changed := EnsureDefaults(&cfg)
	if !changed {
		t.Fatal("expected changed=true on empty config")
	}
	if cfg.Agent.PollIntervalSeconds != DefaultPollIntervalSeconds {
		t.Errorf("PollIntervalSeconds=%d", cfg.Agent.PollIntervalSeconds)
	}
	if cfg.Agent.LogLevel != DefaultLogLevel {
		t.Errorf("LogLevel=%q", cfg.Agent.LogLevel)
	}
	if cfg.Agent.LogFilePath != DefaultLogFilePath {
		t.Errorf("LogFilePath=%q", cfg.Agent.LogFilePath)
	}
	if cfg.Agent.LogMaxSizeMB != DefaultLogMaxSizeMB ||
		cfg.Agent.LogMaxBackups != DefaultLogMaxBackups ||
		cfg.Agent.LogMaxAgeDays != DefaultLogMaxAgeDays {
		t.Errorf("defaults not applied: %+v", cfg.Agent)
	}

	// A second call against an already-filled config must be idempotent.
	if EnsureDefaults(&cfg) {
		t.Error("expected changed=false on fully populated config")
	}
}

func TestSaveLoadRoundtrip_PreservesLoggingFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")

	cfg := File{
		Supabase: SupabaseConfig{ClusterID: "uuid", RefreshToken: "x"},
		Agent: AgentConfig{
			LogLevel:      "debug",
			LogFilePath:   "/tmp/x.log",
			LogMaxSizeMB:  20,
			LogMaxBackups: 3,
			LogMaxAgeDays: 14,
		},
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent != cfg.Agent {
		t.Errorf("roundtrip mismatch: got %+v, want %+v", got.Agent, cfg.Agent)
	}
}

func TestSave_WritesInlineComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	cfg := File{
		Supabase: SupabaseConfig{ClusterID: "uuid", RefreshToken: "x"},
	}
	EnsureDefaults(&cfg)
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := readFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Top-of-file header.
	if !strings.Contains(data, "proxmoxvue-agent config") {
		t.Errorf("expected file header, got:\n%s", data)
	}

	// Each documented key should have its inline comment immediately above
	// the key itself (yaml.v3 puts HeadComments on the line above).
	checks := []struct {
		commentFragment string
		key             string
	}{
		{"Cluster UUID issued by the backend", "cluster_id:"},
		{"Long-lived refresh token", "refresh_token:"},
		{"Tick frequency for the snapshot push loop", "poll_interval_seconds:"},
		{"Legacy single log level", "log_level:"},
		{"Verbosity for docker logs", "log_level_stderr:"},
		{"Verbosity for the rotated log file", "log_level_file:"},
		{"Plain-text log file", "log_file_path:"},
		{"Rotate the active file", "log_max_size_mb:"},
		{"FIFO, oldest deleted first", "log_max_backups:"},
		{"Delete rotated files older", "log_max_age_days:"},
		{"Opt-in HTTP observability server", "http:"},
		{"Set true to start the HTTP server", "enabled:"},
		{"Listen address host:port", "bind:"},
		{"Generate with: openssl rand", "bearer_token:"},
	}
	for _, c := range checks {
		idx := strings.Index(data, c.commentFragment)
		if idx == -1 {
			t.Errorf("missing comment fragment %q in:\n%s", c.commentFragment, data)
			continue
		}
		rest := data[idx:]
		keyIdx := strings.Index(rest, c.key)
		if keyIdx == -1 {
			t.Errorf("key %q not found after comment %q", c.key, c.commentFragment)
			continue
		}
		// Between comment and key, no other yaml key should appear.
		between := rest[:keyIdx]
		if strings.Count(between, "\n") > 2 {
			t.Errorf("comment %q is not directly above key %q (gap=%q)",
				c.commentFragment, c.key, between)
		}
	}
}

// --- Webhook config validation (#1512) ---

// Verified parseable against shoutrrr v0.8.0 via shoutrrr.CreateSender —
// see the example URLs in pkg/services/*/...test.go of that release.
const (
	validSlackURL    = "slack://hook:AAAAAAAAA-BBBBBBBBB-123456789123456789123456@webhook"
	validTeamsURL    = "teams://11111111-4444-4444-8444-cccccccccccc@22222222-4444-4444-8444-cccccccccccc/33333333012222222222333333333344/44444444-4444-4444-8444-cccccccccccc"
	validPushoverURL = "pushover://shoutrrr:apptokenapptokenapptokenappt0@usertokenusertokenusertokenusr0"
	validNtfyURL     = "ntfy://ntfy.sh/proxmox-test"
	validOpsgenieURL = "opsgenie://api.opsgenie.com/eb243592-faa2-4ba2-a551q-1afdf565c889"
)

func TestWebhookConfig_AcceptsHTTPSGeneric(t *testing.T) {
	w := Webhook{URL: "https://apprise.local/notify/proxmox", Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("https generic URL rejected: %v", err)
	}
}

func TestWebhookConfig_AcceptsHTTPOnLocalhost(t *testing.T) {
	for _, u := range []string{
		"http://localhost:8000/notify",
		"http://127.0.0.1/notify",
		"http://192.168.1.50:8080/notify",
	} {
		w := Webhook{URL: u, Events: []string{"node.offline"}}
		if err := w.Valid(); err != nil {
			t.Errorf("plaintext http on local host %q rejected: %v", u, err)
		}
	}
}

func TestWebhookConfig_RejectsHTTPOnPublicHost(t *testing.T) {
	w := Webhook{URL: "http://example.com/notify", Events: []string{"node.offline"}}
	if err := w.Valid(); err == nil {
		t.Fatal("expected plaintext http:// on a public host to be rejected")
	}
}

func TestWebhookConfig_AcceptsValidShoutrrrURL_Slack(t *testing.T) {
	w := Webhook{URL: validSlackURL, Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("valid slack URL rejected: %v", err)
	}
}

func TestWebhookConfig_AcceptsValidShoutrrrURL_Teams(t *testing.T) {
	w := Webhook{URL: validTeamsURL, Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("valid teams URL rejected: %v", err)
	}
}

func TestWebhookConfig_AcceptsValidShoutrrrURL_Pushover(t *testing.T) {
	w := Webhook{URL: validPushoverURL, Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("valid pushover URL rejected: %v", err)
	}
}

func TestWebhookConfig_AcceptsValidShoutrrrURL_Ntfy(t *testing.T) {
	w := Webhook{URL: validNtfyURL, Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("valid ntfy URL rejected: %v", err)
	}
}

func TestWebhookConfig_AcceptsValidShoutrrrURL_Opsgenie(t *testing.T) {
	w := Webhook{URL: validOpsgenieURL, Events: []string{"node.offline"}}
	if err := w.Valid(); err != nil {
		t.Fatalf("valid opsgenie URL rejected: %v", err)
	}
}

func TestWebhookConfig_RejectsInvalidShoutrrrURL(t *testing.T) {
	for _, u := range []string{
		"slack://invalid",         // known scheme, malformed token
		"notarealscheme://target", // unknown scheme
		"justastring",             // no scheme at all
	} {
		w := Webhook{URL: u, Events: []string{"node.offline"}}
		if err := w.Valid(); err == nil {
			t.Errorf("expected %q to be rejected", u)
		}
	}
}

func TestWebhookConfig_RejectsEmptyEvents(t *testing.T) {
	w := Webhook{URL: validSlackURL, Events: nil}
	if err := w.Valid(); err == nil {
		t.Fatal("expected empty events list to be rejected")
	}
}

func TestWebhookConfig_RejectsUnknownEventName(t *testing.T) {
	w := Webhook{URL: validSlackURL, Events: []string{"node.offline", "disk.full"}}
	if err := w.Valid(); err == nil {
		t.Fatal("expected unknown event name to be rejected")
	}
}

func TestWebhookConfig_StringMasksSecretsButShowsSchemeAndHost(t *testing.T) {
	w := Webhook{
		URL:    "slack://hook:SUPER-SECRET-TOKEN-VALUE@webhook",
		Events: []string{"node.offline"},
	}
	rendered := w.String()
	if strings.Contains(rendered, "SUPER-SECRET-TOKEN-VALUE") {
		t.Fatalf("webhook URL secret leaked in String(): %s", rendered)
	}
	if !strings.Contains(rendered, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker, got: %s", rendered)
	}
	if !strings.Contains(rendered, "slack://") || !strings.Contains(rendered, "webhook") {
		t.Fatalf("expected scheme and host to survive redaction, got: %s", rendered)
	}
}

// --- Operating-mode derivation (#1512, stand-alone mode) ---

func enrolledSupabase() SupabaseConfig {
	return SupabaseConfig{ClusterID: "cluster-uuid", RefreshToken: "refresh-token"}
}

func TestValidateMode_FullEnrolled(t *testing.T) {
	f := File{
		Supabase: enrolledSupabase(),
		Webhooks: []Webhook{{URL: validSlackURL, Events: []string{"node.offline"}}},
	}
	mode, err := f.ValidateMode()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mode != ModeFullEnrolled {
		t.Errorf("got mode %v, want ModeFullEnrolled", mode)
	}
}

func TestValidateMode_CloudOnly(t *testing.T) {
	f := File{Supabase: enrolledSupabase()}
	mode, err := f.ValidateMode()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mode != ModeCloudOnly {
		t.Errorf("got mode %v, want ModeCloudOnly", mode)
	}
}

func TestValidateMode_Standalone(t *testing.T) {
	f := File{Webhooks: []Webhook{{URL: validSlackURL, Events: []string{"node.offline"}}}}
	mode, err := f.ValidateMode()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mode != ModeStandalone {
		t.Errorf("got mode %v, want ModeStandalone", mode)
	}
}

func TestValidateMode_NeitherFails(t *testing.T) {
	_, err := File{}.ValidateMode()
	if err == nil {
		t.Fatal("expected an error when neither Supabase nor webhooks are configured")
	}
	msg := err.Error()
	if !strings.Contains(msg, "--register") || !strings.Contains(msg, "webhook") {
		t.Errorf("error should mention both --register and webhooks, got: %s", msg)
	}
}

// TestEffectiveLogLevels covers the #1637 per-output log-level matrix:
// fresh-config split defaults, the legacy log_level upgrade path, an
// explicit pair, and the AGENT_LOG_LEVEL env-var override. Each case
// runs EnsureDefaults first — that is the real startup flow, and the
// legacy-copy logic lives there.
func TestEffectiveLogLevels(t *testing.T) {
	cases := []struct {
		name       string
		cfg        AgentConfig
		wantStderr slog.Level
		wantFile   slog.Level
	}{
		{"empty config → split defaults", AgentConfig{}, slog.LevelInfo, slog.LevelDebug},
		{"legacy log_level copied to both", AgentConfig{LogLevel: "warn"}, slog.LevelWarn, slog.LevelWarn},
		{"explicit pair preserved", AgentConfig{LogLevelStderr: "info", LogLevelFile: "debug"}, slog.LevelInfo, slog.LevelDebug},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := File{Agent: tc.cfg}
			EnsureDefaults(&cfg)
			stderr, file, err := cfg.Agent.EffectiveLogLevels()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if stderr != tc.wantStderr {
				t.Errorf("stderr=%v want %v", stderr, tc.wantStderr)
			}
			if file != tc.wantFile {
				t.Errorf("file=%v want %v", file, tc.wantFile)
			}
		})
	}
}

func TestEffectiveLogLevels_EnvOverridesBoth(t *testing.T) {
	t.Setenv("AGENT_LOG_LEVEL", "error")
	cfg := File{Agent: AgentConfig{LogLevelStderr: "info", LogLevelFile: "debug"}}
	EnsureDefaults(&cfg)
	stderr, file, err := cfg.Agent.EffectiveLogLevels()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if stderr != slog.LevelError || file != slog.LevelError {
		t.Errorf("env-var should force both to error, got stderr=%v file=%v", stderr, file)
	}
}

func TestEffectiveLogLevels_BogusValueFailsFast(t *testing.T) {
	cfg := AgentConfig{LogLevelStderr: "bogus"}
	if _, _, err := cfg.EffectiveLogLevels(); err == nil {
		t.Error("EffectiveLogLevels should reject a bogus log_level_stderr")
	}
	if err := cfg.ValidateLogging(); err == nil {
		t.Error("ValidateLogging should reject a bogus log_level_stderr")
	}
}

// TestEnsureDefaults_LegacyLogLevelNotClobberedByDefault guards the
// ordering bug: EnsureDefaults fills log_level with "info" itself, so
// the legacy-copy must read the user value captured BEFORE that fill —
// otherwise a fresh config would get file=info instead of file=debug.
func TestEnsureDefaults_LegacyLogLevelNotClobberedByDefault(t *testing.T) {
	cfg := File{}
	EnsureDefaults(&cfg)
	if cfg.Agent.LogLevelStderr != DefaultLogLevelStderr {
		t.Errorf("LogLevelStderr=%q want %q", cfg.Agent.LogLevelStderr, DefaultLogLevelStderr)
	}
	if cfg.Agent.LogLevelFile != DefaultLogLevelFile {
		t.Errorf("LogLevelFile=%q want %q", cfg.Agent.LogLevelFile, DefaultLogLevelFile)
	}
}

// --- HTTP observability config (#1635) ---

func TestValidateHTTP(t *testing.T) {
	cases := []struct {
		name    string
		http    HTTPConfig
		wantErr bool
	}{
		{"disabled is always valid", HTTPConfig{Enabled: false}, false},
		{"enabled with token+bind ok", HTTPConfig{Enabled: true, Bind: "127.0.0.1:9123", BearerToken: "tok"}, false},
		{"enabled without token fails", HTTPConfig{Enabled: true, Bind: "127.0.0.1:9123"}, true},
		{"enabled without bind fails", HTTPConfig{Enabled: true, BearerToken: "tok"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (AgentConfig{HTTP: tc.http}).ValidateHTTP()
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateHTTP() err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

// TestEnsureDefaults_HTTPBindOnlyWhenEnabled verifies the bind address
// is defaulted only for an enabled server, and the bearer token is
// never defaulted (it must be operator-supplied).
func TestEnsureDefaults_HTTPBindOnlyWhenEnabled(t *testing.T) {
	off := File{}
	EnsureDefaults(&off)
	if off.Agent.HTTP.Bind != "" {
		t.Errorf("disabled HTTP should not get a default bind, got %q", off.Agent.HTTP.Bind)
	}

	on := File{Agent: AgentConfig{HTTP: HTTPConfig{Enabled: true}}}
	EnsureDefaults(&on)
	if on.Agent.HTTP.Bind != DefaultHTTPBind {
		t.Errorf("enabled HTTP bind=%q want %q", on.Agent.HTTP.Bind, DefaultHTTPBind)
	}
	if on.Agent.HTTP.BearerToken != "" {
		t.Errorf("bearer token must never be defaulted, got %q", on.Agent.HTTP.BearerToken)
	}
}

func TestHTTPConfigStringRedactsToken(t *testing.T) {
	c := HTTPConfig{Enabled: true, Bind: "127.0.0.1:9123", BearerToken: "super-secret-bearer"}
	rendered := fmt.Sprintf("%+v", c)
	if strings.Contains(rendered, "super-secret-bearer") {
		t.Fatalf("bearer_token leaked in Stringer: %s", rendered)
	}
	if !strings.Contains(rendered, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker, got: %s", rendered)
	}
}
