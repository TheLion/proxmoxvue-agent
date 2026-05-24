// Package supabase wraps the two Supabase interactions the agent needs:
// access-token refresh (with rotated-refresh-token persistence) and
// inserting snapshot rows via PostgREST. Service Role keys never live
// here; the agent authenticates as its own per-host user.
package supabase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
	"github.com/TheLion/proxmoxvue-agent/internal/httpx"
	"github.com/coder/websocket"
	"golang.org/x/sync/singleflight"
)

// recoverLocal is the supabase-package twin of runtime.RecoverGoroutine.
// Defined locally to avoid an import cycle (supabase → runtime → supabase).
// Wrap every long-lived goroutine in this package with `defer recoverLocal("…")`
// so a panic in third-party code (websocket lib, JSON decoder on a malformed
// payload) doesn't take the agent down (I2).
func recoverLocal(name string) {
	if r := recover(); r != nil {
		slog.Error("goroutine panic recovered (supabase)",
			"goroutine", name,
			"panic", fmt.Sprintf("%v", r),
			"stack", string(debug.Stack()))
	}
}

// refreshSkew refreshes a few seconds before actual expiry so an
// in-flight REST call never starts with a token that expires mid-flight.
const refreshSkew = 30 * time.Second

// PersistRefreshFunc writes a rotated refresh token back to config.yml.
// Called after every successful refresh so a crash between refreshes
// doesn't leave the agent with an invalidated token.
type PersistRefreshFunc func(newRefreshToken string) error

type Client struct {
	baseURL        string // e.g. "https://api.proxmoxvue.app", no trailing slash
	publishableKey string
	httpClient     *http.Client
	persist        PersistRefreshFunc
	authBase       string
	restBase       string
	realtimeURL    string // resolved once in New(); read by subscribeTable

	mu           sync.Mutex
	accessToken  string
	expiresAt    time.Time
	refreshToken string

	// activeSubs registry: topic → active Realtime subscription. Used
	// by the central refresh-loop to broadcast access_token-events to
	// all connected channels in one go.
	activeSubsMu sync.RWMutex
	activeSubs   map[string]*activeSub

	// refreshLoopOnce gates the central refresh-loop goroutine: it
	// starts on the first registerSubscription call and runs for the
	// lifetime of the agent.
	refreshLoopOnce sync.Once

	// refreshGroup gates concurrent refresh() calls so two callers
	// hitting an expired token share a single in-flight POST to Supabase
	// instead of both spending the same refresh_token and tripping
	// refresh_token_already_used → ErrRefreshRevoked (C1).
	refreshGroup singleflight.Group

	// state, when set, receives realtime channel-state transitions for
	// the agent's /health endpoint (#1635). It is wired once via
	// SetState before any subscription starts, so it needs no lock.
	// Nil in the register / rotate-key paths, which never subscribe.
	state *agentstate.State
}

// New builds a Supabase client from a fully-qualified base URL (with
// scheme) and the project's publishable key. realtimeOverride is used
// verbatim for WebSocket connections when non-empty; otherwise it's
// derived from baseURL's host as wss://<host>/realtime/v1/websocket.
//
// Resolving realtimeURL once in New() avoids the race where
// subscribeTable previously wrote to it lazily from two goroutines
// (-race flagged it even though the value was identical).
func New(baseURL, publishableKey, realtimeOverride, initialRefreshToken string, persist PersistRefreshFunc) (*Client, error) {
	base := strings.TrimRight(baseURL, "/")
	resolvedRT := realtimeOverride
	if resolvedRT == "" {
		u, err := url.Parse(base)
		if err != nil {
			return nil, fmt.Errorf("parse baseURL %q: %w", base, err)
		}
		resolvedRT = fmt.Sprintf("wss://%s/realtime/v1/websocket", u.Host)
	}
	return &Client{
		baseURL:        base,
		publishableKey: publishableKey,
		httpClient:     &http.Client{Timeout: 30 * time.Second},
		persist:        persist,
		authBase:       base + "/auth/v1",
		restBase:       base + "/rest/v1",
		realtimeURL:    resolvedRT,
		refreshToken:   initialRefreshToken,
		activeSubs:     map[string]*activeSub{},
	}, nil
}

