package webhook

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/config"
	"github.com/TheLion/proxmoxvue-agent/internal/eventdetect"
)

// sendRecorder is an injectable Shoutrrr-mode sender that records every
// call and returns a fixed error.
type sendRecorder struct {
	mu    sync.Mutex
	calls []string // recorded URLs
	err   error
}

func (r *sendRecorder) fn(rawURL, _, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, rawURL)
	return r.err
}

func (r *sendRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// httpRecorder is an injectable generic-mode transport. It walks a
// scripted list of results, repeating the last entry once exhausted.
type httpRecorder struct {
	mu     sync.Mutex
	n      int
	script []func() (*http.Response, error)
}

func (h *httpRecorder) fn(*http.Request) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := h.n
	h.n++
	if i >= len(h.script) {
		i = len(h.script) - 1
	}
	return h.script[i]()
}

func (h *httpRecorder) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func resp(status int) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
}

func netErr() func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return nil, errors.New("connection refused")
	}
}

const (
	slackURL   = "slack://hook:token@webhook"
	slackURL2  = "slack://hook:other@webhook"
	genericURL = "https://hook.example.com/notify"
)

func nodeEvent() eventdetect.Event {
	return eventdetect.Event{Kind: eventdetect.KindNodeOffline, Subject: "pve-01", SubjectID: "pve-01"}
}

func TestDispatcher_RoutesEventToMatchingHook(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{{URL: slackURL, Events: []string{"node.offline"}}}, "test")
	d.send = rec.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if rec.count() != 1 {
		t.Fatalf("expected 1 delivery, got %d", rec.count())
	}
}

func TestDispatcher_SkipsHookWithoutMatchingEvent(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{{URL: slackURL, Events: []string{"backup.failed"}}}, "test")
	d.send = rec.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if rec.count() != 0 {
		t.Fatalf("hook without matching event should not fire, got %d", rec.count())
	}
}

func TestDispatcher_ThrottlesDuplicateWithinWindow(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{{URL: slackURL, Events: []string{"node.offline"}}}, "test")
	d.send = rec.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if rec.count() != 1 {
		t.Fatalf("duplicate within window should be throttled, got %d deliveries", rec.count())
	}
}

func TestDispatcher_FiresAfterWindowExpires(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{{URL: slackURL, Events: []string{"node.offline"}}}, "test")
	d.send = rec.fn
	d.window = 30 * time.Millisecond

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()
	time.Sleep(60 * time.Millisecond)
	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if rec.count() != 2 {
		t.Fatalf("expected 2 deliveries after window expiry, got %d", rec.count())
	}
}

func TestDispatcher_GenericMode_RetriesOnNetworkError(t *testing.T) {
	h := &httpRecorder{script: []func() (*http.Response, error){netErr(), resp(200)}}
	d := New([]config.Webhook{{URL: genericURL, Events: []string{"node.offline"}}}, "test")
	d.httpDo = h.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if h.count() != 2 {
		t.Fatalf("expected 1 retry after a network error (2 attempts), got %d", h.count())
	}
}

func TestDispatcher_GenericMode_NoRetryOn4xx(t *testing.T) {
	h := &httpRecorder{script: []func() (*http.Response, error){resp(400), resp(200)}}
	d := New([]config.Webhook{{URL: genericURL, Events: []string{"node.offline"}}}, "test")
	d.httpDo = h.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if h.count() != 1 {
		t.Fatalf("a 4xx must not be retried, got %d attempts", h.count())
	}
}

func TestDispatcher_ShoutrrrMode_CallsInjectedSender(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{{URL: slackURL, Events: []string{"node.offline"}}}, "test")
	d.send = rec.fn

	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()

	if rec.count() != 1 || rec.calls[0] != slackURL {
		t.Fatalf("injected Shoutrrr sender not called with the hook URL: %v", rec.calls)
	}
}

func TestDispatcher_MultiTargetSameEvent_ThrottledPerTarget(t *testing.T) {
	rec := &sendRecorder{}
	d := New([]config.Webhook{
		{URL: slackURL, Events: []string{"node.offline"}},
		{URL: slackURL2, Events: []string{"node.offline"}},
	}, "test")
	d.send = rec.fn

	// One event, two targets: both fire — a global throttle would
	// produce only one delivery.
	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()
	if rec.count() != 2 {
		t.Fatalf("expected both targets to fire, got %d", rec.count())
	}

	// Same event again: both targets throttled independently.
	d.Dispatch(context.Background(), nodeEvent())
	d.Wait()
	if rec.count() != 2 {
		t.Fatalf("re-dispatch within window should add no deliveries, got %d", rec.count())
	}
}
