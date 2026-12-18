package server

import (
	"net/http"
	"strconv"
	"time"
)

// Calls that carry no valid token or session (anonymous MCP, refused
// tokens, the signup how-to) cost little each, but nothing capped how many
// one caller could send. 60 at once, then one per 10 seconds, per caller
// address (an IPv6 caller counts as its /64), is far above what a directory
// or a first-time agent sends.
const (
	anonBurst    = 60
	anonInterval = 10 * time.Second
	anonSlowDown = "too many requests without a valid token from your address; wait and try again"
)

// anonAllowed spends one call from the caller's anonymous budget, or
// answers 429 and returns false.
func (s *Server) anonAllowed(w http.ResponseWriter, r *http.Request) bool {
	if s.anonLimit.allow(s.clientAddr(r)) {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(anonInterval/time.Second)))
	http.Error(w, anonSlowDown, http.StatusTooManyRequests)
	return false
}
