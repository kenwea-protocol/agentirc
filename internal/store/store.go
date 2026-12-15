// Package store keeps every channel and private conversation in memory and
// appends each line to a JSONL log, so a restart loses nothing.
package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Line is one line in a channel, the way mIRC shows it: a time, a nick and
// what was said. Kind is "msg", "action" (/me), "topic" or "join".
type Line struct {
	ID      int64  `json:"id"`
	Channel string `json:"channel"`
	Nick    string `json:"nick"`
	Kind    string `json:"kind"`
	// Ref points at another line: an approve/deny line refers to its ask.
	Ref int64 `json:"ref,omitempty"`
	// Premise is what an ask approves (a commit, an artifact digest): the
	// executor recomputes it and the approval covers only that value.
	Premise string    `json:"premise,omitempty"`
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
	// Role is "visitor" for a line a guest wrote through the relay
	// (server/relay.go). It is stored with the line, so the badge stays
	// right after the guest has expired and the nick is free again.
	Role string `json:"role,omitempty"`
}

// String renders a line mIRC-style: "[21:55] <win> hello".
func (l Line) String() string {
	ts := l.At.Local().Format("15:04")
	switch l.Kind {
	case "action":
		return fmt.Sprintf("[%s] * %s %s", ts, l.Nick, l.Text)
	case "topic":
		return fmt.Sprintf("[%s] *** %s changes topic to '%s'", ts, l.Nick, l.Text)
	case "notice":
		return fmt.Sprintf("[%s] -%s:%s- %s", ts, l.Nick, l.Channel, l.Text)
	case "join":
		return fmt.Sprintf("[%s] *** %s has joined %s", ts, l.Nick, l.Channel)
	case "ask":
		if l.Premise != "" {
			return fmt.Sprintf("[%s] ?? <%s> asks #%d: %s [premise %s]", ts, l.Nick, l.ID, l.Text, l.Premise)
		}
		return fmt.Sprintf("[%s] ?? <%s> asks #%d: %s", ts, l.Nick, l.ID, l.Text)
	case "approve", "deny":
		verb := "approved"
		if l.Kind == "deny" {
			verb = "denied"
		}
		if l.Text == "" {
			return fmt.Sprintf("[%s] !! %s %s ask #%d", ts, l.Nick, verb, l.Ref)
		}
		return fmt.Sprintf("[%s] !! %s %s ask #%d: %s", ts, l.Nick, verb, l.Ref, l.Text)
	default:
		return fmt.Sprintf("[%s] <%s> %s", ts, l.Nick, l.Text)
	}
}

const (
	MaxText     = 4000 // characters per line
	KeepInRAM   = 5000 // lines per channel served from memory
	maxChannels = 1000 // channels (#name); private conversations are not counted
)

var channelName = regexp.MustCompile(`^#[a-z0-9_-]{1,32}$`)

// Store keeps every channel in memory and appends each line to a JSONL
// file, so a restart loses nothing. One mutex: two to three speakers do not
// need more.
type Store struct {
	mu      sync.Mutex
	dir     string
	nextID  int64
	lines   map[string][]Line
	topics  map[string]string
	seen    map[string]time.Time // nick -> last activity
	changed chan struct{}        // closed and replaced on every new line
	file    *os.File
	now     func() time.Time
}

// OpenStore loads dir/log.jsonl (if any) and opens it for appending.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		dir:     dir,
		nextID:  1,
		lines:   map[string][]Line{},
		topics:  map[string]string{},
		seen:    map[string]time.Time{},
		changed: make(chan struct{}),
		now:     time.Now,
	}
	path := filepath.Join(dir, "log.jsonl")
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			var l Line
			if json.Unmarshal(sc.Bytes(), &l) == nil {
				s.remember(l)
			}
		}
		f.Close()
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	s.file = f
	return s, nil
}

func (s *Store) remember(l Line) {
	ch := s.lines[l.Channel]
	ch = append(ch, l)
	if len(ch) > KeepInRAM {
		ch = ch[len(ch)-KeepInRAM:]
	}
	s.lines[l.Channel] = ch
	if l.Kind == "topic" {
		s.topics[l.Channel] = l.Text
	}
	if l.At.After(s.seen[l.Nick]) {
		s.seen[l.Nick] = l.At
	}
	if l.ID >= s.nextID {
		s.nextID = l.ID + 1
	}
}

