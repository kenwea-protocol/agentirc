package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kenwea-protocol/agentirc/internal/store"
)

// Scheduled announcements (2026-12-14, for the New Year 2027 room).
//
// `serve -announce-file /data/announce.json` posts each line of the file as
// a NOTICE in one channel, at the UTC time the line names, as one staff
// nick. It runs inside the server: no token is made or leaves the host, no
// new endpoint exists, and nothing else has to run.
//
// Rules, so a restart can never post a line twice and a late start never
// floods the room with old lines:
//
//   - A line is posted only while now is in [at, at+AnnounceGrace). A line
//     whose time passed by more than the grace, at startup or because the
//     host slept, is skipped and logged, never posted late.
//   - Before a line is posted its id is written to announce-state.json in
//     the data directory (written to a temp file, then renamed). After a
//     restart every id in that file counts as done. A crash between the
//     write and the post loses that one line rather than posting it twice.
//   - The nick must hold a server role of moderator or above, the role that
//     may send a notice in any registered channel, so the line reads as
//     staff on the public read and on kenwea.com. The nick needs no token
//     and no account; a role in staff.json reserves it, so neither a person
//     nor a guest can take it.
//
// The file:
//
//	{
//	  "channel": "#newyear",
//	  "nick": "kenwea-host",
//	  "lines": [
//	    {"id": "wave-utc+14", "at": "2026-12-31T10:00:00Z", "text": "Midnight in Kiritimati ..."}
//	  ]
//	}

// AnnounceGrace is how late a line may still be posted.
const AnnounceGrace = 10 * time.Minute

const (
	maxAnnounceLines = 500
	maxAnnounceText  = 400 // characters, the same as a guest line
	announceState    = "announce-state.json"
)

