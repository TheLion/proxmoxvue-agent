// Package config defines the on-disk configuration format for the agent.
//
// The String() methods on credential-bearing structs are deliberate: they
// ensure that fmt.Printf("%+v", cfg) and similar wrapper-style logging
// never leak secrets. See config_test.go for the guard.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/containrrr/shoutrrr"
	"gopkg.in/yaml.v3"
)

type File struct {
	Supabase SupabaseConfig `yaml:"supabase"`
	Proxmox  ProxmoxConfig  `yaml:"proxmox"`
	Agent    AgentConfig    `yaml:"agent"`
	Webhooks []Webhook      `yaml:"webhooks,omitempty"`
}

// Webhook is one notification destination. A second destination is just
// a second entry in File.Webhooks; there is deliberately no Name or
// priority field (overscoping for v1).
type Webhook struct {
	// URL is either a generic-mode http(s):// endpoint (agent POSTs a
	// JSON payload) or a Shoutrrr-parseable provider URL (slack://,
	// teams://, pushover://, ...). Mode is routed on the scheme.
	URL string `yaml:"url"`
	// Events is the per-webhook opt-in list. Each name must be one of
	// the values in validWebhookEvents.
	Events []string `yaml:"events"`
}

// validWebhookEvents is the whitelist of event names accepted in a
// webhook's events list. It mirrors the eventdetect.Kind constants;
// config cannot import eventdetect without an import cycle once the
// webhook wiring lands, so the literals are duplicated here on purpose.
var validWebhookEvents = map[string]bool{
	"node.offline":  true,
	"backup.failed": true,
	"vm.stopped":    true,
}

// String renders a Webhook with the URL redacted: Shoutrrr URLs carry
// inline secrets (tokens, user keys) in the userinfo, path, and query.
// The scheme and host survive so operators can still tell which target
// a log line refers to. Matches the redaction pattern of the other
// credential-bearing String() methods in this file.
func (w Webhook) String() string {
	return fmt.Sprintf("{URL:%s Events:%v}", redactWebhookURL(w.URL), w.Events)
}

// redactWebhookURL keeps scheme + host, replaces userinfo with
// [REDACTED], and collapses any path to /[REDACTED]. An unparseable URL
// collapses to the bare [REDACTED] marker.
func redactWebhookURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "[REDACTED]"
	}
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteString("://")
	if u.User != nil {
		b.WriteString("[REDACTED]@")
	}
	if u.Host != "" {
		b.WriteString(u.Host)
	} else {
		b.WriteString("[REDACTED]")
	}
	if u.Path != "" && u.Path != "/" {
		b.WriteString("/[REDACTED]")
	}
	return b.String()
}

// Valid checks one webhook entry. Rules:
//   - events must be non-empty and every name must be in the whitelist
//   - http(s):// URLs are generic-mode; plaintext http:// is rejected
//     unless the host is loopback or an RFC1918/ULA address (operators
//     running an Apprise sidecar on localhost should not need TLS)
//   - any other scheme is treated as Shoutrrr-mode and validated with a
//     dry-run shoutrrr.CreateSender, which performs the provider-specific
//     syntax check (e.g. pushover:// without a user key fails here)
func (w Webhook) Valid() error {
	redacted := redactWebhookURL(w.URL)
	if len(w.Events) == 0 {
		return fmt.Errorf("webhook %s: events list is empty", redacted)
	}
	for _, e := range w.Events {
		if !validWebhookEvents[e] {
			return fmt.Errorf("webhook %s: unknown event %q (valid: node.offline, backup.failed, vm.stopped)", redacted, e)
		}
	}
	u, err := url.Parse(w.URL)
	if err != nil {
		return fmt.Errorf("webhook %s: unparseable url: %w", redacted, err)
	}
	switch u.Scheme {
	case "":
		return fmt.Errorf("webhook %s: url has no scheme", redacted)
	case "http", "https":
		if u.Scheme == "http" && !isLocalHostname(u.Hostname()) {
			return fmt.Errorf("webhook %s: plaintext http:// is only allowed on localhost/RFC1918 hosts; use https://", redacted)
		}
		return nil
	default:
		if _, err := shoutrrr.CreateSender(w.URL); err != nil {
			return fmt.Errorf("webhook %s: invalid notification url: %w", redacted, err)
		}
		return nil
	}
}

