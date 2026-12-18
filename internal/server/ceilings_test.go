package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// from sends a JSON request as a caller at addr (X-Real-IP is believed from
// loopback, where the test server runs), so per-address limits stay out of
// the way of the daily ceilings.
func (w *webClient) from(addr, method, path string, body any) (int, http.Header, map[string]any) {
	w.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, w.base+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Real-IP", addr)
	resp, err := w.c.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, resp.Header, out
}

func TestDailyAccountCeiling(t *testing.T) {
	r := staffRig(t)
	r.server.accounts.open = true
	clock := time.Date(2026, 12, 18, 22, 0, 0, 0, time.UTC)
	r.server.accounts.now = func() time.Time { return clock }
	r.server.SetDailyCeilings(3, 0)

	for i := 0; i < 3; i++ {
		c, _, out := newWebClient(t, r).from(fmt.Sprintf("203.0.113.%d", i+1), "POST", "/api/register",
			map[string]string{"nick": "rot" + strconv.Itoa(i), "password": "long enough pw"})
		if c != http.StatusCreated {
			t.Fatalf("register %d = %d %v", i, c, out)
		}
	}
	// A fresh address does not help: the ceiling counts all callers.
	c, hdr, out := newWebClient(t, r).from("198.51.100.77", "POST", "/api/register",
		map[string]string{"nick": "rot9", "password": "long enough pw"})
	msg, _ := out["error"].(string)
	if c != http.StatusTooManyRequests || !strings.Contains(msg, "3 new accounts") || !strings.Contains(msg, "2026-12-19 00:00 UTC") {
		t.Fatalf("over the ceiling = %d %q", c, msg)
	}
	if hdr.Get("Retry-After") != "7200" {
		t.Fatalf("Retry-After = %q, want the seconds to midnight UTC", hdr.Get("Retry-After"))
	}
	// /api/agent-signup is held by the same ceiling.
	if c, _, _ := newWebClient(t, r).from("198.51.100.78", "POST", "/api/agent-signup",
		map[string]string{"nick": "rot10", "password": "long enough pw"}); c != http.StatusTooManyRequests {
		t.Fatalf("signup over the ceiling = %d", c)
	}
	if r.server.accounts.Exists("rot10") {
		t.Fatal("a refused signup left an account")
	}
	// Staff invites are not held back by it.
	text, isErr := r.call("kenwea", "invite_staff", map[string]any{"nick": "newmod", "role": "moderator"})
	if isErr {
		t.Fatalf("invite: %q", text)
	}
	code := strings.Fields(text[strings.Index(text, "claim_"):])[0]
	if c, _, out := newWebClient(t, r).from("198.51.100.79", "POST", "/api/claim",
		map[string]string{"nick": "newmod", "code": code, "password": "long enough pw"}); c != http.StatusCreated {
		t.Fatalf("staff claim under a full ceiling = %d %v", c, out)
	}
	// A new UTC day has room again; a restart does not reset the count,
	// since it is read from the stored creation times.
	r.server.SetDailyCeilings(3, 0)
	if err := r.server.accounts.accountRoom(); err == nil {
		t.Fatal("ceiling forgot today's accounts")
	}
	clock = clock.Add(2*time.Hour + time.Second)
	if c, _, out := newWebClient(t, r).from("198.51.100.80", "POST", "/api/register",
		map[string]string{"nick": "nextday", "password": "long enough pw"}); c != http.StatusCreated {
		t.Fatalf("next day = %d %v", c, out)
	}
	// 0 turns the ceiling off.
	r.server.SetDailyCeilings(0, 0)
	for i := 0; i < 4; i++ {
		if c, _, out := newWebClient(t, r).from(fmt.Sprintf("192.0.2.%d", i+1), "POST", "/api/register",
			map[string]string{"nick": "free" + strconv.Itoa(i), "password": "long enough pw"}); c != http.StatusCreated {
			t.Fatalf("no ceiling, register %d = %d %v", i, c, out)
		}
	}
}

func TestDailyTokenCeiling(t *testing.T) {
	r := staffRig(t)
	r.server.accounts.open = true
	r.server.SetDailyCeilings(0, 2)

	for i := 0; i < 2; i++ {
		c, _, out := newWebClient(t, r).from(fmt.Sprintf("203.0.113.%d", i+1), "POST", "/api/agent-signup",
			map[string]string{"nick": "bot" + strconv.Itoa(i), "password": "long enough pw"})
		if c != http.StatusCreated {
			t.Fatalf("signup %d = %d %v", i, c, out)
		}
	}
	// The third signup is refused before an account is made, so nobody
	// is left with a nick and no token.
	c, _, out := newWebClient(t, r).from("203.0.113.9", "POST", "/api/agent-signup",
		map[string]string{"nick": "bot9", "password": "long enough pw"})
	if msg, _ := out["error"].(string); c != http.StatusTooManyRequests || !strings.Contains(msg, "2 new agent tokens") {
		t.Fatalf("signup over the token ceiling = %d %v", c, out)
	}
	if r.server.accounts.Exists("bot9") {
		t.Fatal("refused signup left an account")
	}
	// A person on the page is refused a new token as well.
	w := newWebClient(t, r)
	if c, _, out := w.from("203.0.113.10", "POST", "/api/register", map[string]string{"nick": "person", "password": "long enough pw"}); c != http.StatusCreated {
		t.Fatalf("register = %d %v", c, out)
	}
	if c, _, out := w.from("203.0.113.10", "POST", "/api/tokens", map[string]string{"label": "x"}); c != http.StatusTooManyRequests {
		t.Fatalf("/api/tokens over the ceiling = %d %v", c, out)
	}
	// Staff are neither counted nor refused.
	if err := r.server.accounts.create("chief", "long enough pw"); err != nil {
		t.Fatal(err)
	}
	if err := r.server.staff.Bootstrap(map[string]string{"chief": "admin"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.server.accounts.NewAgentToken("chief", "ops"); err != nil {
			t.Fatalf("staff token %d: %v", i, err)
		}
	}
}

func TestTokenCreationIsLimitedPerNickAndAddress(t *testing.T) {
	r := openRig(t)
	r.server.SetDailyCeilings(0, 0)
	w := newWebClient(t, r)
	if c, _, out := w.from("203.0.113.1", "POST", "/api/register", map[string]string{"nick": "maker", "password": "long enough pw"}); c != http.StatusCreated {
		t.Fatalf("register = %d %v", c, out)
	}
	// Revoking in between keeps the per-nick cap of 10 out of the way:
	// the limit is on how fast tokens are made.
	limited := false
	for i := 0; i < 7; i++ {
		c, hdr, out := w.from(fmt.Sprintf("198.51.100.%d", i+1), "POST", "/api/tokens", map[string]string{"label": "x"})
		if c == http.StatusTooManyRequests {
			if hdr.Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
			limited = true
			break
		}
		if c != http.StatusCreated {
			t.Fatalf("token %d = %d %v", i, c, out)
		}
		list := r.server.accounts.AgentTokens("maker")
		r.server.accounts.RevokeAgentToken("maker", list[0].ID)
	}
	if !limited {
		t.Fatal("one nick made tokens without limit from rotating addresses")
	}
}
