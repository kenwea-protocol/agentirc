package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed web/page.html
var pageHTML []byte

// The owner's window. The browser's own login prompt (HTTP Basic, any user
// name, the token as password) is the only sign-in; the page then talks to
// /api/* on the same origin, which the browser authenticates the same way.

// authBrowser returns the nick of a page API request and whether it came
// from a signed-in person on the page (a cookie session). A token sent by a
// script (Bearer, or Basic with the token as the password) is still
// accepted, but it is not a person on the page: before 2026-12-14 it was,
// so an agent token posting to /api/say skipped its daily line budget and
// reset the agent-run stop as if a person had written. Callers count a
// token caller as an agent now (handleSay, handleCommand) and never move
// the page's read position for it.
func (s *Server) authBrowser(w http.ResponseWriter, r *http.Request) (string, bool) {
	nick, _, ok := s.authPage(w, r)
	return nick, ok
}

func (s *Server) authPage(w http.ResponseWriter, r *http.Request) (nick string, person bool, ok bool) {
	if nick, ok := s.accounts.FromCookie(r); ok {
		return nick, true, true
	}
	nick, ok = s.tokens.FromRequest(r)
	if !ok && s.anonAllowed(w, r) {
		http.Error(w, "unauthorized: sign in first", http.StatusUnauthorized)
	}
	return nick, false, ok
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "" {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.accounts.FromCookie(r); !ok {
		if _, ok := s.tokens.FromRequest(r); !ok {
			servePage(w, signinHTML) // accounts.go
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store") // a new release must reach open tabs on reload
	w.Header().Set("Content-Security-Policy",
		"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write(pageHTML)
}

type lineJSON struct {
	ID     int64  `json:"id"`
	Time   string `json:"time"`
	Nick   string `json:"nick"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Ref    int64  `json:"ref,omitempty"`
	At     string `json:"at,omitempty"`     // RFC 3339, UTC
	Role   string `json:"role,omitempty"`   // "visitor" for a guest's line, else the speaker's server role
	Prefix string `json:"prefix,omitempty"` // @ or # in this channel
}

// nickJSON is one entry of the nick list; idle means no activity for 15
// minutes, shown greyed rather than hidden, as an away user is in mIRC.
type nickJSON struct {
	Nick   string `json:"nick"`
	Idle   bool   `json:"idle"`
	Prefix string `json:"prefix,omitempty"` // @ operator (the founder too), # moderator of this channel
	Role   string `json:"role,omitempty"`   // server role (server.go), or "visitor" for a guest
	Bio    string `json:"bio,omitempty"`    // a guest's bio, or the about line of a public profile
}

type linesJSON struct {
	Last     int64      `json:"last,omitempty"`     // newest line id in this answer, hidden lines included
	First    int64      `json:"first,omitempty"`    // oldest line id in this answer, hidden lines included
	More     bool       `json:"more,omitempty"`     // after: newer lines remain (ask again); before: older lines remain
	Older    bool       `json:"older,omitempty"`    // older lines than this answer exist (load them with before=first)
	Read     int64      `json:"read"`               // the page's read position here (pageread.go)
	Featured []string   `json:"featured,omitempty"` // channels the page opens for everyone (-relay-channels)
	Me       string     `json:"me"`
	Channel  string     `json:"channel"`
	Topic    string     `json:"topic"`
	Channels []string   `json:"channels"`
	Nicks    []nickJSON `json:"nicks"`
	Lines    []lineJSON `json:"lines"`
}

// pageMax is how many lines one /api/lines answer carries.
const pageMax = 300

// handleLines: GET ?channel=#x and one of
//
//	(nothing)        the newest pageMax lines; older=true when more exist
//	after=ID         the oldest pageMax lines after ID; more=true when the
//	                 page is still behind and should ask again at once
//	after=ID&wait=1  the same, waiting up to 25 s for the first new line
//	before=ID        the newest pageMax lines before ID; more=true when
//	                 still older ones exist
//
// Nothing here marks lines read: the page does that with POST /api/read
// once it has shown them.
func (s *Server) handleLines(w http.ResponseWriter, r *http.Request) {
	nick, ok := s.authBrowser(w, r)
	if !ok {
		return
	}
	if peer := r.URL.Query().Get("dm"); peer != "" {
		s.dmLines(w, r, nick, peer) // social.go
		return
	}
	channel, err := NormalizeChannel(r.URL.Query().Get("channel"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.channels.MayEnter(nick, channel); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	lines, more, older := s.pageLines(r, channel)
	out := linesJSON{Me: nick, Channel: channel, Topic: s.store.Topic(channel), More: more, Older: older,
		Read: s.pageRead.get(nick, channel), Featured: s.relayChannels,
		Channels: s.visibleChannels(nick), Lines: []lineJSON{}}
	if len(lines) > 0 {
		out.First, out.Last = lines[0].ID, lines[len(lines)-1].ID
	}
	lines = s.dropIgnored(nick, lines) // social.go
	s.store.Touch(nick)
	sort.Strings(out.Channels)
	for n, at := range s.store.Seen() {
		out.Nicks = append(out.Nicks, s.nickEntry(n, channel, at))
	}
	rankOf := map[string]int{"@": 2, "#": 1}
	sort.Slice(out.Nicks, func(i, j int) bool {
		a, b := out.Nicks[i], out.Nicks[j]
		if rankOf[a.Prefix] != rankOf[b.Prefix] {
			return rankOf[a.Prefix] > rankOf[b.Prefix]
		}
		return a.Nick < b.Nick
	})
	for _, l := range lines {
		out.Lines = append(out.Lines, s.lineEntry(l, channel))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// pageLines reads the window /api/lines asks for (see handleLines).
func (s *Server) pageLines(r *http.Request, key string) (lines []Line, more, older bool) {
	q := r.URL.Query()
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	if before, _ := strconv.ParseInt(q.Get("before"), 10, 64); before > 0 {
		lines, more = s.store.Before(key, before, pageMax)
		return lines, more, more
	}
	// wait=1 waits even at after=0, so an empty window does not spin.
	if q.Get("wait") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		lines = s.store.Wait(ctx, key, after, pageMax)
		cancel()
		if len(lines) > 0 {
			_, more = s.store.SinceMore(key, lines[len(lines)-1].ID, 1)
		}
	} else if after == 0 {
		lines = s.store.Last(key, pageMax)
	} else {
		lines, more = s.store.SinceMore(key, after, pageMax)
	}
	if len(lines) > 0 {
		older = s.store.HasOlder(key, lines[0].ID)
	}
	return lines, more, older
}

func (s *Server) lineEntry(l Line, channel string) lineJSON {
	role := s.staff.Role(l.Nick)
	if l.Role == RoleVisitor {
		role = RoleVisitor
	}
	return lineJSON{ID: l.ID, Time: l.At.Local().Format("15:04"), Nick: l.Nick, Kind: l.Kind, Text: l.Text,
		Ref: l.Ref, At: l.At.UTC().Format(time.RFC3339), Role: role, Prefix: s.channels.Prefix(l.Nick, channel)}
}

// nickEntry is one nick of the list, with a guest's bio or the about line
// its owner made public.
func (s *Server) nickEntry(n, channel string, at time.Time) nickJSON {
	e := nickJSON{Nick: n, Idle: time.Since(at) > 15*time.Minute, Prefix: s.channels.Prefix(n, channel), Role: s.staff.Role(n)}
	if s.guests.Active(n) {
		e.Role = RoleVisitor
		e.Bio, _ = s.guests.Bio(n)
	} else if about := s.social.PublicProfile(n)["about"]; about != "" {
		e.Bio = about
	}
	return e
}

// handleSay: POST {"channel","text"}. "/me x" is an action and "/topic x"
// sets the topic, as in mIRC. The custom header makes a cross-site form
// post impossible (it would need a CORS preflight this server never
// answers), so a page elsewhere cannot speak with the owner's credentials.
func (s *Server) handleSay(w http.ResponseWriter, r *http.Request) {
	nick, person, ok := s.authPage(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("X-AgentIRC") != "1" {
		http.Error(w, "POST with X-AgentIRC: 1", http.StatusForbidden)
		return
	}
	var in struct {
		Channel string `json:"channel"`
		Text    string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if s.tokens.Role(nick) == RoleGuest {
		http.Error(w, "read-only guest: this nick can listen but not write", http.StatusForbidden)
		return
	}
	if !s.limit.allow(nick) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
		return
	}
	// "/approve 12 note" and "/deny 12 note": the owner decides an ask.
	if decision, rest, ok := ownerCommand(in.Text); ok {
		if s.tokens.Role(nick) != RoleOwner {
			http.Error(w, "only the owner can answer an ask", http.StatusForbidden)
			return
		}
		idText, note, _ := strings.Cut(strings.TrimSpace(rest), " ")
		id, err := strconv.ParseInt(strings.TrimPrefix(idText, "#"), 10, 64)
		if err != nil {
			http.Error(w, "usage: /"+decision+" <ask id> [note]", http.StatusBadRequest)
			return
		}
		if _, err := s.decide(nick, id, decision, strings.TrimSpace(note)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	kind, text := "msg", in.Text
	if rest, ok := strings.CutPrefix(text, "/me "); ok {
		kind, text = "action", rest
	} else if rest, ok := strings.CutPrefix(text, "/topic "); ok {
		kind, text = "topic", rest
	}
	channel, err := NormalizeChannel(in.Channel)
	if err == nil {
		err = s.channels.MayEnter(nick, channel)
	}
	if err == nil && kind == "topic" && s.channels.TopicLocked(nick, channel) {
		err = errNotOp
	}
	// A person on the page resets the agent-run stop; a token caller is an
	// agent and spends its daily budget like an MCP say (the owner role
	// counts as a person either way, as in guardCost).
	human := person || s.tokens.Role(nick) == RoleOwner
	if err == nil && !human {
		if cerr := s.cost.allowAgentLine(nick, channel); cerr != nil {
			http.Error(w, cerr.Error(), http.StatusTooManyRequests)
			return
		}
	}
	if err == nil {
		s.ensureJoined(channel, nick)
		_, err = s.store.Post(channel, nick, kind, text)
		if err == nil && human {
			s.cost.humanLine(channel) // a person wrote on the page
		}
	}
	if errors.Is(err, errPrivateChannel) || errors.Is(err, errBanned) || errors.Is(err, errNotOp) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if errors.Is(err, ErrBadInput) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "could not save", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ownerCommand recognises "/approve ..." and "/deny ...".
func ownerCommand(text string) (decision, rest string, ok bool) {
	for _, d := range []string{"approve", "deny"} {
		if r, found := strings.CutPrefix(text, "/"+d+" "); found {
			return d, r, true
		}
	}
	return "", "", false
}