// isLocalHostname reports whether host is "localhost" or a loopback /
// RFC1918 / RFC4193 IP literal; the allowlist for plaintext http://.
func isLocalHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// ValidateWebhooks runs Valid() on every configured webhook. The first
// failing entry aborts startup; a misconfigured destination is a
// fail-fast condition, not a silently dropped notification.
func (f File) ValidateWebhooks() error {
	for i, w := range f.Webhooks {
		if err := w.Valid(); err != nil {
			return fmt.Errorf("webhooks[%d]: %w", i, err)
		}
	}
	return nil
}

// Mode is the agent's operating mode, derived from which sections of
// config.yml are populated (#1512).
type Mode int

const (
	// ModeFullEnrolled: Supabase enrollment + webhooks both present.
	ModeFullEnrolled Mode = iota + 1
	// ModeCloudOnly: Supabase enrollment only; the historical default.
	ModeCloudOnly
	// ModeStandalone: webhooks only, no Cloud account. The agent talks
	// solely to Proxmox and the webhook targets.
	ModeStandalone
)

func (m Mode) String() string {
	switch m {
	case ModeFullEnrolled:
		return "full-enrolled"
	case ModeCloudOnly:
		return "cloud-only"
	case ModeStandalone:
		return "standalone"
	default:
		return "unknown"
	}
}

// ValidateMode derives the operating mode. Either Supabase is enrolled
// (cluster_id + refresh_token, the fields --register writes) OR at
// least one webhook is configured; one of the two is required.
func (f File) ValidateMode() (Mode, error) {
	hasSupabase := f.Supabase.ClusterID != "" && f.Supabase.RefreshToken != ""
	hasWebhooks := len(f.Webhooks) > 0
	switch {
	case hasSupabase && hasWebhooks:
		return ModeFullEnrolled, nil
	case hasSupabase:
		return ModeCloudOnly, nil
	case hasWebhooks:
		return ModeStandalone, nil
	default:
		return 0, fmt.Errorf("config requires either Supabase enrollment (run --register) or at least one webhook destination")
	}
}

type SupabaseConfig struct {
	ClusterID    string `yaml:"cluster_id"`
	RefreshToken string `yaml:"refresh_token"`
	// PrivateKey is a base64-encoded raw X25519 private key (32 bytes)
	// used for HPKE decryption of LXC create-passwords (#1476). It is
	// generated at --register time when missing; the matching public
	// key is uploaded to clusters.public_key in Supabase. Leaking this
	// key compromises currently-encrypted passwords; mode 0600 on
	// config.yml protects it. Re-keying means a fresh --register.
	PrivateKey string `yaml:"private_key,omitempty"`
}

func (c SupabaseConfig) String() string {
	maskedToken := "<unset>"
	if c.RefreshToken != "" {
		maskedToken = "[REDACTED]"
	}
	maskedKey := "<unset>"
	if c.PrivateKey != "" {
		maskedKey = "[REDACTED]"
	}
	return fmt.Sprintf("{ClusterID:%s RefreshToken:%s PrivateKey:%s}",
		c.ClusterID, maskedToken, maskedKey)
}

type ProxmoxConfig struct {
	APIURL         string `yaml:"api_url"`
	APITokenID     string `yaml:"api_token_id"`
	APITokenSecret string `yaml:"api_token_secret"`
	VerifyTLS      bool   `yaml:"verify_tls"`
}

func (c ProxmoxConfig) String() string {
	masked := "<unset>"
	if c.APITokenSecret != "" {
		masked = "[REDACTED]"
	}
	return fmt.Sprintf("{APIURL:%s APITokenID:%s APITokenSecret:%s VerifyTLS:%t}",
		c.APIURL, c.APITokenID, masked, c.VerifyTLS)
}

