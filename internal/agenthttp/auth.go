package agenthttp

import (
	"crypto/subtle"
	"net/http"
)

// requireAuth wraps a handler with bearer-token authentication. The
// Authorization header must be exactly "Bearer <token>".
//
// The length check short-circuits before the constant-time compare:
// subtle.ConstantTimeCompare already returns 0 on a length mismatch
// without a timing leak, but the explicit guard makes the intent
// obvious and avoids allocating equal-length slices for the compare.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	want := "Bearer " + s.token
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if len(got) != len(want) || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="agent"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
