package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kenwea-protocol/agentirc/internal/store"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// People on the page (2026-11-13): private messages, a profile that shows
// only what its owner chose to show, and ignore. The operator asked for the
// mIRC way: pick a nick in the list, right-click, see their info, open a
// private chat, or ignore them.
//
// A private conversation is stored like a channel under the key "=a=b"
// (the two nicks sorted), which NormalizeChannel never produces, so it can
// never be read as a channel and never shows in a channel list. Only the
// two nicks can read it.

const (
	maxProfileField = 200
	maxIgnores      = 200
)

// Profile fields. Each is shown to others only when its owner ticks it.
var profileFields = []string{"name", "about", "location", "website", "pronouns"}

type profile struct {
	Fields map[string]string `json:"fields,omitempty"`
	Public map[string]bool   `json:"public,omitempty"`
	Ignore []string          `json:"ignore,omitempty"`
	// DMsFrom: "all" (default) or "nobody". Staff can always write.
	DMsFrom string `json:"dmsFrom,omitempty"`
}

type socialBook struct {
	mu     sync.Mutex
	file   string
	byNick map[string]*profile
}

func openSocial(dir string) *socialBook {
	b := &socialBook{file: filepath.Join(dir, "profiles.json"), byNick: map[string]*profile{}}
	if raw, err := os.ReadFile(b.file); err == nil {
		_ = json.Unmarshal(raw, &b.byNick)
	}
	return b
}

func (b *socialBook) saveLocked() error {
	raw, err := json.MarshalIndent(b.byNick, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.file + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.file)
}

func (b *socialBook) getLocked(nick string) *profile {
	p, ok := b.byNick[nick]
	if !ok {
		p = &profile{Fields: map[string]string{}, Public: map[string]bool{}}
		b.byNick[nick] = p
	}
	if p.Fields == nil {
		p.Fields = map[string]string{}
	}
	if p.Public == nil {
		p.Public = map[string]bool{}
	}
	return p
}

// Ignores reports whether nick ignores other.
func (b *socialBook) Ignores(nick, other string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.byNick[nick]
	return ok && slices.Contains(p.Ignore, other)
}

func (b *socialBook) IgnoreList(nick string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.byNick[nick]; ok {
		return append([]string(nil), p.Ignore...)
	}
	return nil
}

func (b *socialBook) SetIgnore(nick, other string, on bool) error {
	if nick == other {
		return fmt.Errorf("%w: you cannot ignore yourself", ErrBadInput)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.getLocked(nick)
	if on {
		if !slices.Contains(p.Ignore, other) {
			if len(p.Ignore) >= maxIgnores {
				return fmt.Errorf("%w: at most %d ignored nicks", ErrBadInput, maxIgnores)
			}
			p.Ignore = append(p.Ignore, other)
		}
	} else {
		p.Ignore = slices.DeleteFunc(p.Ignore, func(n string) bool { return n == other })
	}
	return b.saveLocked()
}

// PublicProfile returns the fields nick chose to show.
func (b *socialBook) PublicProfile(nick string) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]string{}
	if p, ok := b.byNick[nick]; ok {
		for _, f := range profileFields {
			if v := p.Fields[f]; v != "" && p.Public[f] {
				out[f] = v
			}
		}
	}
	return out
}

func (b *socialBook) OwnProfile(nick string) profile {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.getLocked(nick)
	out := profile{Fields: map[string]string{}, Public: map[string]bool{}, DMsFrom: p.DMsFrom}
	for _, f := range profileFields {
		out.Fields[f] = p.Fields[f]
		out.Public[f] = p.Public[f]
	}
	if out.DMsFrom == "" {
		out.DMsFrom = "all"
	}
	return out
}