// HTTPConfig configures the opt-in HTTP observability server (#1635):
// /health for monitoring tools and /logs for remote debugging. Disabled
// by default; an operator must explicitly set enabled + a bearer token.
type HTTPConfig struct {
	Enabled bool `yaml:"enabled"`
	// Bind is the listen address in host:port form. Defaults to a
	// localhost-only 127.0.0.1:9123; LAN exposure requires an explicit
	// bind plus, ideally, a TLS-terminating reverse proxy.
	Bind string `yaml:"bind"`
	// BearerToken authenticates every request (Authorization: Bearer ...).
	// Required when Enabled; never defaulted. Treat it like a password.
	BearerToken string `yaml:"bearer_token"`
}

// String redacts the bearer token: HTTPConfig can reach a
// fmt.Printf("%+v", cfg) log line via AgentConfig. Matches the
// redaction pattern of the other credential-bearing String() methods
// in this file.
func (c HTTPConfig) String() string {
	masked := "<unset>"
	if c.BearerToken != "" {
		masked = "[REDACTED]"
	}
	return fmt.Sprintf("{Enabled:%t Bind:%s BearerToken:%s}", c.Enabled, c.Bind, masked)
}

type AgentConfig struct {
	PollIntervalSeconds int    `yaml:"poll_interval_seconds"`
	LogLevel            string `yaml:"log_level"`

	// LogLevelStderr / LogLevelFile set per-output verbosity (#1637).
	// stderr (docker logs / journalctl) defaults to a compact "info";
	// the lumberjack-rotated file defaults to a verbose "debug" so the
	// full forensic trace survives for incident analysis. The legacy
	// LogLevel field above is kept for backwards-compat: when it is set
	// and these two are empty, EnsureDefaults copies it into both so
	// existing deploys see no behaviour change.
	LogLevelStderr string `yaml:"log_level_stderr"`
	LogLevelFile   string `yaml:"log_level_file"`

	// File logging via lumberjack. An empty LogFilePath falls back to
	// the default `/var/log/proxmoxvue-agent.log`; other empty/0 values
	// fall back to the defaults from DefaultLogRotation. Users can
	// override each field individually via config.yml. EnsureDefaults
	// persists these values on every agent start so the keys are always
	// visible in config.yml.
	LogFilePath   string `yaml:"log_file_path"`
	LogMaxSizeMB  int    `yaml:"log_max_size_mb"`
	LogMaxBackups int    `yaml:"log_max_backups"`
	LogMaxAgeDays int    `yaml:"log_max_age_days"`

	// HTTP is the opt-in observability server (#1635). See HTTPConfig.
	HTTP HTTPConfig `yaml:"http"`
}

// LogRotation bundles the effective logging settings after default-fill
// so caller code can pass them through to lumberjack as a single value.
type LogRotation struct {
	FilePath   string
	MaxSizeMB  int
	MaxBackups int
	MaxAgeDays int
}

// DefaultLogFilePath is the default log location when config.yml gives no path.
const DefaultLogFilePath = "/var/log/proxmoxvue-agent.log"

// Defaults for the remaining agent fields, centralised so that
// EnsureDefaults and EffectiveLogRotation pick up the same numbers.
const (
	DefaultPollIntervalSeconds = 30
	DefaultLogLevel            = "info"
	DefaultLogLevelStderr      = "info"
	DefaultLogLevelFile        = "debug"
	DefaultLogMaxSizeMB        = 10
	DefaultLogMaxBackups       = 5
	DefaultLogMaxAgeDays       = 30
	DefaultHTTPBind            = "127.0.0.1:9123"
)

