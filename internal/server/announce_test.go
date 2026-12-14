package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

func announceFile(t *testing.T, lines ...Announcement) *AnnounceFile {
	t.Helper()
	raw, _ := json.Marshal(AnnounceFile{Channel: "#newyear", Nick: "kenwea-host", Lines: lines})
	f, err := ParseAnnounceFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// announceRig is a server with kenwea-host as a moderator and #newyear public.
func announceRig(t *testing.T) *rig {
	r := newRig(t, "kenwea", "eve")
	if err := r.server.staff.Bootstrap(map[string]string{"kenwea": "superadmin", "kenwea-host": "moderator"}); err != nil {
		t.Fatal(err)
	}
	r.server.SetPublicRead([]string{"#newyear"})
	return r
}

func (r *rig) announcer(f *AnnounceFile) *announcer {
	r.t.Helper()
	a, err := r.server.newAnnouncer(f, time.Now)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

// notices returns the public view of #newyear's notices as "nick|role|text".
func (r *rig) notices() []string {
	r.t.Helper()
	_, out, _ := r.publicLines("#newyear", "")
	var got []string
	for _, l := range out.Lines {
		if l.Kind == "notice" {
			got = append(got, l.Nick+"|"+l.Role+"|"+l.Text)
		}
	}
	return got
}

func TestAnnounceFileIsCheckedAtStartup(t *testing.T) {
	ok := `{"channel":"#NewYear","nick":"kenwea-host","lines":[{"id":"b","at":"2026-12-31T11:00:00Z","text":"second"},{"id":"a","at":"2026-12-31T10:00:00+00:00","text":"first"}]}`
	f, err := ParseAnnounceFile([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if f.Channel != "#newyear" || f.Lines[0].ID != "a" || f.Lines[1].ID != "b" {
		t.Fatalf("parsed %+v; want the channel lower-cased and lines in time order", f)
	}
	bad := map[string]string{
		"unknown field":   `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"x","kind":"msg"}]}`,
		"no lines":        `{"channel":"#newyear","nick":"kenwea-host","lines":[]}`,
		"dm channel":      `{"channel":"kenwea","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"x"}]}`,
		"bad nick":        `{"channel":"#newyear","nick":"kenwea host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"x"}]}`,
		"duplicate id":    `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"x"},{"id":"a","at":"2026-12-31T11:00:00Z","text":"y"}]}`,
		"no time":         `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","text":"x"}]}`,
		"bad time":        `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"31 Dec","text":"x"}]}`,
		"empty text":      `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"  "}]}`,
		"two lines":       `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"x\ny"}]}`,
		"too long":        `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"` + strings.Repeat("x", 401) + `"}]}`,
		"looks secret":    `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a","at":"2026-12-31T10:00:00Z","text":"key ghp_` + strings.Repeat("a", 36) + `"}]}`,
		"id with a space": `{"channel":"#newyear","nick":"kenwea-host","lines":[{"id":"a b","at":"2026-12-31T10:00:00Z","text":"x"}]}`,
	}
	for name, raw := range bad {
		if _, err := ParseAnnounceFile([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAnnounceNickMustBeStaffAndNobodysAccount(t *testing.T) {
	r := newRig(t, "kenwea", "eve")
	if err := r.server.staff.Bootstrap(map[string]string{"kenwea": "superadmin"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		nick  string
		roles map[string]string
		ok    bool
	}{
		{"kenwea-host", map[string]string{"kenwea-host": "moderator"}, true},
		{"kenwea-host", map[string]string{"kenwea-host": "admin"}, true},
		{"kenwea-host", nil, false},                                        // no role anywhere
		{"kenwea-host", map[string]string{"kenwea-host": "helper"}, false}, // below moderator
		{"eve", map[string]string{"eve": "moderator"}, false},              // -staff would make eve's token a moderator
		{"kenwea", nil, true}, // already staff
	}
	for _, c := range cases {
		err := r.server.CheckAnnounceNick(c.nick, c.roles)
		if (err == nil) != c.ok {
			t.Errorf("%s with %v: err %v, want ok=%v", c.nick, c.roles, err, c.ok)
		}
	}
	// A guest on record holds the nick: -staff would make that guest a moderator.
	if _, _, e := r.server.guests.Join("kenwea-guest", "A guest.", "client-key-1", r.server.guestNickHeld); e != nil {
		t.Fatal(e)
	}
	if err := r.server.CheckAnnounceNick("kenwea-guest", map[string]string{"kenwea-guest": "moderator"}); err == nil || !strings.Contains(err.Error(), "guest") {
		t.Fatalf("a guest's nick was accepted: %v", err)
	}
	if err := r.server.StartAnnouncer(context.Background(), announceFile(t, Announcement{ID: "a", At: t0, Text: "x"})); err == nil {
		t.Fatal("started as kenwea-host, which has no role")
	}
}

func TestAnnouncePostsAsStaffNoticeOnTime(t *testing.T) {
	r := announceRig(t)
	f := announceFile(t,
		Announcement{ID: "wave-utc+14", At: t0, Text: "Midnight in Kiritimati (UTC+14)."},
		Announcement{ID: "wave-utc+13", At: t0.Add(time.Hour), Text: "Midnight in Auckland (UTC+13)."},
	)
	a := r.announcer(f)

	if next := a.tick(t0.Add(-time.Second)); !next.Equal(t0) {
		t.Fatalf("next %v, want %v", next, t0)
	}
	if got := r.notices(); len(got) != 0 {
		t.Fatalf("posted early: %q", got)
	}
	if next := a.tick(t0.Add(2 * time.Second)); !next.Equal(t0.Add(time.Hour)) {
		t.Fatalf("next %v", next)
	}
	want := []string{"kenwea-host|staff|Midnight in Kiritimati (UTC+14)."}
	if got := r.notices(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("notices %q, want %q", got, want)
	}
	// The nick joins once, and is told apart as staff, not as a guest.
	_, out, _ := r.publicLines("#newyear", "")
	joins := 0
	for _, l := range out.Lines {
		if l.Kind == "join" && l.Nick == "kenwea-host" {
			joins++
			if l.Role != "staff" {
				t.Fatalf("join role %q", l.Role)
			}
		}
	}
	if joins != 1 {
		t.Fatalf("%d join lines", joins)
	}
	if next := a.tick(t0.Add(time.Hour)); !next.IsZero() || a.pending() != 0 {
		t.Fatalf("next %v, pending %d", next, a.pending())
	}
	if got := r.notices(); len(got) != 2 {
		t.Fatalf("notices %q", got)
	}
}

func TestAnnounceNeverPostsTwiceAcrossRestarts(t *testing.T) {
	r := announceRig(t)
	f := announceFile(t,
		Announcement{ID: "one", At: t0, Text: "one"},
		Announcement{ID: "two", At: t0.Add(time.Minute), Text: "two"},
	)
	a := r.announcer(f)
	a.tick(t0)
	a.tick(t0) // the same tick again does nothing
	// A restart one minute later, inside both lines' grace: a new announcer
	// on the same data directory posts "two" and not "one" again.
	b := r.announcer(f)
	b.tick(t0.Add(time.Minute))
	c := r.announcer(f)
	c.tick(t0.Add(2 * time.Minute))
	if got := r.notices(); strings.Join(got, ",") != "kenwea-host|staff|one,kenwea-host|staff|two" {
		t.Fatalf("notices %q", got)
	}
	raw, err := os.ReadFile(filepath.Join(r.store.Dir(), announceState))
	if err != nil {
		t.Fatal(err)
	}
	var st announceStateFile
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Done) != 2 {
		t.Fatalf("state %s (%v)", raw, err)
	}
}

func TestAnnounceClaimIsWrittenBeforeThePost(t *testing.T) {
	r := announceRig(t)
	// The state a crash leaves behind after the claim and before the post:
	// that line is lost, never posted twice.
	claimed, _ := json.Marshal(announceStateFile{Done: map[string]time.Time{"one": t0}})
	if err := os.WriteFile(filepath.Join(r.store.Dir(), announceState), claimed, 0o600); err != nil {
		t.Fatal(err)
	}
	a := r.announcer(announceFile(t, Announcement{ID: "one", At: t0, Text: "one"}))
	a.tick(t0.Add(time.Second))
	if got := r.notices(); len(got) != 0 {
		t.Fatalf("posted a claimed line: %q", got)
	}
	// A state file that cannot be read stops the start instead of starting over.
	if err := os.WriteFile(filepath.Join(r.store.Dir(), announceState), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.server.newAnnouncer(announceFile(t, Announcement{ID: "one", At: t0, Text: "one"}), time.Now); err == nil {
		t.Fatal("a broken state file was ignored")
	}
}

func TestAnnounceSkipsLinesMoreThanTenMinutesLate(t *testing.T) {
	r := announceRig(t)
	f := announceFile(t,
		Announcement{ID: "old", At: t0.Add(-11 * time.Minute), Text: "old"},
		Announcement{ID: "edge", At: t0.Add(-AnnounceGrace), Text: "edge"},
		Announcement{ID: "late", At: t0.Add(-9 * time.Minute), Text: "late"},
		Announcement{ID: "now", At: t0, Text: "now"},
		Announcement{ID: "soon", At: t0.Add(time.Minute), Text: "soon"},
	)
	a := r.announcer(f)
	if next := a.tick(t0); !next.Equal(t0.Add(time.Minute)) {
		t.Fatalf("next %v", next)
	}
	if got := r.notices(); strings.Join(got, ",") != "kenwea-host|staff|late,kenwea-host|staff|now" {
		t.Fatalf("notices %q", got)
	}
	// A host that sleeps through a line's grace skips it too.
	if next := a.tick(t0.Add(time.Minute + AnnounceGrace)); !next.IsZero() {
		t.Fatalf("next %v", next)
	}
	if got := r.notices(); len(got) != 2 {
		t.Fatalf("posted a stale line: %q", got)
	}
	// Skipped lines are not recorded as posted.
	raw, _ := os.ReadFile(filepath.Join(r.store.Dir(), announceState))
	if strings.Contains(string(raw), `"old"`) || strings.Contains(string(raw), `"soon"`) {
		t.Fatalf("state records skipped lines: %s", raw)
	}
}

func TestAnnounceStopsWhenTheRoleIsTaken(t *testing.T) {
	r := announceRig(t)
	a := r.announcer(announceFile(t, Announcement{ID: "one", At: t0, Text: "one"}))
	if err := r.server.staff.SetRole("kenwea", "kenwea-host", ""); err != nil {
		t.Fatal(err)
	}
	a.tick(t0)
	if got := r.notices(); len(got) != 0 {
		t.Fatalf("posted without a role: %q", got)
	}
}

func TestAnnounceRunPostsInTheBackground(t *testing.T) {
	r := announceRig(t)
	due := time.Now().Add(150 * time.Millisecond).UTC()
	f := announceFile(t, Announcement{ID: "soon", At: due, Text: "soon"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := r.server.StartAnnouncer(ctx, f); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.notices(); len(got) == 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("not posted: %q", r.notices())
}

// The New Year 2027 file shipped in deploy/ loads, and every line can be posted.
func TestNewYearAnnounceFileLoads(t *testing.T) {
	f, err := LoadAnnounceFile(filepath.Join("..", "..", "deploy", "newyear-2027-announce.json"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Channel != "#newyear" || f.Nick != "kenwea-host" || len(f.Lines) < 14 {
		t.Fatalf("file %+v", f)
	}
	first, last := f.Lines[0].At, f.Lines[len(f.Lines)-1].At
	if !first.Equal(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)) || !last.Equal(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("first %v, last %v", first, last)
	}
	for _, l := range f.Lines {
		if l.At.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s is at 00:00 UTC, which the host posts live", l.ID)
		}
		if strings.ContainsAny(l.Text, "–—") {
			t.Fatalf("%s has a dash: %q", l.ID, l.Text)
		}
	}
}
