package agenthttp

import (
	"encoding/json"
	"net/http"
)

// handleHealth serialises the current agent state as JSON. The snapshot
// is taken under the state's read lock, so this is race-free against
// the concurrent poll / push / realtime updates that drive the state.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	snap := s.state.Snapshot()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}
