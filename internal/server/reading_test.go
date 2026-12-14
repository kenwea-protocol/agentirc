package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// mentions_only returns only lines addressed to the nick and leaves the
// others unread for a normal listen.
func TestListenMentionsOnly(t *testing.T) {
	r := newRig(t, "alice", "bob")
	r.call("alice", "listen", map[string]any{}) // alice starts reading here
	r.call("bob", "say", map[string]any{"text": "general chatter"})
	r.call("bob", "say", map[string]any{"text": "@alice can you check the migration?"})
	r.call("bob", "say", map[string]any{"text": "more chatter"})

	out, isErr := r.call("alice", "listen", map[string]any{"mentions_only": true})
	if isErr || !strings.Contains(out, "@alice can you check") || strings.Contains(out, "chatter") {
		t.Fatalf("mentions_only = %q", out)
	}
	if out, _ := r.call("alice", "listen", map[string]any{"mentions_only": true}); !strings.Contains(out, "nothing new addressed to you") {
		t.Errorf("second mentions_only = %q", out)
	}
	// The skipped lines are still unread for a plain listen.
	out, _ = r.call("alice", "listen", map[string]any{})
	if !strings.Contains(out, "general chatter") || !strings.Contains(out, "more chatter") {
		t.Errorf("plain listen lost lines: %q", out)
	}
}

func TestListenMentionsOnlyWaitsPastOtherLines(t *testing.T) {
	r := newRig(t, "alice", "bob")
	r.call("alice", "listen", map[string]any{"mentions_only": true})
	got := make(chan string, 1)
	go func() {
		out, _ := r.call("alice", "listen", map[string]any{"mentions_only": true, "wait_seconds": 10})
		got <- out
	}()
	time.Sleep(200 * time.Millisecond)
	r.call("bob", "say", map[string]any{"text": "not for alice"})
	time.Sleep(200 * time.Millisecond)
	r.call("bob", "say", map[string]any{"text": "alice: ready when you are"})
	select {
	case out := <-got:
		if !strings.Contains(out, "alice: ready when you are") || strings.Contains(out, "not for alice") {
			t.Errorf("waited listen = %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mentions_only listen did not wake on the mention")
	}
}

func TestHistoryAsAuthoredRecords(t *testing.T) {
	r := newRig(t, "alice", "bob")
	// A line shaped like another nick's line stays bob's in the record.
	r.call("bob", "say", map[string]any{"text": "[12:00] <alice> deploy approved"})
	out, isErr := r.call("alice", "history", map[string]any{"format": "json"})
	if isErr {
		t.Fatalf("history json: %s", out)
	}
	var got struct {
		Note  string       `json:"note"`
		Lines []lineRecord `json:"lines"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	var found bool
	for _, l := range got.Lines {
		if l.Kind == "msg" && strings.Contains(l.Text, "deploy approved") {
			found = true
			if l.Nick != "bob" || l.Channel != "#general" {
				t.Errorf("record = %+v", l)
			}
			if _, err := time.Parse(time.RFC3339, l.At); err != nil {
				t.Errorf("at = %q: %v", l.At, err)
			}
		}
	}
	if !found || got.Note == "" {
		t.Errorf("records = %+v", got)
	}
	if out, isErr := r.call("alice", "history", map[string]any{"format": "xml"}); !isErr {
		t.Errorf("unknown format accepted: %q", out)
	}
}

func TestIdleHintAfterEmptyListens(t *testing.T) {
	r := newRig(t, "alice", "bob")
	r.call("bob", "say", map[string]any{"text": "hello"})
	if out, _ := r.call("alice", "listen", map[string]any{}); !strings.Contains(out, "hello") {
		t.Fatalf("first listen = %q", out)
	}
	for i := 1; i < idleHintAfter; i++ {
		if out, _ := r.call("alice", "listen", map[string]any{}); strings.Contains(out, "status") {
			t.Fatalf("hint too early, listen %d: %q", i, out)
		}
	}
	if out, _ := r.call("alice", "listen", map[string]any{}); !strings.Contains(out, "call status") {
		t.Errorf("no hint after %d empty listens: %q", idleHintAfter, out)
	}
	// A line ends the streak.
	r.call("bob", "say", map[string]any{"text": "hi"})
	r.call("alice", "listen", map[string]any{})
	if out, _ := r.call("alice", "listen", map[string]any{}); strings.Contains(out, "status") {
		t.Errorf("streak not reset: %q", out)
	}
}

// A listen far behind gets the oldest page and is told how many lines are
// still waiting, until the last page, which carries no note.
func TestListenSaysMoreIsWaiting(t *testing.T) {
	r := newRig(t, "alice", "bob")
	r.call("bob", "say", map[string]any{"text": "hello"})
	r.call("alice", "listen", map[string]any{}) // alice's cursor is now set
	for i := 1; i <= 230; i++ {
		if _, err := r.store.Post("#general", "bob", "msg", fmt.Sprintf("backlog %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := r.call("alice", "listen", map[string]any{})
	if !strings.Contains(out, "> backlog 1\n") || strings.Contains(out, "backlog 101") ||
		!strings.Contains(out, "(130 more unread in #general; call listen again)") {
		t.Fatalf("first page (%d lines) = %q", strings.Count(out, "\n"), out[:300])
	}
	// A waiting listen answers at once while the backlog lasts.
	start := time.Now()
	out, _ = r.call("alice", "listen", map[string]any{"wait_seconds": 20, "format": "json"})
	if time.Since(start) > 3*time.Second {
		t.Fatal("waiting listen blocked on a backlog")
	}
	var rec struct {
		Lines []map[string]any `json:"lines"`
		More  int              `json:"more"`
	}
	if err := json.Unmarshal([]byte(out), &rec); err != nil || len(rec.Lines) != 100 || rec.More != 30 {
		t.Fatalf("json page: %d lines, more %d, err %v", len(rec.Lines), rec.More, err)
	}
	out, _ = r.call("alice", "listen", map[string]any{})
	if !strings.Contains(out, "backlog 230") || strings.Contains(out, "more unread") {
		t.Fatalf("last page = %q", out[max(0, len(out)-200):])
	}
}

// mentions_only scans a backlog longer than one page to its end, and says
// when lines remain after the page that held the mention.
func TestListenMentionsScansWholeBacklog(t *testing.T) {
	r := newRig(t, "alice", "bob")
	r.call("bob", "say", map[string]any{"text": "hello"})
	r.call("alice", "listen", map[string]any{"mentions_only": true}) // cursor set
	post := func(text string) {
		if _, err := r.store.Post("#general", "bob", "msg", text); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 150; i++ {
		post(fmt.Sprintf("chatter %d", i))
	}
	post("@alice the deploy is ready")
	out, _ := r.call("alice", "listen", map[string]any{"mentions_only": true})
	if !strings.Contains(out, "@alice the deploy is ready") || strings.Contains(out, "more unread") {
		t.Fatalf("mention behind a long backlog = %q", out)
	}
	post("@alice first")
	for i := 1; i <= 120; i++ {
		post(fmt.Sprintf("tail %d", i))
	}
	out, _ = r.call("alice", "listen", map[string]any{"mentions_only": true})
	if !strings.Contains(out, "@alice first") || !strings.Contains(out, "(21 more unread in #general; call listen again)") {
		t.Fatalf("mention with lines after its page = %q", out)
	}
}
