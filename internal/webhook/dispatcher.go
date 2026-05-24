package webhook

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/config"
	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
)

// recoverDelivery is the per-package twin of runtime.RecoverGoroutine,
// kept local to avoid an import cycle through runtime. A Shoutrrr sender
// panicking on a malformed URL or auth-field would otherwise take the
// whole agent down (I2).
func recoverDelivery() {
	if r := recover(); r != nil {
		slog.Error("webhook delivery panic recovered",
			"panic", fmt.Sprintf("%v", r),
			"stack", string(debug.Stack()))
	}
}

// defaultThrottleWindow is the minimum gap between two notifications
// for the same (target, kind, subject). 5 minutes is a deliberate
// choice, not a tuned value: 1 minute is too chatty for a genuinely
// flapping node, 15 minutes drops legitimate re-alerts; 5 minutes
// matches the default repeat-interval of PagerDuty and Opsgenie.
const defaultThrottleWindow = 5 * time.Minute

const (
	genericTimeout = 5 * time.Second
	genericRetries = 1 // one retry after the initial attempt
)

// throttleKey identifies a (destination, kind, subject) triple. The
// destination is stored as an FNV-1a hash, never the plain URL, so it
// cannot leak into an error path or a log line.
type throttleKey struct {
	destHash uint64
	kind     eventdetect.Kind
	subject  string
}

// Dispatcher fans events out to the configured webhooks, throttled
// per-destination. Delivery is fire-and-forget: one goroutine per
// (event, target).
type Dispatcher struct {
	hooks        []config.Webhook
	agentVersion string

	mu     sync.Mutex
	seen   map[throttleKey]time.Time
	window time.Duration

	// httpDo and send are injectable so tests can drive generic-mode
	// and Shoutrrr-mode without real network traffic.
	httpDo func(*http.Request) (*http.Response, error)
	send   func(rawURL, text, title string) error

	wg sync.WaitGroup // tracks in-flight delivery goroutines
}

// New builds a Dispatcher for the given webhooks. agentVersion is
// embedded in every generic-mode payload.
func New(hooks []config.Webhook, agentVersion string) *Dispatcher {
	return &Dispatcher{
		hooks:        hooks,
		agentVersion: agentVersion,
		seen:         map[throttleKey]time.Time{},
		window:       defaultThrottleWindow,
		httpDo:       (&http.Client{Timeout: 2 * genericTimeout}).Do,
		send:         sendShoutrrr,
	}
}

// Dispatch routes one event to every matching, non-throttled webhook.
// It returns immediately; delivery happens in background goroutines.
func (d *Dispatcher) Dispatch(ctx context.Context, ev eventdetect.Event) {
	now := time.Now()

	d.mu.Lock()
	d.cleanupLocked(now)
	var targets []config.Webhook
	for _, h := range d.hooks {
		if !eventMatches(h, ev.Kind) {
			continue
		}
		key := throttleKey{fnvHash(h.URL), ev.Kind, ev.SubjectID}
		if last, ok := d.seen[key]; ok && now.Sub(last) < d.window {
			slog.Debug("webhook throttled",
				"event_kind", ev.Kind, "target_hash", key.destHash)
			continue
		}
		d.seen[key] = now
		targets = append(targets, h)
	}
	d.mu.Unlock()

	for _, h := range targets {
		h := h
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer recoverDelivery()
			d.deliver(ctx, h, ev)
		}()
	}
}

// Wait blocks until all in-flight deliveries finish. Used by tests; the
// runtime treats delivery as fire-and-forget and never calls it.
func (d *Dispatcher) Wait() { d.wg.Wait() }

// cleanupLocked drops throttle entries older than twice the window so
// the map cannot grow without bound. Caller must hold d.mu.
//
// Complexity: O(n) per Dispatch where n = throttle-table size. At
// homelab scale (hundreds of guests × handful of webhooks) this is
// fine. For deployments with >1000 active throttle keys, switch to a
// time-bucket eviction strategy (N5).
func (d *Dispatcher) cleanupLocked(now time.Time) {
	for k, t := range d.seen {
		if now.Sub(t) > 2*d.window {
			delete(d.seen, k)
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, h config.Webhook, ev eventdetect.Event) {
	hash := fnvHash(h.URL)
	switch DetectMode(h.URL) {
	case ModeShoutrrr:
		text, title := formatMessage(ev)
		if err := d.send(h.URL, text, title); err != nil {
			slog.Warn("webhook delivery failed",
				"mode", "shoutrrr", "event_kind", ev.Kind, "target_hash", hash, "err", err)
			return
		}
		slog.Debug("webhook delivered", "mode", "shoutrrr", "event_kind", ev.Kind, "target_hash", hash)
	case ModeGeneric:
		if err := d.deliverGeneric(ctx, h.URL, ev); err != nil {
			slog.Warn("webhook delivery failed",
				"mode", "generic", "event_kind", ev.Kind, "target_hash", hash, "err", err)
			return
		}
		slog.Debug("webhook delivered", "mode", "generic", "event_kind", ev.Kind, "target_hash", hash)
	default:
		slog.Warn("webhook has unroutable URL; skipped", "target_hash", hash)
	}
}

// deliverGeneric POSTs the JSON payload. It retries once on a network
// error or a 5xx response; a 4xx is a permanent client error and is
// not retried.
func (d *Dispatcher) deliverGeneric(ctx context.Context, rawURL string, ev eventdetect.Event) error {
	body, err := BuildPayload(ev, d.agentVersion)
	if err != nil {
		return fmt.Errorf("build payload: %w", err)
	}
	var lastErr error
	for attempt := 0; attempt <= genericRetries; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, genericTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, rawURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			return fmt.Errorf("build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := d.httpDo(req)
		if err != nil {
			cancel()
			lastErr = err // network error; retry
			continue
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		cancel()

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return nil
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			return fmt.Errorf("status %d (4xx, not retried)", resp.StatusCode)
		default:
			lastErr = fmt.Errorf("status %d", resp.StatusCode) // 5xx; retry
		}
	}
	return lastErr
}

func eventMatches(h config.Webhook, kind eventdetect.Kind) bool {
	for _, e := range h.Events {
		if e == string(kind) {
			return true
		}
	}
	return false
}

func fnvHash(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}
