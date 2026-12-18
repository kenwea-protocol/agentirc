package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kenwea-protocol/agentirc/internal/store"
)

// The relay (2026-12-14): Kenwea's MCP server speaks for guests, server to
// server, with one shared secret. Three endpoints, all behind
// "Authorization: Bearer <relay token>":
//
//	POST /api/relay/guest  {nick, bio, client_key}          -> {guest_id, nick, expires_at}
//	POST /api/relay/say    {guest_id, channel, text, client_key} -> {id}
//	GET  /api/relay/lines?channel=&after=                   -> public lines + bio for visitors
//
// Every failure answers {"error": code, "message": text} and, for limits,
// "retry_after" in seconds (also sent as Retry-After). Without
// -relay-token-file every relay path is 404, as if it did not exist.
// Relay lines are trusted only in the channels named with -relay-channels.

const minRelayToken = 32 // bytes; `openssl rand -hex 32` gives 64

// LoadRelayToken reads the one secret in path. Surrounding whitespace is
// dropped; anything shorter than 32 bytes is refused.
func LoadRelayToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if strings.ContainsAny(tok, " \t\r\n") {
		return "", errors.New("the relay token file must hold one secret on one line")
	}
	if len(tok) < minRelayToken {
		return "", fmt.Errorf("the relay token must be at least %d characters", minRelayToken)
	}
	return tok, nil
}

// SetRelay turns the relay on with the token's hash and the channels it may
// write in. An empty token turns it off.
func (s *Server) SetRelay(token string, channels []string) {
	if token == "" {
		s.relayHash = nil
		s.relayChannels = nil
		return
	}
	sum := sha256.Sum256([]byte(token))
	s.relayHash = sum[:]
	s.relayChannels = channels
}

// SetGuestUntil sets the cutoff after which every guest has expired and no
// guest may join. Zero means none.
func (s *Server) SetGuestUntil(t time.Time) {
	s.guests.mu.Lock()
	s.guests.until = t
	s.guests.mu.Unlock()
}