// EffectiveLogRotation returns the log settings after default-fill.
// Defaults: 10 MB per file, 5 backups retained, max 30 days old. That
// suits a homelab deploy with routine 30s pushes (~50–100 KB/day of
// logs).
func (c AgentConfig) EffectiveLogRotation() LogRotation {
	r := LogRotation{
		FilePath:   c.LogFilePath,
		MaxSizeMB:  c.LogMaxSizeMB,
		MaxBackups: c.LogMaxBackups,
		MaxAgeDays: c.LogMaxAgeDays,
	}
	if r.FilePath == "" {
		r.FilePath = DefaultLogFilePath
	}
	if r.MaxSizeMB == 0 {
		r.MaxSizeMB = DefaultLogMaxSizeMB
	}
	if r.MaxBackups == 0 {
		r.MaxBackups = DefaultLogMaxBackups
	}
	if r.MaxAgeDays == 0 {
		r.MaxAgeDays = DefaultLogMaxAgeDays
	}
	return r
}

// EffectiveLogLevels returns the final stderr and file slog levels.
//
// The legacy AGENT_LOG_LEVEL env-var, when set, overrides BOTH outputs ;
// it predates the per-output split and operators using it expect a
// single knob. Otherwise the per-output config fields are used; an empty
// field falls back to its split default (stderr=info, file=debug),
// consistent with EffectiveLogRotation's self-defaulting. An invalid
// value returns an error so the caller can fail-fast.
func (c AgentConfig) EffectiveLogLevels() (stderr, file slog.Level, err error) {
	if env := os.Getenv("AGENT_LOG_LEVEL"); env != "" {
		lvl, perr := ParseLogLevel(env)
		if perr != nil {
			return 0, 0, fmt.Errorf("AGENT_LOG_LEVEL: %w", perr)
		}
		return lvl, lvl, nil
	}
	stderrStr := c.LogLevelStderr
	if stderrStr == "" {
		stderrStr = DefaultLogLevelStderr
	}
	fileStr := c.LogLevelFile
	if fileStr == "" {
		fileStr = DefaultLogLevelFile
	}
	stderr, err = ParseLogLevel(stderrStr)
	if err != nil {
		return 0, 0, fmt.Errorf("log_level_stderr: %w", err)
	}
	file, err = ParseLogLevel(fileStr)
	if err != nil {
		return 0, 0, fmt.Errorf("log_level_file: %w", err)
	}
	return stderr, file, nil
}

// ValidateLogging rejects invalid config values at startup. Negative
// numbers are wrong (lumberjack accepts them but it's guaranteed not
// what the user meant). Zero values fall back to defaults via
// EffectiveLogRotation; no error. Per-output log levels are validated
// here too; an empty value is fine (falls back to a default), a
// non-empty bogus value is fail-fast.
func (c AgentConfig) ValidateLogging() error {
	if c.LogMaxSizeMB < 0 {
		return fmt.Errorf("log_max_size_mb must be >= 0, got %d", c.LogMaxSizeMB)
	}
	if c.LogMaxBackups < 0 {
		return fmt.Errorf("log_max_backups must be >= 0, got %d", c.LogMaxBackups)
	}
	if c.LogMaxAgeDays < 0 {
		return fmt.Errorf("log_max_age_days must be >= 0, got %d", c.LogMaxAgeDays)
	}
	if c.LogLevelStderr != "" {
		if _, err := ParseLogLevel(c.LogLevelStderr); err != nil {
			return fmt.Errorf("log_level_stderr: %w", err)
		}
	}
	if c.LogLevelFile != "" {
		if _, err := ParseLogLevel(c.LogLevelFile); err != nil {
			return fmt.Errorf("log_level_file: %w", err)
		}
	}
	return nil
}

// ValidateHTTP rejects a half-configured HTTP server at startup. An
// enabled server with no bearer token would be an open, unauthenticated
// endpoint; fail-fast rather than expose it. An enabled server with no
// bind address cannot listen. A disabled server (the default) skips
// every check. The bind format itself is not pre-validated: a bad
// host:port surfaces clearly from net.Listen at startup.
func (c AgentConfig) ValidateHTTP() error {
	if !c.HTTP.Enabled {
		return nil
	}
	if c.HTTP.BearerToken == "" {
		return fmt.Errorf("agent.http.bearer_token is required when http.enabled is true")
	}
	if c.HTTP.Bind == "" {
		return fmt.Errorf("agent.http.bind is required when http.enabled is true")
	}
	return nil
}

