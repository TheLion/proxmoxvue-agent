// Package agenthttp serves the agent's opt-in observability endpoints
// (#1635): /health for monitoring tools (Prometheus, Uptime Kuma) and
// /logs for remote debugging without SSH. Both endpoints are
// bearer-token authenticated. The server runs only when
// agent.http.enabled is set in config.yml.
package agenthttp

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
	"github.com/TheLion/proxmoxvue-agent/internal/config"
)

const (
	// shutdownTimeout bounds the graceful drain on ctx cancellation ;
	// SIGTERM must produce a clean exit well inside systemd's kill window.
	shutdownTimeout = 5 * time.Second

	// healthStalenessMultiplier × the poll interval is how long /health
	// tolerates no successful Proxmox poll before reporting unhealthy
	// (HTTP 503). 3× absorbs two transient API hiccups before alerting.
	healthStalenessMultiplier = 3

	// minHealthStaleness floors the staleness window so a very short
	// poll interval cannot make /health flap between 200 and 503.
	minHealthStaleness = 90 * time.Second
)

// LogReadConfig tells the /logs handler where the rotated log file is.
type LogReadConfig struct {
	FilePath string
}

// Server is the agent's HTTP observability server.
type Server struct {
	bind               string
	token              string
	state              *agentstate.State
	logCfg             LogReadConfig
	stalenessThreshold time.Duration
	cloudEnabled       bool
}

// New builds a Server from the HTTP config block, the live agent state
// (read by /health), the log-read config (used by /logs), the agent's
// poll interval (used to derive the /health staleness window) and
// whether this agent is Cloud-coupled. The last one gates the Supabase
// half of the health verdict: a stand-alone deploy (#1512) never
// pushes, so holding it to a push deadline would report a permanent
// fault.
func New(cfg config.HTTPConfig, state *agentstate.State, logCfg LogReadConfig, pollInterval time.Duration, cloudEnabled bool) *Server {
	staleness := pollInterval * healthStalenessMultiplier
	if staleness < minHealthStaleness {
		staleness = minHealthStaleness
	}
	return &Server{
		bind:               cfg.Bind,
		token:              cfg.BearerToken,
		state:              state,
		logCfg:             logCfg,
		stalenessThreshold: staleness,
		cloudEnabled:       cloudEnabled,
	}
}

// Run starts the HTTP server and blocks until ctx is cancelled, then
// drains in-flight requests within shutdownTimeout. The ErrServerClosed
// returned by a clean Shutdown is not propagated as an error.
func (s *Server) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.requireAuth(s.handleHealth))
	mux.HandleFunc("/logs", s.requireAuth(s.handleLogs))

	srv := &http.Server{
		Addr:    s.bind,
		Handler: mux,
		// Slowloris hardening (I1). /logs may tail for a few seconds so
		// WriteTimeout is generous; the rest are tight defaults.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}()

	slog.Info("agent http server listening", "bind", s.bind)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
