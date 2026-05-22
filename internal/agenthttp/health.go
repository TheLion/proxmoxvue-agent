package agenthttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/TheLion/proxmoxvue-agent/internal/agentstate"
)

// healthResponse is the /health JSON: the raw state snapshot plus a
// computed liveness verdict. Healthy drives the HTTP status code (200
// vs 503) so a plain HTTP monitor can alert without inspecting the
// body; Status is a human-readable reason that surfaces in a
// content-aware alert (e.g. an Uptime Kuma JSON-query notification).
type healthResponse struct {
	agentstate.Snapshot
	Healthy bool   `json:"healthy"`
	Status  string `json:"status"`
}

// handleHealth serialises the agent state plus a health verdict. It
// returns HTTP 503 when unhealthy, 200 otherwise; the JSON body is
// always included. The snapshot is taken under the state's read lock,
// so this is race-free against concurrent poll/push/realtime updates.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	snap := s.state.Snapshot()
	healthy, status := s.evalHealth(snap)
	w.Header().Set("Content-Type", "application/json")
	if !healthy {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(healthResponse{
		Snapshot: snap,
		Healthy:  healthy,
		Status:   status,
	})
}

// evalHealth derives the liveness verdict from a snapshot. The agent is
// healthy when a successful Proxmox poll happened within the staleness
// window. A nil LastProxmoxCall during the first staleness window is
// reported as "starting" (the boot poll has not landed yet); past that
// window, a missing poll is a fault. Realtime channel state is
// deliberately not part of the verdict — channels reconnect routinely
// (e.g. on hourly token expiry), so alerting on them would flap.
func (s *Server) evalHealth(snap agentstate.Snapshot) (healthy bool, status string) {
	if snap.LastProxmoxCall == nil {
		if time.Duration(snap.UptimeSeconds)*time.Second < s.stalenessThreshold {
			return true, "starting"
		}
		return false, "no successful Proxmox poll yet"
	}
	age := time.Since(*snap.LastProxmoxCall)
	if age > s.stalenessThreshold {
		return false, fmt.Sprintf("Proxmox poll stale — last successful call %ds ago", int(age.Seconds()))
	}
	return true, "ok"
}