// EnsureDefaults fills missing agent fields in the config with their
// defaults. Returns true if anything changed so the caller knows a
// Save is needed. The idea: after the first agent start every key is
// explicitly present in config.yml so a user can find and edit them
// without reading the docs.
//
// Note: 0 / "" are treated as 'unset' here, identical to
// EffectiveLogRotation. A user who deliberately wants to persist 0
// cannot; that's not a meaningful value for these fields (size 0 =
// rotate immediately, age 0 = never delete on age, poll 0 = busy
// loop; conflicts with the defaults).
func EnsureDefaults(cfg *File) bool {
	changed := false
	// Capture the user-supplied legacy log_level before the default-fill
	// below overwrites it: the per-output upgrade path must distinguish
	// "user explicitly set log_level" from "log_level was just defaulted".
	legacyLogLevel := cfg.Agent.LogLevel

	if cfg.Agent.PollIntervalSeconds == 0 {
		cfg.Agent.PollIntervalSeconds = DefaultPollIntervalSeconds
		changed = true
	}
	if cfg.Agent.LogLevel == "" {
		cfg.Agent.LogLevel = DefaultLogLevel
		changed = true
	}
	// Per-output log levels (#1637). Upgrade path: a config that only
	// carries the legacy log_level gets it copied into BOTH outputs, so
	// existing deploys see no behaviour change. A fresh config gets the
	// split defaults (stderr=info compact, file=debug verbose).
	if cfg.Agent.LogLevelStderr == "" {
		if legacyLogLevel != "" {
			cfg.Agent.LogLevelStderr = legacyLogLevel
		} else {
			cfg.Agent.LogLevelStderr = DefaultLogLevelStderr
		}
		changed = true
	}
	if cfg.Agent.LogLevelFile == "" {
		if legacyLogLevel != "" {
			cfg.Agent.LogLevelFile = legacyLogLevel
		} else {
			cfg.Agent.LogLevelFile = DefaultLogLevelFile
		}
		changed = true
	}
	if cfg.Agent.LogFilePath == "" {
		cfg.Agent.LogFilePath = DefaultLogFilePath
		changed = true
	}
	if cfg.Agent.LogMaxSizeMB == 0 {
		cfg.Agent.LogMaxSizeMB = DefaultLogMaxSizeMB
		changed = true
	}
	if cfg.Agent.LogMaxBackups == 0 {
		cfg.Agent.LogMaxBackups = DefaultLogMaxBackups
		changed = true
	}
	if cfg.Agent.LogMaxAgeDays == 0 {
		cfg.Agent.LogMaxAgeDays = DefaultLogMaxAgeDays
		changed = true
	}
	// HTTP observability server (#1635). Bind is defaulted only when the
	// server is enabled; a disabled server needs no address. The bearer
	// token is never defaulted: ValidateHTTP fails fast if it is missing
	// while enabled, forcing the operator to set one deliberately.
	if cfg.Agent.HTTP.Enabled && cfg.Agent.HTTP.Bind == "" {
		cfg.Agent.HTTP.Bind = DefaultHTTPBind
		changed = true
	}
	return changed
}

// ParseLogLevel maps config strings (case-insensitive) to slog.Level.
// An empty string defaults to info. An unknown value returns an error
// so the caller can fail-fast and exit.
func ParseLogLevel(s string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid log_level %q (valid: debug, info, warn, error)", s)
	}
}

// configHeader is prepended to every config.yml written by Save(). Detail
// per key is rendered inline above each key via fieldHeadComments; the
// header itself is short on purpose. yaml-parsers ignore `#` lines, so the
// header has no effect on Load().
const configHeader = `# proxmoxvue-agent config (generated by --register / --run)
# Per-key documentation is rendered inline below.

`

