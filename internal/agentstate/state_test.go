package agentstate

import (
	"sync"
	"testing"
	"time"
)

func TestNew_FreshStateIsEmpty(t *testing.T) {
	s := New("v1.2.3")
	snap := s.Snapshot()
	if snap.AgentVersion != "v1.2.3" {
		t.Errorf("AgentVersion=%q want v1.2.3", snap.AgentVersion)
	}
	if snap.UptimeSeconds < 0 || snap.UptimeSeconds > 5 {
		t.Errorf("fresh uptime should be ~0, got %d", snap.UptimeSeconds)
	}
	if snap.LastProxmoxCall != nil || snap.LastSupabasePush != nil {
		t.Errorf("fresh state should have nil last-call timestamps, got %v / %v",
			snap.LastProxmoxCall, snap.LastSupabasePush)
	}
	if len(snap.LastRefreshPerTable) != 0 || len(snap.RealtimeChannels) != 0 {
		t.Errorf("fresh state should have empty maps")
	}
}

func TestRecorders_SetTimestamps(t *testing.T) {
	s := New("v1")
	s.RecordProxmoxCall()
	s.RecordSupabasePush()
	s.RecordRefresh("commands")
	s.SetRealtimeChannel("commands", "joined")

	snap := s.Snapshot()
	if snap.LastProxmoxCall == nil || time.Since(*snap.LastProxmoxCall) > 2*time.Second {
		t.Errorf("LastProxmoxCall not recorded recently: %v", snap.LastProxmoxCall)
	}
	if snap.LastSupabasePush == nil {
		t.Error("LastSupabasePush not recorded")
	}
	if _, ok := snap.LastRefreshPerTable["commands"]; !ok {
		t.Error("RecordRefresh(commands) not reflected in snapshot")
	}
	if snap.RealtimeChannels["commands"] != "joined" {
		t.Errorf("realtime channel state=%q want joined", snap.RealtimeChannels["commands"])
	}
}

// TestSnapshot_IsIndependentCopy verifies that mutating the State after
// taking a Snapshot does not change the already-returned snapshot.
func TestSnapshot_IsIndependentCopy(t *testing.T) {
	s := New("v1")
	s.SetRealtimeChannel("commands", "joined")
	snap := s.Snapshot()
	s.SetRealtimeChannel("commands", "errored")
	if snap.RealtimeChannels["commands"] != "joined" {
		t.Errorf("snapshot map should be an independent copy, got %q", snap.RealtimeChannels["commands"])
	}
}

// TestConcurrentAccessNoRace hammers the state from 100 writers and 100
// readers so `go test -race` can catch a missing lock.
func TestConcurrentAccessNoRace(t *testing.T) {
	s := New("v1")
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.RecordProxmoxCall()
			s.RecordSupabasePush()
			s.RecordRefresh("commands")
			s.SetRealtimeChannel("read_commands", "joined")
		}()
		go func() {
			defer wg.Done()
			_ = s.Snapshot()
		}()
	}
	wg.Wait()
}
