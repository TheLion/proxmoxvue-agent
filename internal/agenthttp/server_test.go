package agenthttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
	"github.com/TheLion/proxmoxvue-agent/internal/config"
)

const testToken = "test-bearer-token-0123456789abcdef"

// newTestServer builds a stand-alone-mode server: cloudEnabled is false,
// so the health verdict rests on the Proxmox poll alone. The Cloud half
// is exercised by the cloudEnabled cases in TestEvalHealth and by
// TestHandleHealth_StalePushReturns503.
func newTestServer(state *agentstate.State, logPath string) *Server {
	return New(
		config.HTTPConfig{Enabled: true, Bind: "127.0.0.1:0", BearerToken: testToken},
		state,
		LogReadConfig{FilePath: logPath},
		30*time.Second,
		false,
	)
}

// callAuthed runs handler h through the auth middleware with a valid
// bearer token and returns the recorded response.
func callAuthed(s *Server, h http.HandlerFunc, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	s.requireAuth(h)(rec, req)
	return rec
}

func TestRequireAuth(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), "")
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	h := s.requireAuth(ok)

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"no header", "", http.StatusUnauthorized},
		{"wrong token", "Bearer wrong", http.StatusUnauthorized},
		{"basic auth scheme", "Basic dXNlcjpwYXNz", http.StatusUnauthorized},
		{"correct token", "Bearer " + testToken, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status=%d want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestHandleHealth_FreshState(t *testing.T) {
	s := newTestServer(agentstate.New("v9.9.9"), "")
	rec := callAuthed(s, s.handleHealth, "/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", rec.Code)
	}
	var snap agentstate.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("health body is not valid JSON: %v", err)
	}
	if snap.AgentVersion != "v9.9.9" {
		t.Errorf("agent_version=%q want v9.9.9", snap.AgentVersion)
	}
	if snap.LastProxmoxCall != nil || snap.LastSupabasePush != nil {
		t.Errorf("fresh state should report null last-call timestamps")
	}
}