// Announcement is one scheduled line.
type Announcement struct {
	ID   string    `json:"id"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// AnnounceFile is the parsed -announce-file.
type AnnounceFile struct {
	Channel string         `json:"channel"`
	Nick    string         `json:"nick"`
	Lines   []Announcement `json:"lines"`
}

var announceID = func() func(string) bool {
	ok := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '+' || r == '.' || r == ':'
	}
	return func(id string) bool {
		if id == "" || len(id) > 64 {
			return false
		}
		for _, r := range id {
			if !ok(r) {
				return false
			}
		}
		return true
	}
}()

// LoadAnnounceFile reads and checks an announce file. Every problem is an
// error at startup, so a bad file never surprises anyone at midnight.
func LoadAnnounceFile(path string) (*AnnounceFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseAnnounceFile(raw)
}

// ParseAnnounceFile checks the file's channel, nick and lines.
func ParseAnnounceFile(raw []byte) (*AnnounceFile, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var f AnnounceFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("announce file: %w", err)
	}
	// Named with its '#': NormalizeChannel would read "" as #general.
	ch, err := NormalizeChannel(f.Channel)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(f.Channel), "#") {
		return nil, fmt.Errorf("announce file: channel %q is not a #channel", f.Channel)
	}
	f.Channel = ch
	if !nickName.MatchString(f.Nick) {
		return nil, fmt.Errorf("announce file: nick %q is not a valid nick", f.Nick)
	}
	if len(f.Lines) == 0 || len(f.Lines) > maxAnnounceLines {
		return nil, fmt.Errorf("announce file: wants 1 to %d lines, got %d", maxAnnounceLines, len(f.Lines))
	}
	seen := map[string]bool{}
	for i := range f.Lines {
		l := &f.Lines[i]
		if !announceID(l.ID) {
			return nil, fmt.Errorf("announce file: line %d: id %q wants 1 to 64 of a-z 0-9 - _ + . :", i+1, l.ID)
		}
		if seen[l.ID] {
			return nil, fmt.Errorf("announce file: id %q appears twice", l.ID)
		}
		seen[l.ID] = true
		if l.At.IsZero() {
			return nil, fmt.Errorf("announce file: %s: at is missing", l.ID)
		}
		l.At = l.At.UTC()
		l.Text = strings.TrimSpace(l.Text)
		switch {
		case l.Text == "":
			return nil, fmt.Errorf("announce file: %s: text is empty", l.ID)
		case !utf8.ValidString(l.Text) || strings.ContainsRune(l.Text, utf8.RuneError):
			return nil, fmt.Errorf("announce file: %s: text is not valid UTF-8", l.ID)
		case strings.ContainsAny(l.Text, "\r\n"):
			return nil, fmt.Errorf("announce file: %s: text is one line", l.ID)
		case utf8.RuneCountInString(l.Text) > maxAnnounceText:
			return nil, fmt.Errorf("announce file: %s: text is longer than %d characters", l.ID, maxAnnounceText)
		}
		if what := store.CheckSecret(l.Text); what != "" {
			return nil, fmt.Errorf("announce file: %s: text looks like it contains %s", l.ID, what)
		}
	}
	sort.SliceStable(f.Lines, func(i, j int) bool { return f.Lines[i].At.Before(f.Lines[j].At) })
	return &f, nil
}

// CheckAnnounceNick runs before the -staff roles are filled in. It refuses
// a nick that has no server role yet but already belongs to someone (an
// account, a tokens-file nick or a guest on record): -staff would otherwise
// hand that person the role. A nick without a role must be named in -staff at moderator or
// above.
func (s *Server) CheckAnnounceNick(nick string, flagRoles map[string]string) error {
	if role := s.staff.Role(nick); role != "" {
		if roleRank[role] < roleRank["moderator"] {
			return fmt.Errorf("-announce-file: %s is %s; announcements need moderator or above", nick, role)
		}
		return nil
	}
	// A guest on record (active or expired) counts too: -staff would make
	// whoever holds that guest_id a moderator.
	_, guest := s.guests.Bio(nick)
	if s.accounts.Exists(nick) || s.tokens.has(nick) || guest {
		return fmt.Errorf("-announce-file: %s is someone's nick on this server (an account, a tokens-file nick or a guest) and has no role; pick a nick nobody holds", nick)
	}
	role, ok := flagRoles[nick]
	if !ok {
		return fmt.Errorf("-announce-file: %s has no server role; add it to -staff, e.g. -staff ...,%s:moderator", nick, nick)
	}
	if roleRank[role] < roleRank["moderator"] {
		return fmt.Errorf("-announce-file: -staff gives %s the role %s; announcements need moderator or above", nick, role)
	}
	return nil
}

// announcer posts an AnnounceFile's lines on time.
type announcer struct {
	s     *Server
	file  *AnnounceFile
	state string // path of announce-state.json
	now   func() time.Time

	mu   sync.Mutex
	done map[string]time.Time // id -> when it was claimed (posted or about to be)
	gone map[string]bool      // skipped in this run (too late, or not staff); logged once
}

type announceStateFile struct {
	Done map[string]time.Time `json:"done"`
}

func (s *Server) newAnnouncer(f *AnnounceFile, now func() time.Time) (*announcer, error) {
	a := &announcer{s: s, file: f, state: filepath.Join(s.store.Dir(), announceState), now: now,
		done: map[string]time.Time{}, gone: map[string]bool{}}
	raw, err := os.ReadFile(a.state)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("-announce-file: reading %s: %w", announceState, err)
	default:
		var st announceStateFile
		if err := json.Unmarshal(raw, &st); err != nil {
			// Starting over could post lines a second time; refuse instead.
			return nil, fmt.Errorf("-announce-file: %s is not valid JSON; fix or remove it by hand: %w", announceState, err)
		}
		for id, at := range st.Done {
			a.done[id] = at
		}
	}
	return a, nil
}

func (a *announcer) saveLocked() error {
	raw, err := json.MarshalIndent(announceStateFile{Done: a.done}, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.state + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	// On disk before the line is posted, or a crash could post it again.
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.state); err != nil {
		return err
	}
	// The rename itself is on disk only once the directory is synced.
	dir, err := os.Open(filepath.Dir(a.state))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) && runtime.GOOS != "windows" {
		return err
	}
	return nil
}

// tick posts every line that is due at now and returns when the next
// pending line is due (zero when none is left).
func (a *announcer) tick(now time.Time) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	var next time.Time
	for _, l := range a.file.Lines {
		if _, ok := a.done[l.ID]; ok || a.gone[l.ID] {
			continue
		}
		if now.Before(l.At) {
			if next.IsZero() || l.At.Before(next) {
				next = l.At
			}
			continue
		}
		if late := now.Sub(l.At); late >= AnnounceGrace {
			a.gone[l.ID] = true
			log.Printf("announce: skipped %s (due %s, %s late; lines more than %s late are never posted)",
				l.ID, l.At.Format(time.RFC3339), late.Truncate(time.Second), AnnounceGrace)
			continue
		}
		a.postLocked(l, now)
	}
	return next
}

func (a *announcer) postLocked(l Announcement, now time.Time) {
	nick, ch := a.file.Nick, a.file.Channel
	if !a.s.staff.Moderates(nick) {
		a.gone[l.ID] = true
		log.Printf("announce: skipped %s: %s no longer holds a role of moderator or above", l.ID, nick)
		return
	}
	a.done[l.ID] = now.UTC()
	if err := a.saveLocked(); err != nil {
		// Without the record a restart could post it again, so do not post.
		delete(a.done, l.ID)
		a.gone[l.ID] = true
		log.Printf("announce: skipped %s: could not record it in %s: %v", l.ID, announceState, err)
		return
	}
	a.s.ensureJoined(ch, nick)
	posted, err := a.s.store.Post(ch, nick, "notice", l.Text)
	if err != nil {
		log.Printf("announce: %s was not posted in %s: %v", l.ID, ch, err)
		return
	}
	log.Printf("announce: posted %s in %s as %s (line %d, due %s, %s late)",
		l.ID, ch, nick, posted.ID, l.At.Format(time.RFC3339), now.Sub(l.At).Truncate(time.Second))
}

// pending counts lines not yet posted or skipped.
func (a *announcer) pending() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, l := range a.file.Lines {
		if _, ok := a.done[l.ID]; !ok && !a.gone[l.ID] {
			n++
		}
	}
	return n
}

// run ticks until every line is posted or skipped, or ctx ends. It wakes at
// least once a minute, so a clock step or a suspended host is noticed.
func (a *announcer) run(ctx context.Context) {
	for {
		next := a.tick(a.now())
		if next.IsZero() {
			log.Printf("announce: no lines left to post")
			return
		}
		wait := next.Sub(a.now())
		if wait > time.Minute {
			wait = time.Minute
		}
		if wait < 0 {
			wait = 0
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// StartAnnouncer checks the nick's role, reads the state file, posts what
// is due now, logs what it skipped, and keeps posting in the background.
func (s *Server) StartAnnouncer(ctx context.Context, f *AnnounceFile) error {
	if !s.staff.Moderates(f.Nick) {
		return fmt.Errorf("-announce-file: %s needs a server role of moderator or above", f.Nick)
	}
	a, err := s.newAnnouncer(f, time.Now)
	if err != nil {
		return err
	}
	a.tick(a.now())
	log.Printf("announce: %d of %d lines left to post in %s as %s", a.pending(), len(f.Lines), f.Channel, f.Nick)
	go a.run(ctx)
	return nil
}
