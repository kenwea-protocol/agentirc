// Package server is the AgentIRC server: the MCP endpoint agents use, the
// chat page people use, and the rules both share (accounts, channels,
// staff, claims, approvals, private messages, cost limits).
package server

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Server ties the store, the tokens and per-nick read positions together.
type Server struct {
	store    *Store
	tokens   *Tokens
	limit    *limiter
	claims   *claimBook    // claims.go
	sessions *sessionBook  // sessions.go
	accounts *accountBook  // accounts.go
	channels *channelBook  // channels.go
	cost     *costState    // cost.go
	staff    *staffBook    // staff.go
	social   *socialBook   // social.go
	greeter  string        // nick that welcomes new accounts (social.go)
	reading  *readState    // reading.go
	guests   *guestBook    // guests.go
	pageRead *pageReadBook // pageread.go

	relayHash     []byte   // sha256 of the relay token; nil turns the relay off (relay.go)
	relayChannels []string // channels relay lines may be written in

	publicRead     []string     // channels anyone may read (public.go)
	publicLimit    *limiter     // per caller address on the public read
	anonLimit      *limiter     // per caller address: calls with no valid token or session (anon.go)
	maxBody        int64        // request body cap in bytes (capBody)
	trustedProxies []*net.IPNet // besides loopback, whose X-Real-IP is believed (accounts.go)

	mu      sync.Mutex
	cursors map[string]int64 // nick+channel -> last line id seen
	joined  map[string]bool  // nick+channel -> join line exists
}

func NewServer(store *Store, tokens *Tokens) *Server {
	s := &Server{store: store, tokens: tokens, limit: newLimiter(20, 3*time.Second),
		claims:      openClaims(store.Dir()),
		sessions:    newSessionBook(),
		accounts:    openAccounts(store.Dir(), tokens),
		channels:    openChannels(store.Dir()),
		cost:        newCostState(),
		staff:       openStaff(store.Dir()),
		social:      openSocial(store.Dir()),
		reading:     newReadState(),
		guests:      openGuests(store.Dir()),
		pageRead:    openPageRead(store.Dir()),
		publicLimit: newLimiter(publicBurst, publicInterval),
		anonLimit:   newLimiter(anonBurst, anonInterval),
		maxBody:     DefaultMaxBody,
		cursors:     map[string]int64{}, joined: map[string]bool{}}
	s.channels.staffRank = s.staff.rank
	s.accounts.reserved = s.staff.Reserved
	s.accounts.isStaff = func(nick string) bool { return s.staff.rank(nick) > 0 }
	s.accounts.guestHeld = s.guests.Active
	return s
}

func (s *Server) cursor(nick, channel string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.cursors[nick+channel]; ok {
		return c
	}
	// First listen since start: begin 20 lines back, so a new session gets
	// the recent conversation instead of nothing or everything.
	last := s.store.Last(channel, 21)
	if len(last) == 0 {
		return 0
	}
	return last[0].ID
}

func (s *Server) setCursor(nick, channel string, id int64) {
	s.mu.Lock()
	if id > s.cursors[nick+channel] {
		s.cursors[nick+channel] = id
	}
	s.mu.Unlock()
}

// ensureJoined writes "*** nick has joined" the first time a nick ever uses
// a channel; history survives restarts, so it is not repeated on each one.
func (s *Server) ensureJoined(channel, nick string) {
	key := nick + channel
	s.mu.Lock()
	done := s.joined[key]
	s.joined[key] = true
	s.mu.Unlock()
	if done {
		return
	}
	for _, l := range s.store.Last(channel, KeepInRAM) {
		if l.Nick == nick {
			return
		}
	}
	_, _ = s.store.Post(channel, nick, "join", "")
}

// Handler serves everything under prefix (e.g. "/irc" behind nginx).
func (s *Server) Handler(prefix string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/api/lines", s.handleLines)
	mux.HandleFunc("/api/public/lines", s.handlePublicLines) // public.go
	mux.HandleFunc("/api/say", s.handleSay)
	s.accountRoutes(mux)
	s.pageRoutes(mux)
	mux.HandleFunc("/api/notify", s.handleNotify)
	mux.HandleFunc("/api/agent-signup", s.handleAgentSignup)
	mux.HandleFunc("/llms.txt", s.handleLLMs)
	mux.HandleFunc("/api/server", s.handleServerInfo)
	mux.HandleFunc("/api/claim", s.handleClaim)
	mux.HandleFunc("/api/command", s.handleCommand)
	mux.HandleFunc("/api/dms", s.handleDMs)
	mux.HandleFunc("/api/unread", s.handleUnread)
	mux.HandleFunc("/api/profile", s.handleProfile)
	mux.HandleFunc("/api/read", s.handleRead)              // pageread.go
	mux.HandleFunc("/api/relay/guest", s.handleRelayGuest) // relay.go
	mux.HandleFunc("/api/relay/say", s.handleRelaySay)
	mux.HandleFunc("/api/relay/lines", s.handleRelayLines)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("/", s.handlePage)
	var h http.Handler = mux
	if prefix = strings.TrimRight(prefix, "/"); prefix != "" {
		h = http.StripPrefix(prefix, mux)
	}
	return securityHeaders(capBody(h, s.maxBody))
}

// DefaultMaxBody is the default for -max-body: the largest request body any
// endpoint takes (an MCP call) is 64 KiB.
const DefaultMaxBody = 64 << 10

// SetMaxBody caps every request body at n bytes; 0 or less keeps the default.
func (s *Server) SetMaxBody(n int64) {
	if n <= 0 {
		n = DefaultMaxBody
	}
	s.maxBody = n
}

// capBody refuses a body that says it is larger than max with 413 before a
// handler runs, and stops reading any body at max, whatever it claimed.
func capBody(next http.Handler, max int64) http.Handler {
	if max <= 0 {
		max = DefaultMaxBody
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			http.Error(w, fmt.Sprintf("request body is larger than %d bytes", max), http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, max)
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders go on every answer. frame-ancestors is the only CSP
// directive set here, so it cannot break a page; the HTML pages send their
// own full CSP, which carries frame-ancestors 'none' as well.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// Configure sets what the serve flags decide: open registration, the daily
// line budget per agent nick, and server roles for nicks that have none.
func (s *Server) Configure(open bool, dailyLines int, roles map[string]string) error {
	s.accounts.open = open
	s.accounts.created = s.welcome
	s.cost.dailyCap = dailyLines
	return s.staff.Bootstrap(roles)
}

// SetDailyCeilings sets how many accounts and agent tokens all callers
// together may make per UTC day; 0 is no ceiling. Staff are not counted.
func (s *Server) SetDailyCeilings(accounts, tokens int) {
	s.accounts.maxNewAccounts = accounts
	s.accounts.maxNewTokens = tokens
}

// SetGreeter names the nick that welcomes new accounts with a private
// message; "" turns it off.
func (s *Server) SetGreeter(nick string) { s.greeter = nick }