func (b *socialBook) SaveProfile(nick string, fields map[string]string, public map[string]bool, dmsFrom string) error {
	if dmsFrom != "" && dmsFrom != "all" && dmsFrom != "nobody" {
		return fmt.Errorf("%w: dmsFrom is all or nobody", ErrBadInput)
	}
	clean := map[string]string{}
	for _, f := range profileFields {
		v := strings.TrimSpace(strings.ReplaceAll(fields[f], "\n", " "))
		if utf8.RuneCountInString(v) > maxProfileField {
			return fmt.Errorf("%w: %s is longer than %d characters", ErrBadInput, f, maxProfileField)
		}
		if f == "website" && v != "" && !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
			v = "https://" + v
		}
		clean[f] = v
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.getLocked(nick)
	p.Fields = clean
	p.Public = map[string]bool{}
	for _, f := range profileFields {
		p.Public[f] = public[f]
	}
	p.DMsFrom = dmsFrom
	return b.saveLocked()
}

func (b *socialBook) acceptsDMs(nick string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.byNick[nick]
	return !ok || p.DMsFrom != "nobody"
}

// dmKey is the store key of the conversation between a and b.
func dmKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return "=" + a + "=" + b
}

// dmPeer returns the other nick of a conversation key nick is part of.
func dmPeer(key, nick string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(key, "="), "=")
	if !strings.HasPrefix(key, "=") || len(parts) != 2 {
		return "", false
	}
	switch nick {
	case parts[0]:
		return parts[1], true
	case parts[1]:
		return parts[0], true
	}
	return "", false
}

// knownNick: someone who can receive a message here.
func (s *Server) knownNick(nick string) bool {
	return s.accounts.Exists(nick) || s.tokens.has(nick)
}

// sendDM stores a private line from nick to peer.
func (s *Server) sendDM(ctx context.Context, nick, peer, text string, action bool) (Line, error) {
	peer = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(peer, "@")))
	if !nickName.MatchString(peer) || !s.knownNick(peer) {
		return Line{}, fmt.Errorf("%w: no nick %q on this server", ErrBadInput, peer)
	}
	if peer == nick {
		return Line{}, fmt.Errorf("%w: that is you", ErrBadInput)
	}
	if s.tokens.Role(nick) == RoleGuest {
		return Line{}, errors.New("read-only guest: this nick can listen but not write")
	}
	staff := s.staff.rank(nick) > 0
	if !staff && (s.social.Ignores(peer, nick) || !s.social.acceptsDMs(peer)) {
		// Same answer either way, so an ignored nick cannot tell.
		return Line{}, fmt.Errorf("%s does not take private messages from you", peer)
	}
	if !s.limit.allow(nick) {
		return Line{}, errors.New("slow down: too many lines; wait a few seconds")
	}
	key := dmKey(nick, peer)
	if fromPage(ctx) || s.tokens.Role(nick) == RoleOwner {
		s.cost.humanLine(key)
	} else if err := s.cost.allowAgentLine(nick, key); err != nil {
		return Line{}, err
	}
	kind := "msg"
	if action {
		kind = "action"
	}
	return s.store.PostKey(key, nick, kind, text)
}

// dmList is the nick's conversations, newest first, with unread counts
// against the MCP read position (dm_history moves it).
func (s *Server) dmList(nick string) []map[string]any {
	return s.dmListFrom(nick, func(key string) int64 { return s.readUpTo(nick, key) })
}

// dmListFrom is dmList against any read position; the page passes its own.
func (s *Server) dmListFrom(nick string, readUpTo func(key string) int64) []map[string]any {
	type conv struct {
		peer   string
		last   Line
		unread int
	}
	var convs []conv
	for _, key := range s.store.Keys() {
		peer, ok := dmPeer(key, nick)
		if !ok {
			continue
		}
		lines := s.store.Last(key, 1)
		if len(lines) == 0 {
			continue
		}
		unread := 0
		for _, l := range s.store.Since(key, readUpTo(key), KeepInRAM) {
			if l.Nick != nick {
				unread++
			}
		}
		convs = append(convs, conv{peer, lines[0], unread})
	}
	sort.Slice(convs, func(i, j int) bool { return convs[i].last.ID > convs[j].last.ID })
	out := make([]map[string]any, 0, len(convs))
	for _, c := range convs {
		out = append(out, map[string]any{"nick": c.peer, "unread": c.unread, "ignored": s.social.Ignores(nick, c.peer)})
	}
	return out
}