func TestHandleHealth_AfterProxmoxCall(t *testing.T) {
	state := agentstate.New("v1")
	state.RecordProxmoxCall()
	s := newTestServer(state, "")
	rec := callAuthed(s, s.handleHealth, "/health")
	if rec.Code != http.StatusOK {
		t.Fatalf("recent poll should yield 200, got %d", rec.Code)
	}

	var resp struct {
		agentstate.Snapshot
		Healthy bool   `json:"healthy"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.LastProxmoxCall == nil || time.Since(*resp.LastProxmoxCall) > 2*time.Second {
		t.Errorf("last_proxmox_call not recent: %v", resp.LastProxmoxCall)
	}
	if !resp.Healthy || resp.Status != "ok" {
		t.Errorf("recent poll should be healthy/ok, got healthy=%v status=%q", resp.Healthy, resp.Status)
	}
}

func TestEvalHealth(t *testing.T) {
	standalone := &Server{stalenessThreshold: 90 * time.Second}
	cloud := &Server{stalenessThreshold: 90 * time.Second, cloudEnabled: true}
	recent := time.Now()
	old := time.Now().Add(-5 * time.Minute)
	cases := []struct {
		name        string
		srv         *Server
		snap        agentstate.Snapshot
		wantHealthy bool
		wantStatus  string // "" = don't assert exact text
	}{
		{"recent poll → ok", standalone, agentstate.Snapshot{LastProxmoxCall: &recent}, true, "ok"},
		{"stale poll → unhealthy", standalone, agentstate.Snapshot{LastProxmoxCall: &old}, false, ""},
		{"no poll, still booting → starting", standalone, agentstate.Snapshot{UptimeSeconds: 3}, true, "starting"},
		{"no poll, up long → unhealthy", standalone, agentstate.Snapshot{UptimeSeconds: 600}, false, "no successful Proxmox poll yet"},

		// Cloud-coupled: the push counts too. The stale-push row is the
		// 25 August 2026 failure — polling fine, every push rejected.
		{"cloud, recent poll + recent push → ok", cloud, agentstate.Snapshot{LastProxmoxCall: &recent, LastSupabasePush: &recent}, true, "ok"},
		{"cloud, recent poll + stale push → unhealthy", cloud, agentstate.Snapshot{LastProxmoxCall: &recent, LastSupabasePush: &old}, false, ""},
		{"cloud, no push yet, still booting → starting", cloud, agentstate.Snapshot{LastProxmoxCall: &recent, UptimeSeconds: 3}, true, "starting"},
		{"cloud, no push yet, up long → unhealthy", cloud, agentstate.Snapshot{LastProxmoxCall: &recent, UptimeSeconds: 600}, false, "no successful Supabase push yet"},

		// Stand-alone never pushes; the same snapshot must stay green.
		{"stand-alone, no push, up long → ok", standalone, agentstate.Snapshot{LastProxmoxCall: &recent, UptimeSeconds: 600}, true, "ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			healthy, status := tc.srv.evalHealth(tc.snap)
			if healthy != tc.wantHealthy {
				t.Errorf("healthy=%v want %v", healthy, tc.wantHealthy)
			}
			if tc.wantStatus != "" && status != tc.wantStatus {
				t.Errorf("status=%q want %q", status, tc.wantStatus)
			}
			if !healthy && status == "" {
				t.Error("an unhealthy verdict must carry a status reason")
			}
		})
	}
}

// TestHandleHealth_StalePushReturns503 drives the full handler with the
// exact shape of the 25 August 2026 outage: a Proxmox poll that just
// succeeded and a Supabase push 13 hours old. Uptime Kuma monitor 144
// reads `status` out of the body and accepts 503 as a status code, so
// both the code and the reason string have to be right for the alert to
// fire.
func TestHandleHealth_StalePushReturns503(t *testing.T) {
	state := agentstate.New("v1")
	// Push first, then let the window lapse, then poll: that leaves the
	// poll fresh and the push stale, so the verdict can only come from
	// the Supabase half.
	state.RecordSupabasePush()
	time.Sleep(120 * time.Millisecond)
	state.RecordProxmoxCall()
	s := &Server{token: testToken, state: state, stalenessThreshold: 50 * time.Millisecond, cloudEnabled: true}

	rec := callAuthed(s, s.handleHealth, "/health")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale push should yield 503, got %d", rec.Code)
	}
	var resp struct {
		Healthy bool   `json:"healthy"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.Healthy {
		t.Error("healthy should be false while pushes are failing")
	}
	if resp.Status == "ok" || resp.Status == "" {
		t.Errorf("status must name the fault, got %q", resp.Status)
	}
}

// TestHandleHealth_StaleReturns503 drives the full handler with a tiny
// staleness window so a just-recorded poll counts as stale.
func TestHandleHealth_StaleReturns503(t *testing.T) {
	state := agentstate.New("v1")
	state.RecordProxmoxCall()
	s := &Server{token: testToken, state: state, stalenessThreshold: 1 * time.Millisecond}
	time.Sleep(15 * time.Millisecond)

	rec := callAuthed(s, s.handleHealth, "/health")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale poll should yield 503, got %d", rec.Code)
	}
	var resp struct {
		Healthy bool   `json:"healthy"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.Healthy {
		t.Error("healthy should be false on a stale poll")
	}
	if resp.Status == "" {
		t.Error("status reason should be set on a 503")
	}
}

// TestHandleHealth_ConcurrentNoRace serves /health while the state is
// being mutated so `go test -race` can catch an unsynchronised read.
func TestHandleHealth_ConcurrentNoRace(t *testing.T) {
	state := agentstate.New("v1")
	s := newTestServer(state, "")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); state.RecordProxmoxCall() }()
		go func() { defer wg.Done(); _ = callAuthed(s, s.handleHealth, "/health") }()
	}
	wg.Wait()
}

// TestServer_GracefulShutdown verifies Run returns cleanly within the
// shutdown window after its context is cancelled.
func TestServer_GracefulShutdown(t *testing.T) {
	s := newTestServer(agentstate.New("v1"), "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	time.Sleep(100 * time.Millisecond) // let ListenAndServe bind
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned error on clean shutdown: %v", err)
		}
	case <-time.After(shutdownTimeout + 2*time.Second):
		t.Fatal("Run did not return within the shutdown window")
	}
}