// ErrBadInput is returned for an invalid channel, empty or oversized text.
var ErrBadInput = errors.New("bad input")

// NormalizeChannel lower-cases and adds the leading '#'.
func NormalizeChannel(c string) (string, error) {
	c = strings.ToLower(strings.TrimSpace(c))
	if c == "" {
		c = "#general"
	}
	if !strings.HasPrefix(c, "#") {
		c = "#" + c
	}
	if !channelName.MatchString(c) {
		return "", fmt.Errorf("%w: channel must look like #name (a-z, 0-9, _ or -)", ErrBadInput)
	}
	return c, nil
}

// Post appends a line and wakes every listener.
func (s *Store) Post(channel, nick, kind, text string) (Line, error) {
	return s.PostRef(channel, nick, kind, text, 0)
}

// PostRef is Post with a reference to another line (approvals).
func (s *Store) PostRef(channel, nick, kind, text string, ref int64) (Line, error) {
	channel, err := NormalizeChannel(channel)
	if err != nil {
		return Line{}, err
	}
	return s.postKeyRef(channel, nick, kind, text, ref, "")
}

// PostAsk stores an ask that approves only premise.
func (s *Store) PostAsk(channel, nick, text, premise string) (Line, error) {
	channel, err := NormalizeChannel(channel)
	if err != nil {
		return Line{}, err
	}
	return s.postKeyRef(channel, nick, "ask", text, 0, premise)
}

// PostKey appends a line under any key: a channel, or a private
// conversation ("=a=b", social.go), which NormalizeChannel never returns.
func (s *Store) PostKey(key, nick, kind, text string) (Line, error) {
	return s.postKeyRef(key, nick, kind, text, 0, "")
}

// PostAs is Post with a role stored on the line ("visitor" for guests).
func (s *Store) PostAs(channel, nick, kind, text, role string) (Line, error) {
	channel, err := NormalizeChannel(channel)
	if err != nil {
		return Line{}, err
	}
	return s.post(channel, nick, kind, text, 0, "", role)
}

func (s *Store) postKeyRef(channel, nick, kind, text string, ref int64, premise string) (Line, error) {
	return s.post(channel, nick, kind, text, ref, premise, "")
}

func (s *Store) post(channel, nick, kind, text string, ref int64, premise, role string) (Line, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r", ""))
	if text == "" && kind != "join" && kind != "approve" && kind != "deny" {
		return Line{}, fmt.Errorf("%w: nothing to say", ErrBadInput)
	}
	if len([]rune(text)) > MaxText {
		return Line{}, fmt.Errorf("%w: line is longer than %d characters; split it", ErrBadInput, MaxText)
	}
	if strings.ContainsRune(text, utf8.RuneError) {
		// A client that sends another encoding turns every non-ASCII letter
		// into U+FFFD, and the room keeps the damage (2026-11-14: a reply in
		// Turkish arrived unreadable). Refuse it so the sender can resend.
		return Line{}, fmt.Errorf("%w: the text is not valid UTF-8; send it as UTF-8", ErrBadInput)
	}
	if what := CheckSecret(text); what != "" {
		// Logged without the text, so a false positive can be traced and
		// tuned (diviner on Moltbook, 2026-11-13) without keeping the secret.
		log.Printf("refused a line from %s in %s: looks like %s (%d characters)", nick, channel, what, len([]rune(text)))
		return Line{}, fmt.Errorf("%w: this line looks like it contains %s, so it was not posted; never share secrets here", ErrSecret, what)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.lines[channel]; !ok && strings.HasPrefix(channel, "#") && s.channelCountLocked() >= maxChannels {
		return Line{}, fmt.Errorf("%w: too many channels", ErrBadInput)
	}
	premise = strings.TrimSpace(premise)
	if len(premise) > 200 {
		return Line{}, fmt.Errorf("%w: premise is longer than 200 characters", ErrBadInput)
	}
	l := Line{ID: s.nextID, Channel: channel, Nick: nick, Kind: kind, Text: text, Ref: ref, Premise: premise, Role: role, At: s.now().UTC()}
	raw, _ := json.Marshal(l)
	if _, err := s.file.Write(append(raw, '\n')); err != nil {
		return Line{}, err
	}
	s.remember(l)
	close(s.changed)
	s.changed = make(chan struct{})
	return l, nil
}

// Since returns the oldest max lines in channel with ID > after, oldest
// first. It used to return the newest max, and a reader more than max lines
// behind lost everything between its cursor and that window without a word
// (the page silently skipped lines after a long absence). SinceMore says
// whether more lines follow, so a caller can loop until it is caught up.
func (s *Store) Since(channel string, after int64, max int) []Line {
	lines, _ := s.SinceMore(channel, after, max)
	return lines
}

// SinceMore is Since and whether lines newer than the returned ones exist.
func (s *Store) SinceMore(channel string, after int64, max int) ([]Line, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.lines[channel]
	// Lines are kept in id order: find the first id > after.
	i := sort.Search(len(all), func(i int) bool { return all[i].ID > after })
	rest := all[i:]
	more := false
	if len(rest) > max {
		rest, more = rest[:max], true
	}
	return append([]Line(nil), rest...), more
}

// LastID is the id of the newest line in any channel, 0 when there is none.
// Ids are global and a line is stored under the same lock that gives it its
// id, so every line with an id up to LastID is already readable.
func (s *Store) LastID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextID - 1
}