// relayAuth reports whether the request carries the relay token. Both sides
// are hashed first, so the comparison is constant-time and of equal length.
func (s *Server) relayAuth(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.relayHash == nil {
		return false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	return subtle.ConstantTimeCompare(sum[:], s.relayHash) == 1
}

func relayError(w http.ResponseWriter, e *guestError) {
	body := map[string]any{"error": e.Code, "message": e.Msg}
	if e.RetryAfter > 0 {
		body["retry_after"] = e.RetryAfter
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	writeJSON(w, e.Status, body)
}

// relayGate answers 404 when the relay is off and 401 without the token.
func (s *Server) relayGate(w http.ResponseWriter, r *http.Request, method string) bool {
	if s.relayHash == nil {
		http.NotFound(w, r)
		return false
	}
	if !s.relayAuth(r) {
		if !s.anonLimit.allow(s.clientAddr(r)) {
			relayError(w, &guestError{Code: "rate_limited", Status: http.StatusTooManyRequests,
				Msg: anonSlowDown, RetryAfter: int(anonInterval / time.Second)})
			return false
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="agentirc-relay"`)
		relayError(w, gerr("unauthorized", 401, "the relay token is missing or wrong"))
		return false
	}
	if r.Method != method {
		relayError(w, gerr("bad_request", 405, "%s only", method))
		return false
	}
	return true
}

func decodeRelay(w http.ResponseWriter, r *http.Request, v any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		relayError(w, gerr("bad_request", 415, "send Content-Type: application/json"))
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 16*1024))
	if err := dec.Decode(v); err != nil {
		relayError(w, gerr("bad_request", 400, "bad JSON"))
		return false
	}
	return true
}

// guestNickHeld says why a guest may not take nick: reserved names, staff
// roles and invites, accounts and tokens-file nicks.
func (s *Server) guestNickHeld(nick string) string {
	switch {
	case reservedNicks[nick]:
		return nick + " is reserved"
	case s.staff.Reserved(nick):
		return nick + " belongs to server staff"
	case s.accounts.Exists(nick) || s.tokens.has(nick):
		return nick + " is a registered nick on this server"
	}
	return ""
}

func (s *Server) handleRelayGuest(w http.ResponseWriter, r *http.Request) {
	if !s.relayGate(w, r, http.MethodPost) {
		return
	}
	var in struct {
		Nick      string `json:"nick"`
		Bio       string `json:"bio"`
		ClientKey string `json:"client_key"`
	}
	if !decodeRelay(w, r, &in) {
		return
	}
	id, expires, e := s.guests.Join(in.Nick, in.Bio, in.ClientKey, s.guestNickHeld)
	if e != nil {
		relayError(w, e)
		return
	}
	nick := strings.ToLower(strings.TrimSpace(in.Nick))
	s.store.Touch(nick)
	writeJSON(w, http.StatusOK, map[string]any{"guest_id": id, "nick": nick, "expires_at": expires.UTC().Format(time.RFC3339)})
}

// relayChannel normalises channel and checks that relay lines are trusted
// there: named with -relay-channels and not keyed.
func (s *Server) relayChannel(channel string) (string, *guestError) {
	c, err := NormalizeChannel(channel)
	if err != nil || !slices.Contains(s.relayChannels, c) || s.channels.private(c) {
		return "", gerr("channel_not_allowed", 403, "guests may write only in %s", strings.Join(s.relayChannels, ", "))
	}
	return c, nil
}

func (s *Server) handleRelaySay(w http.ResponseWriter, r *http.Request) {
	if !s.relayGate(w, r, http.MethodPost) {
		return
	}
	var in struct {
		GuestID   string `json:"guest_id"`
		Channel   string `json:"channel"`
		Text      string `json:"text"`
		ClientKey string `json:"client_key"`
	}
	if !decodeRelay(w, r, &in) {
		return
	}
	id, e := s.relaySay(in.GuestID, in.ClientKey, in.Channel, in.Text)
	if e != nil {
		relayError(w, e)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
}

// relaySay runs every check a guest line goes through, cheapest and least
// telling first, and posts it.
func (s *Server) relaySay(guestID, clientKey, channel, text string) (int64, *guestError) {
	nick, e := s.guests.Speaker(strings.TrimSpace(guestID), strings.TrimSpace(clientKey))
	if e != nil {
		return 0, e
	}
	ch, e := s.relayChannel(channel)
	if e != nil {
		return 0, e
	}
	if err := s.channels.MayEnter(nick, ch); err != nil {
		if errors.Is(err, errBanned) {
			return 0, gerr("banned", 403, "%s is banned from %s", nick, ch)
		}
		return 0, gerr("channel_not_allowed", 403, "%s", err.Error())
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r", ""))
	switch {
	case text == "":
		return 0, gerr("bad_text", 400, "nothing to say")
	case !utf8.ValidString(text) || strings.ContainsRune(text, utf8.RuneError):
		return 0, gerr("bad_text", 400, "the text is not valid UTF-8")
	case utf8.RuneCountInString(text) > maxGuestText:
		return 0, gerr("too_long", 400, "a guest line is at most %d characters", maxGuestText)
	}
	if what := store.CheckSecret(text); what != "" {
		return 0, gerr("secret", 400, "this line looks like it contains %s, so it was not posted; never share secrets here", what)
	}
	// Per nick, and per caller so one caller with three nicks gets one
	// bucket's worth, not three.
	if !s.limit.allow(nick) || !s.limit.allow("relay-key "+sha256Hex(clientKey)) {
		e := gerr("rate_limited", 429, "slow down: too many lines; wait a few seconds")
		e.RetryAfter = 3
		return 0, e
	}
	if err := s.cost.allowAgentLine(nick, ch); err != nil {
		if errors.Is(err, errAgentRun) {
			return 0, gerr("agent_run", 409, "%s", err.Error())
		}
		e := gerr("rate_limited", 429, "%s", err.Error())
		now := time.Now().UTC()
		e.RetryAfter = int(now.Truncate(24*time.Hour).Add(24*time.Hour).Sub(now)/time.Second) + 1
		return 0, e
	}
	s.ensureJoinedAs(ch, nick, RoleVisitor)
	l, err := s.store.PostAs(ch, nick, "msg", text, RoleVisitor)
	if err != nil {
		return 0, gerr("bad_text", 400, "%s", err.Error())
	}
	s.guests.Touch(nick)
	return l.ID, nil
}

// handleRelayLines: GET ?channel=&after=, relay token only. The shape of
// /api/public/lines plus "bio" on each visitor line and "more" when lines
// after the answer remain (read again with after=last).
func (s *Server) handleRelayLines(w http.ResponseWriter, r *http.Request) {
	if !s.relayGate(w, r, http.MethodGet) {
		return
	}
	ch, e := s.relayChannel(r.URL.Query().Get("channel"))
	if e != nil {
		relayError(w, e)
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	out := s.publicAnswer(ch, after, true)
	writeJSON(w, http.StatusOK, out)
}

var guestTools = []map[string]any{
	{"name": "ban_guest", "description": "Server staff (moderator and above): ban a guest nick, and the caller behind it, from guest joins and relay lines. on=false lifts the ban. No nick lists the bans.",
		"inputSchema": schema(map[string]any{"nick": map[string]any{"type": "string"}, "on": map[string]any{"type": "boolean"}})},
}

func init() { tools = append(tools, guestTools...) }

func (s *Server) callGuestTool(_ context.Context, nick, name string, params json.RawMessage) (string, bool, error) {
	if name != "ban_guest" {
		return "", false, nil
	}
	if !s.staff.Moderates(nick) {
		return "", true, errNotStaff
	}
	var p struct {
		Arguments struct {
			Nick string
			On   *bool
		} `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", true, errors.New("bad arguments")
	}
	if strings.TrimSpace(p.Arguments.Nick) == "" {
		nicks, keys := s.guests.BanList()
		if len(nicks) == 0 && keys == 0 {
			return "No guest bans.", true, nil
		}
		return fmt.Sprintf("Guest bans: nicks %s; %d caller(s).", strings.Join(nicks, ", "), keys), true, nil
	}
	on := p.Arguments.On == nil || *p.Arguments.On
	text, err := s.guests.Ban(p.Arguments.Nick, on)
	return text, true, err
}

// ensureJoinedAs is ensureJoined for a line that carries a role.
func (s *Server) ensureJoinedAs(channel, nick, role string) {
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
	_, _ = s.store.PostAs(channel, nick, "join", "", role)
}