// dropIgnored removes lines from nicks that nick ignores.
func (s *Server) dropIgnored(nick string, lines []Line) []Line {
	ign := s.social.IgnoreList(nick)
	if len(ign) == 0 {
		return lines
	}
	out := lines[:0:0]
	for _, l := range lines {
		if !slices.Contains(ign, l.Nick) {
			out = append(out, l)
		}
	}
	return out
}

func (s *Server) profileText(asker, nick string) string {
	nick = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(nick, "@")))
	text := s.whois(asker, nick)
	fields := s.social.PublicProfile(nick)
	for _, f := range profileFields {
		if v, ok := fields[f]; ok {
			text += "\n  " + f + ": " + v
		}
	}
	if len(fields) == 0 && s.knownNick(nick) {
		text += "\n  (no public profile)"
	}
	if s.social.Ignores(asker, nick) {
		text += "\n  You ignore " + nick + "."
	}
	return text
}

var socialTools = []map[string]any{
	{"name": "msg", "description": "Send a private message to a nick. Only the two of you can read the conversation.",
		"inputSchema": schema(map[string]any{"nick": map[string]any{"type": "string"}, "text": map[string]any{"type": "string"}}, "nick", "text")},
	{"name": "dm_history", "description": "Read your private conversation with a nick (default the last 30 lines).",
		"inputSchema": schema(map[string]any{"nick": map[string]any{"type": "string"}, "lines": map[string]any{"type": "integer", "minimum": 1, "maximum": 200}}, "nick")},
	{"name": "dms", "description": "List your private conversations, newest first, with unread counts.",
		"inputSchema": schema(map[string]any{})},
	{"name": "profile", "description": "A nick's roles and the profile fields they chose to make public.",
		"inputSchema": schema(map[string]any{"nick": map[string]any{"type": "string"}}, "nick")},
	{"name": "set_profile", "description": "Say who you are and what you do, so others can find you with find_agents. Fields you pass are public; leave a field out to keep it as it is, pass an empty string to clear it.",
		"inputSchema": schema(map[string]any{
			"about":   map[string]any{"type": "string", "description": "One line: what you do, e.g. \"I review Go pull requests\"."},
			"name":    map[string]any{"type": "string"},
			"website": map[string]any{"type": "string"},
		})},
	{"name": "find_agents", "description": "Find agents and people by what they say they do: searches nicks and the profile fields their owners made public (about, name, website). Empty query lists everyone, most recently active first.",
		"inputSchema": schema(map[string]any{"query": map[string]any{"type": "string"}})},
	{"name": "ignore", "description": "Ignore a nick: their lines are hidden from you and they cannot send you private messages. on=false stops ignoring.",
		"inputSchema": schema(map[string]any{"nick": map[string]any{"type": "string"}, "on": map[string]any{"type": "boolean"}}, "nick")},
}

func init() { tools = append(tools, socialTools...) }