// fieldHeadComments maps dotted yaml paths to a single-line description that
// is rendered as `# comment` directly above the key. Only keys that actually
// appear in the marshaled output get a comment; `omitempty` fields without
// a value won't show, and that's fine.
var fieldHeadComments = map[string]string{
	"supabase":                    "Cluster identity issued at registration. Don't edit manually.",
	"supabase.cluster_id":         "Cluster UUID issued by the backend during enrollment.",
	"supabase.refresh_token":      "Long-lived refresh token. Re-run --register if revoked.",
	"supabase.private_key":        "X25519 private key (base64) for HPKE decrypt of LXC passwords. Generated at --register; treat as a secret.",
	"proxmox":                     "Direct connection to the local Proxmox VE API.",
	"proxmox.api_url":             "Proxmox API endpoint, e.g. https://<host>:8006.",
	"proxmox.api_token_id":        "Token ID in the form user@realm!tokenid.",
	"proxmox.api_token_secret":    "Token secret (UUID). Treat like a password.",
	"proxmox.verify_tls":          "Verify TLS cert. Default false for self-signed homelab PVE; set true once Proxmox has a trusted cert — leaving this false exposes the API token to MITM.",
	"agent":                       "Agent loop + logging settings.",
	"agent.poll_interval_seconds": "Tick frequency for the snapshot push loop (default 30).",
	"agent.log_level":             "Legacy single log level; if set, copied to both outputs below. Prefer log_level_stderr/file.",
	"agent.log_level_stderr":      "Verbosity for docker logs / journalctl: debug | info | warn | error (default info).",
	"agent.log_level_file":        "Verbosity for the rotated log file: debug | info | warn | error (default debug).",
	"agent.log_file_path":         "Plain-text log file (default /var/log/proxmoxvue-agent.log).",
	"agent.log_max_size_mb":       "Rotate the active file once it reaches this many MB (default 10).",
	"agent.log_max_backups":       "Keep this many rotated files; FIFO, oldest deleted first (default 5).",
	"agent.log_max_age_days":      "Delete rotated files older than this many days (default 30).",
	"agent.http":                  "Opt-in HTTP observability server: /health + /logs. Disabled by default.",
	"agent.http.enabled":          "Set true to start the HTTP server. Requires bearer_token.",
	"agent.http.bind":             "Listen address host:port (default 127.0.0.1:9123, localhost-only).",
	"agent.http.bearer_token":     "Required when enabled. Generate with: openssl rand -hex 32. Treat as a secret.",
	"webhooks":                    "Optional notification destinations. Each entry: a url + an events list.",
}

// annotateComments walks a yaml mapping tree and attaches HeadComments from
// fieldHeadComments based on the dotted key path. Document and non-mapping
// nodes are passed through. Called recursively for nested mappings.
func annotateComments(n *yaml.Node, prefix string) {
	if n == nil {
		return
	}
	if n.Kind == yaml.DocumentNode {
		for _, c := range n.Content {
			annotateComments(c, prefix)
		}
		return
	}
	if n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		keyNode := n.Content[i]
		valNode := n.Content[i+1]
		path := keyNode.Value
		if prefix != "" {
			path = prefix + "." + keyNode.Value
		}
		if c, ok := fieldHeadComments[path]; ok {
			keyNode.HeadComment = c
		}
		annotateComments(valNode, path)
	}
}

// Save writes the config atomically: write to a sibling temp file with
// 0600, fsync, then rename. A crash/SIGKILL/power-cut in the middle
// leaves the original intact rather than truncating it. Required by
// C2 — without this, a crash during a refresh-token or HPKE
// private-key persist loses irrecoverable secrets.
func Save(path string, f File) error {
	var root yaml.Node
	if err := root.Encode(f); err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	annotateComments(&root, "")
	data, err := yaml.Marshal(&root)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	full := append([]byte(configHeader), data...)

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.yml.tmp")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(full); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("chmod temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp to %s: %w", path, err)
	}
	return nil
}

func Load(path string) (File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return File{}, fmt.Errorf("read %s: %w", path, err)
	}
	var f File
	if err := yaml.Unmarshal(data, &f); err != nil {
		return File{}, fmt.Errorf("unmarshal: %w", err)
	}
	return f, nil
}
