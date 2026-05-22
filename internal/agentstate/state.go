// Package agentstate holds the live runtime state the agent exposes via
// its HTTP /health endpoint (#1635): last-call timestamps and realtime
// channel states.
//
// It is a stdlib-only leaf package on purpose. The plan placed this in
// internal/runtime, but runtime imports agenthttp (to start the HTTP
// server) and agenthttp needs the state type — an import cycle. The
// supabase package also needs to record realtime channel states. A
// shared leaf package that imports nothing internal breaks both cycles
// cleanly. (plan-fix vs the #1635 plan, which assumed internal/runtime.)
package agentstate

import (
	"sync"
	"time"
)

// State is the concurrency-safe live state of a running agent. Every
// method is safe for concurrent use: setters take the write lock,
// Snapshot takes the read lock.
type State struct {
	mu                  sync.RWMutex
	startTime           time.Time
	version             string
	lastProxmoxCall     time.Time
	lastSupabasePush    time.Time
	lastRefreshPerTable map[string]time.Time
	realtimeChannels    map[string]string
}

// New returns a State stamped with the given agent version and a start
// time of now — the latter feeds the /health uptime field.
func New(version string) *State {
	return &State{
		startTime:           time.Now(),
		version:             version,
		lastRefreshPerTable: map[string]time.Time{},
		realtimeChannels:    map[string]string{},
	}
}

// RecordProxmoxCall marks a successful Proxmox API call as having
// happened now.
func (s *State) RecordProxmoxCall() {
	s.mu.Lock()
	s.lastProxmoxCall = time.Now()
	s.mu.Unlock()
}

// RecordSupabasePush marks a successful Supabase snapshot push as now.
func (s *State) RecordSupabasePush() {
	s.mu.Lock()
	s.lastSupabasePush = time.Now()
	s.mu.Unlock()
}

// RecordRefresh marks a catch-up refresh of the named table as now.
func (s *State) RecordRefresh(table string) {
	s.mu.Lock()
	s.lastRefreshPerTable[table] = time.Now()
	s.mu.Unlock()
}

// SetRealtimeChannel records the latest state of a realtime channel,
// e.g. "joined", "errored" or "closed".
func (s *State) SetRealtimeChannel(name, channelState string) {
	s.mu.Lock()
	s.realtimeChannels[name] = channelState
	s.mu.Unlock()
}

// Snapshot is a read-only, JSON-serialisable copy of the agent state at
// one instant. The two scalar "last call" pointers are nil (→ JSON
// null) when the event never happened; the map values are RFC3339
// timestamp strings.
type Snapshot struct {
	AgentVersion        string            `json:"agent_version"`
	UptimeSeconds       int64             `json:"uptime_seconds"`
	LastProxmoxCall     *time.Time        `json:"last_proxmox_call"`
	LastSupabasePush    *time.Time        `json:"last_supabase_push"`
	LastRefreshPerTable map[string]string `json:"last_refresh_per_table"`
	RealtimeChannels    map[string]string `json:"realtime_channels"`
}

// Snapshot returns an independent copy of the state. The maps are copied
// into fresh maps under the read lock so the caller (the /health
// handler) can serialise the result without racing concurrent setters.
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	snap := Snapshot{
		AgentVersion:        s.version,
		UptimeSeconds:       int64(time.Since(s.startTime).Seconds()),
		LastProxmoxCall:     ptrTime(s.lastProxmoxCall),
		LastSupabasePush:    ptrTime(s.lastSupabasePush),
		LastRefreshPerTable: make(map[string]string, len(s.lastRefreshPerTable)),
		RealtimeChannels:    make(map[string]string, len(s.realtimeChannels)),
	}
	for table, t := range s.lastRefreshPerTable {
		snap.LastRefreshPerTable[table] = t.UTC().Format(time.RFC3339)
	}
	for name, st := range s.realtimeChannels {
		snap.RealtimeChannels[name] = st
	}
	return snap
}

// ptrTime returns a pointer to t in UTC, or nil if t is the zero value —
// so a never-recorded timestamp serialises to JSON null.
func ptrTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