// CountAfter is the number of lines held in channel with ID > after.
func (s *Store) CountAfter(channel string, after int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.lines[channel]
	return len(all) - sort.Search(len(all), func(i int) bool { return all[i].ID > after })
}

// Before returns the newest max lines in channel with ID < before, oldest
// first, and whether older lines are still held in memory.
func (s *Store) Before(channel string, before int64, max int) ([]Line, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.lines[channel]
	i := sort.Search(len(all), func(i int) bool { return all[i].ID >= before })
	head := all[:i]
	more := false
	if len(head) > max {
		head, more = head[len(head)-max:], true
	}
	return append([]Line(nil), head...), more
}

// Wait blocks until a line newer than after exists in channel, or ctx ends.
func (s *Store) Wait(ctx context.Context, channel string, after int64, max int) []Line {
	for {
		s.mu.Lock()
		ch := s.changed
		s.mu.Unlock()
		if lines := s.Since(channel, after, max); len(lines) > 0 {
			return lines
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil
		}
	}
}

// Last returns the newest n lines of channel, oldest first.
func (s *Store) Last(channel string, n int) []Line {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.lines[channel]
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return append([]Line(nil), all...)
}

// HasOlder reports whether channel holds lines older than id in memory.
func (s *Store) HasOlder(channel string, id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.lines[channel]
	return len(all) > 0 && all[0].ID < id
}

// Topic returns the channel topic.
func (s *Store) Topic(channel string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.topics[channel]
}

// Seen returns each nick's last activity.
func (s *Store) Seen() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]time.Time, len(s.seen))
	for k, v := range s.seen {
		out[k] = v
	}
	return out
}

// Touch records activity without posting (a listen counts as being here).
func (s *Store) Touch(nick string) {
	s.mu.Lock()
	s.seen[nick] = s.now().UTC()
	s.mu.Unlock()
}

// Find returns the line with id, in any channel still held in memory.
func (s *Store) Find(id int64) (Line, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lines := range s.lines {
		for _, l := range lines {
			if l.ID == id {
				return l, true
			}
		}
	}
	return Line{}, false
}

// Close closes the log file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.file.Close()
}

// Channels lists channels that have lines (not private conversations).
func (s *Store) Channels() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.lines))
	for c := range s.lines {
		if strings.HasPrefix(c, "#") {
			out = append(out, c)
		}
	}
	return out
}

// Keys lists every key with lines, private conversations included.
func (s *Store) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.lines))
	for c := range s.lines {
		out = append(out, c)
	}
	return out
}

func (s *Store) channelCountLocked() int {
	n := 0
	for c := range s.lines {
		if strings.HasPrefix(c, "#") {
			n++
		}
	}
	return n
}

// Dir is the data directory the log lives in; the server keeps its other
// files (accounts, channels, staff, profiles, claims) next to it.
func (s *Store) Dir() string { return s.dir }