// activeSub represents an active Realtime subscription that the central
// refresh-loop pushes access_token-events to. Lifetime: registered
// after a successful phx_join, unregistered in subscribeOnce's defer.
type activeSub struct {
	topic   string
	conn    *websocket.Conn
	nextRef func() string
	ctx     context.Context
}

// registerSubscription adds a sub to the registry, overwriting any
// existing entry with the same topic (handles reconnect cleanly: the
// new conn replaces the old).
func (c *Client) registerSubscription(sub *activeSub) {
	c.activeSubsMu.Lock()
	if c.activeSubs == nil {
		c.activeSubs = map[string]*activeSub{}
	}
	c.activeSubs[sub.topic] = sub
	c.activeSubsMu.Unlock()
}

// unregisterSubscription removes a sub from the registry by topic.
// No-op if not present (e.g. already replaced by reconnect).
func (c *Client) unregisterSubscription(topic string) {
	c.activeSubsMu.Lock()
	delete(c.activeSubs, topic)
	c.activeSubsMu.Unlock()
}

// centralRefreshInterval is half of the Supabase JWT-TTL (60 min). At
// 30 min, a sub that joined right after a tick still has ≥30 min token
// validity at the next tick; guarantees no JWT-driven EOF without a
// pre-flight refresh on join.
const centralRefreshInterval = 30 * time.Minute

// startRefreshLoop starts the central token-refresh loop. Idempotent
// via sync.Once: subsequent calls are no-ops. Called from
// registerSubscription so the loop activates on the first sub and
// keeps running for the lifetime of the agent (or until ctx cancels).
func (c *Client) startRefreshLoop(ctx context.Context) {
	c.startRefreshLoopFor(ctx, c.refreshAndPushAll)
}

// startRefreshLoopFor is the testable form. fn is the per-tick action;
// it receives the loop's ctx so the in-flight POST to Supabase respects
// agent shutdown rather than running on context.Background() and
// delaying graceful exit by up to 30s (I3).
func (c *Client) startRefreshLoopFor(ctx context.Context, fn func(context.Context)) {
	c.refreshLoopOnce.Do(func() {
		go func() {
			defer recoverLocal("central-refresh")
			t := time.NewTicker(centralRefreshInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					fn(ctx)
				}
			}
		}()
	})
}

// refreshAndPushAll runs per central-loop tick: refresh the JWT, then
// broadcast an access_token-event to every active sub. Errors per sub
// are logged but don't stop the broadcast; a dead conn on one sub
// shouldn't block updates to the others; the read-loop on that sub
// will close it independently. ctx is the loop's ctx (I3): a shutdown
// mid-refresh cancels the POST instead of running on Background().
func (c *Client) refreshAndPushAll(ctx context.Context) {
	freshToken, err := c.refresh(ctx)
	if err != nil {
		slog.Warn("central refresh: get fresh token failed", "err", err)
		return
	}
	c.activeSubsMu.RLock()
	subs := make([]*activeSub, 0, len(c.activeSubs))
	for _, s := range c.activeSubs {
		subs = append(subs, s)
	}
	c.activeSubsMu.RUnlock()
	pushed := 0
	for _, sub := range subs {
		if err := c.pushAccessToken(sub, freshToken); err != nil {
			slog.Warn("central refresh: push failed",
				"topic", sub.topic, "err", err)
			continue
		}
		pushed++
	}
	// expiresAt read without c.mu; diagnostic-only field for the log;
	// any concurrent write is a few-byte time.Time race that doesn't
	// affect correctness of the broadcast.
	slog.Info("realtime access_token refreshed (central)",
		"subs_pushed", pushed,
		"subs_total", len(subs),
		"token_expires_in", time.Until(c.expiresAt).Round(time.Second).String())
}

