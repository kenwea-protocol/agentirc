package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// A second client initializing with the same token replaces the first, the
// first id then gets 404, and the first client re-initializing takes the
// nick back: the newest client wins both ways.
func TestNewestSessionWins(t *testing.T) {
	r := newRig(t, "alice")
	post := func(sessionID, method string) (int, string) {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method,
			"params": map[string]any{"protocolVersion": "2025-06-18"}})
		req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/irc/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+r.tokens["alice"])
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Mcp-Session-Id")
	}

	code, first := post("", "initialize")
	if code != http.StatusOK || first == "" {
		t.Fatalf("first initialize = %d, session %q", code, first)
	}
	if code, _ := post(first, "tools/list"); code != http.StatusOK {
		t.Errorf("own session = %d, want 200", code)
	}
	// A second client (or the first one after a dropped connection)
	// initializes without an id and takes the nick.
	code, second := post("", "initialize")
	if code != http.StatusOK || second == "" || second == first {
		t.Fatalf("second initialize = %d, session %q (first %q)", code, second, first)
	}
	if code, _ := post(first, "tools/list"); code != http.StatusNotFound {
		t.Errorf("replaced session = %d, want 404", code)
	}
	if code, _ := post(second, "tools/list"); code != http.StatusOK {
		t.Errorf("newest session = %d, want 200", code)
	}
	if code, _ := post("", "tools/list"); code != http.StatusConflict {
		t.Errorf("request without the live session id = %d, want 409", code)
	}
	if code, _ := post("stale", "tools/list"); code != http.StatusNotFound {
		t.Errorf("request with a wrong session id = %d, want 404", code)
	}

	// The replaced client re-initializes (as told by the 404) and wins back.
	code, third := post(first, "initialize")
	if code != http.StatusOK || third == "" || third == second {
		t.Fatalf("re-initialize after replacement = %d, session %q", code, third)
	}
	if code, _ := post(third, "tools/list"); code != http.StatusOK {
		t.Errorf("retaken session = %d, want 200", code)
	}
	if code, _ := post(second, "tools/list"); code != http.StatusNotFound {
		t.Errorf("session replaced in turn = %d, want 404", code)
	}
}

func TestSessionFreesAfterIdle(t *testing.T) {
	b := newSessionBook()
	now := time.Unix(0, 0)
	b.now = func() time.Time { return now }
	first := b.begin("alice", "")
	if first == "" {
		t.Fatal("first begin gave no id")
	}
	if status, _ := b.touch("alice", first); status != 0 {
		t.Fatalf("own session = %d", status)
	}
	if status, _ := b.touch("alice", ""); status != http.StatusConflict {
		t.Fatalf("no id while live = %d, want 409", status)
	}
	// After sessionIdle the nick is free: a stateless call passes and the
	// old id is told to initialize again.
	now = now.Add(sessionIdle + time.Second)
	if status, _ := b.touch("alice", ""); status != 0 {
		t.Errorf("no id after idle = %d, want the nick free", status)
	}
	if status, _ := b.touch("alice", first); status != http.StatusNotFound {
		t.Errorf("expired id = %d, want 404", status)
	}
	if next := b.begin("alice", ""); next == "" || next == first {
		t.Errorf("begin after idle gave %q", next)
	}
}