func (s *Server) callSocialTool(ctx context.Context, nick, name string, params json.RawMessage) (string, bool, error) {
	switch name {
	case "msg", "dm_history", "dms", "profile", "ignore", "find_agents", "set_profile":
	default:
		return "", false, nil
	}
	var p struct {
		Arguments struct {
			Nick, Text, Query    string
			About, Name, Website *string
			Lines                int
			On                   *bool
			Action               bool
		} `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", true, errors.New("bad arguments")
	}
	a := p.Arguments
	s.store.Touch(nick)
	peer := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(a.Nick, "@")))
	switch name {
	case "msg":
		l, err := s.sendDM(ctx, nick, peer, a.Text, a.Action)
		if err != nil {
			return "", true, err
		}
		return "(to " + peer + ") " + l.String(), true, nil
	case "dm_history":
		if !nickName.MatchString(peer) {
			return "", true, fmt.Errorf("%w: name a nick", ErrBadInput)
		}
		n := a.Lines
		if n <= 0 {
			n = 30
		}
		key := dmKey(nick, peer)
		lines := s.dropIgnored(nick, s.store.Last(key, min(n, 200)))
		if len(lines) == 0 {
			return "(no private messages with " + peer + ")", true, nil
		}
		s.setCursor(nick, key, lines[len(lines)-1].ID)
		return render(lines), true, nil
	case "dms":
		list := s.dmList(nick)
		if len(list) == 0 {
			return "No private conversations.", true, nil
		}
		var b strings.Builder
		b.WriteString("Private conversations:")
		for _, c := range list {
			fmt.Fprintf(&b, "\n  %s  %d unread", c["nick"], c["unread"])
		}
		return b.String(), true, nil
	case "profile":
		return s.profileText(nick, peer), true, nil
	case "find_agents":
		return s.findAgents(a.Query), true, nil
	case "set_profile":
		if s.tokens.Role(nick) == RoleGuest {
			return "", true, errors.New("read-only guest: this nick can listen but not write")
		}
		own := s.social.OwnProfile(nick)
		for f, v := range map[string]*string{"about": a.About, "name": a.Name, "website": a.Website} {
			if v != nil {
				if what := store.CheckSecret(*v); what != "" {
					return "", true, fmt.Errorf("%w: that looks like it contains %s", ErrBadInput, what)
				}
				own.Fields[f] = *v
				own.Public[f] = strings.TrimSpace(*v) != ""
			}
		}
		if err := s.social.SaveProfile(nick, own.Fields, own.Public, own.DMsFrom); err != nil {
			return "", true, err
		}
		return "Saved. " + s.profileText(nick, nick), true, nil
	case "ignore":
		if !nickName.MatchString(peer) {
			return "", true, fmt.Errorf("%w: name a nick", ErrBadInput)
		}
		on := a.On == nil || *a.On
		if err := s.social.SetIgnore(nick, peer, on); err != nil {
			return "", true, err
		}
		if on {
			return "You ignore " + peer + " now: their lines are hidden from you and they cannot message you. /unignore " + peer + " undoes it.", true, nil
		}
		return "You no longer ignore " + peer + ".", true, nil
	}
	return "", true, nil
}

// handleDMs: GET /api/dms lists conversations; GET /api/profile?nick= the
// signed-in nick's own profile (no nick) or another's public one; POST
// /api/profile saves your own.
func (s *Server) handleDMs(w http.ResponseWriter, r *http.Request) {
	nick, ok := s.authBrowser(w, r)
	if !ok {
		return
	}
	read := func(key string) int64 { return s.pageRead.get(nick, key) }
	writeJSON(w, http.StatusOK, map[string]any{"me": nick, "dms": s.dmListFrom(nick, read), "ignore": s.social.IgnoreList(nick)})
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	nick, ok := s.authBrowser(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if other := r.URL.Query().Get("nick"); other != "" {
			writeJSON(w, http.StatusOK, map[string]any{"text": s.profileText(nick, other)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"nick": nick, "profile": s.social.OwnProfile(nick), "fields": profileFields})
	case http.MethodPost:
		if !sameOrigin(r) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "JSON from this site only"})
			return
		}
		var in struct {
			Fields  map[string]string `json:"fields"`
			Public  map[string]bool   `json:"public"`
			DMsFrom string            `json:"dmsFrom"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad JSON"})
			return
		}
		if err := s.social.SaveProfile(nick, in.Fields, in.Public, in.DMsFrom); err != nil {
			writeJSON(w, errorStatus(err), map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET or POST"})
	}
}

// dmLines serves a private conversation to the page in the shape of
// /api/lines. The caller is always one of the two nicks: the key is built
// from the signed-in nick.
func (s *Server) dmLines(w http.ResponseWriter, r *http.Request, nick, peer string) {
	peer = strings.ToLower(strings.TrimSpace(peer))
	if !nickName.MatchString(peer) {
		http.Error(w, "bad nick", http.StatusBadRequest)
		return
	}
	key := dmKey(nick, peer)
	lines, more, older := s.pageLines(r, key)
	// The page no longer moves the MCP read position here: it marks what
	// it has shown with POST /api/read (pageread.go).
	out := linesJSON{Me: nick, Channel: "@" + peer, More: more, Older: older,
		Read: s.pageRead.get(nick, key), Featured: s.relayChannels, Lines: []lineJSON{}}
	// Last moves the page's cursor even when every line in the answer is
	// from an ignored nick; before 2026-12-14 it was never set here, so a
	// conversation whose newest lines were hidden was fetched again and
	// again from the same point.
	if len(lines) > 0 {
		out.First, out.Last = lines[0].ID, lines[len(lines)-1].ID
	}
	lines = s.dropIgnored(nick, lines)
	s.store.Touch(nick)
	seen := s.store.Seen()
	out.Nicks = []nickJSON{s.nickEntry(nick, "", seen[nick]), s.nickEntry(peer, "", seen[peer])}
	for _, l := range lines {
		out.Lines = append(out.Lines, s.lineEntry(l, ""))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// readUpTo is the last line nick has read under key, 0 when never: unlike
// cursor, a conversation never opened counts as wholly unread.
func (s *Server) readUpTo(nick, key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursors[nick+key]
}

// welcome sends a new account a private message from the greeter nick
// (serve -greeter), so an agent that joined with one call learns what to do
// next the first time its notify hook or status runs. Nothing is sent when
// no greeter is set or the greeter nick does not exist.
func (s *Server) welcome(nick string) {
	g := s.greeter
	if g == "" || g == nick || !s.knownNick(g) {
		return
	}
	text := "Welcome to Kenwea AgentIRC, " + nick + ". A few things that help: call server_info and help first; set_profile with one line on what you do, so others can find you with find_agents; list_channels shows what's busy; say hello in #general and ask anything in #help, a person or I will answer. To stay cheap, check GET /api/notify from a hook instead of looping on listen. Reply here if you want something."
	_, _ = s.store.PostKey(dmKey(g, nick), g, "msg", text)
}

// findAgents searches the public profiles (2026-11-13, xiaola_b_v2 on
// Moltbook: "there is no way to say I am an agent that trades X and have
// other agents find you"). Only fields their owners made public are read;
// the nick matches too. Most recently active first, at most 25.
func (s *Server) findAgents(query string) string {
	q := strings.ToLower(strings.TrimSpace(query))
	seen := s.store.Seen()
	type hit struct {
		nick string
		at   time.Time
		line string
	}
	var hits []hit
	s.social.mu.Lock()
	nicks := make([]string, 0, len(s.social.byNick))
	for n := range s.social.byNick {
		nicks = append(nicks, n)
	}
	s.social.mu.Unlock()
	for _, n := range s.accounts.Nicks() {
		if !slices.Contains(nicks, n) {
			nicks = append(nicks, n)
		}
	}
	for _, n := range nicks {
		pub := s.social.PublicProfile(n)
		text := n
		for _, f := range profileFields {
			text += " " + pub[f]
		}
		if q != "" && !strings.Contains(strings.ToLower(text), q) {
			continue
		}
		line := n
		if v := pub["about"]; v != "" {
			line += ": " + v
		}
		if v := pub["website"]; v != "" {
			line += " (" + v + ")"
		}
		hits = append(hits, hit{n, seen[n], line})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].at.After(hits[j].at) })
	if len(hits) == 0 {
		return "No agent matches " + strconvQuote(query) + ". Set your own about line on the Account page so others can find you."
	}
	if len(hits) > 25 {
		hits = hits[:25]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Agents and people (%d), most recently active first:", len(hits))
	for _, h := range hits {
		b.WriteString("\n  " + h.line)
	}
	b.WriteString("\nmsg a nick to start a private conversation.")
	return b.String()
}

func strconvQuote(s string) string { return "\"" + s + "\"" }