// pushAccessToken sends an access_token-event to one sub.
func (c *Client) pushAccessToken(sub *activeSub, token string) error {
	return writeJSON(sub.ctx, sub.conn, map[string]any{
		"topic": sub.topic,
		"event": "access_token",
		"payload": map[string]any{
			"access_token": token,
		},
		"ref": sub.nextRef(),
	})
}

// ErrRefreshRevoked means the refresh token was rejected by Supabase,
// typically because token rotation detected reuse of an old token.
// The agent must exit and be re-enrolled.
var ErrRefreshRevoked = errors.New("refresh token revoked")

// access returns a valid access token, refreshing if needed. Concurrent
// callers hitting an expired token share a single in-flight refresh()
// via refreshGroup; without this two callers would both POST the same
// refresh_token, the second hits `refresh_token_already_used`, and the
// agent exits with ErrRefreshRevoked (C1).
func (c *Client) access(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.accessToken != "" && time.Until(c.expiresAt) > refreshSkew {
		token := c.accessToken
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()

	token, err, _ := c.refreshGroup.Do("refresh", func() (any, error) {
		// Re-check inside the singleflight: a previous winner may
		// have just refreshed and stored a fresh token; we should
		// not POST another refresh.
		c.mu.Lock()
		if c.accessToken != "" && time.Until(c.expiresAt) > refreshSkew {
			t := c.accessToken
			c.mu.Unlock()
			return t, nil
		}
		c.mu.Unlock()
		return c.refresh(ctx)
	})
	if err != nil {
		return "", err
	}
	return token.(string), nil
}

type refreshResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
	ErrorCode    string `json:"error_code"`
	ErrorMsg     string `json:"error_description"`
}

func (c *Client) refresh(ctx context.Context) (string, error) {
	c.mu.Lock()
	current := c.refreshToken
	c.mu.Unlock()

	body, err := json.Marshal(map[string]string{"refresh_token": current})
	if err != nil {
		return "", fmt.Errorf("marshal refresh body: %w", err)
	}

	url := c.authBase + "/token?grant_type=refresh_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apikey", c.publishableKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("POST token refresh: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, httpx.MaxBodyBytesMetadata))
	if err != nil {
		return "", fmt.Errorf("read refresh response: %w", err)
	}

	var parsed refreshResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("parse refresh response (status %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode != http.StatusOK {
		if parsed.ErrorCode == "refresh_token_not_found" || parsed.ErrorCode == "refresh_token_already_used" {
			return "", ErrRefreshRevoked
		}
		msg := parsed.ErrorMsg
		if msg == "" {
			msg = fmt.Sprintf("status %d", resp.StatusCode)
		}
		return "", fmt.Errorf("refresh failed: %s", msg)
	}

	if parsed.AccessToken == "" || parsed.RefreshToken == "" {
		return "", fmt.Errorf("refresh response missing tokens")
	}

	if err := c.persist(parsed.RefreshToken); err != nil {
		return "", fmt.Errorf("persist rotated refresh token: %w", err)
	}

	c.mu.Lock()
	c.accessToken = parsed.AccessToken
	c.refreshToken = parsed.RefreshToken
	c.expiresAt = time.Now().Add(time.Duration(parsed.ExpiresIn) * time.Second)
	c.mu.Unlock()

	return parsed.AccessToken, nil
}

// Ping verifies that the current refresh token can be used to obtain an
// access token. Call once at startup to fail fast on bad credentials.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.refresh(ctx)
	return err
}

// String redacts tokens so accidental fmt.Printf("%+v", client) in logs
// doesn't leak credentials. Mirrors the guard in internal/config.
func (c *Client) String() string {
	return fmt.Sprintf("{baseURL:%s accessToken:[REDACTED] refreshToken:[REDACTED]}", c.baseURL)
}
