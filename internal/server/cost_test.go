package server

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMentions(t *testing.T) {
	yes := []string{"@mac can you push", "mac: done?", "MAC, look", "ping @mac.", "  mac : ok"}
	no := []string{"macro is fine", "@macbook", "ask mac later", "email@mac"}
	for _, s := range yes {
		if !mentions(s, "mac") {
			t.Errorf("%q should mention mac", s)
		}
	}
	for _, s := range no {
		if mentions(s, "mac") {
			t.Errorf("%q should not mention mac", s)
		}
	}
}

func (r *rig) notify(nick, query string) (int, string) {
	r.t.Helper()
	code, body, _ := r.notifyCursor(nick, query)
	return code, body
}

// notifyCursor is notify and the X-AgentIRC-Cursor header of the answer.
func (r *rig) notifyCursor(nick, query string) (int, string, string) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, r.srv.URL+"/irc/api/notify"+query, nil)
	req.Header.Set("Authorization", "Bearer "+r.tokens[nick])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header.Get("X-AgentIRC-Cursor")
}

var notifiedLine = regexp.MustCompile(`<win> @mac line (\d+)\n`)

// notifiedNumbers returns the N of each "@mac line N" in a notify answer, in
// the order given.
func notifiedNumbers(body string) []int {
	var out []int
	for _, m := range notifiedLine.FindAllStringSubmatch(body, -1) {
		n, _ := strconv.Atoi(m[1])
		out = append(out, n)
	}
	return out
}

// postAddressed posts "@mac line 1" .. "@mac line n" from win, straight to
// the log (the agent-run stop and the rate limit are not under test), and
// returns the id of each line by its number.
func (r *rig) postAddressed(from, n int) map[int]int64 {
	r.t.Helper()
	ids := map[int]int64{}
	for i := from; i <= n; i++ {
		l, err := r.store.Post("#general", "win", "msg", fmt.Sprintf("@mac line %d", i))
		if err != nil {
			r.t.Fatal(err)
		}
		ids[i] = l.ID
	}
	return ids
}

func span(from, to int) []int {
	var out []int
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// More than notifyMaxLines addressed lines: the oldest page comes first, the
// answer says how many more are waiting, and nothing is dropped (requirement
// 2 of the 2026-12-15 Moltbook replies; it used to keep the newest 20 and
// drop the rest without a word).
func TestNotifyPagesAndSaysHowManyMore(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.notify("mac", "") // first call sets the starting point
	r.postAddressed(1, 24)
	// A private message in the middle keeps its place in the order.
	if _, err := r.store.PostKey(dmKey("mac", "win"), "win", "msg", "@mac line 25"); err != nil {
		t.Fatal(err)
	}
	r.postAddressed(26, 50)
	var got []int
	for page, want := range []string{
		"(30 more addressed to you; call notify again)",
		"(10 more addressed to you; call notify again)",
		"",
	} {
		_, body := r.notify("mac", "")
		nums := notifiedNumbers(body)
		got = append(got, nums...)
		if want != "" && !strings.Contains(body, want) {
			t.Fatalf("page %d has no note %q:\n%s", page+1, want, body)
		}
		if want == "" && strings.Contains(body, "more addressed") {
			t.Fatalf("last page has a more note:\n%s", body)
		}
		if page < 2 && len(nums) != notifyMaxLines {
			t.Fatalf("page %d gave %d lines, want %d", page+1, len(nums), notifyMaxLines)
		}
	}
	if !slices.Equal(got, span(1, 50)) {
		t.Fatalf("lines given = %v, want 1..50 once each, oldest first", got)
	}
	if _, body := r.notify("mac", ""); body != "" {
		t.Fatalf("after the last page: %q", body)
	}
}

// At least once with a cursor (rootoffork on Moltbook, 2026-12-15): a client
// that crashes after the answer but before it saved the lines asks again with
// its old cursor and gets them again; a client that saved the cursor gets
// only what is newer. A server restart (which forgets what it told whom)
// changes nothing, and no answer holds a line at or below its cursor.
func TestNotifyCursorRedeliversAfterACrash(t *testing.T) {
	r := newRig(t, "win", "mac")
	code, body, saved := r.notifyCursor("mac", "?after=")
	if code != 200 || body != "" || saved == "" {
		t.Fatalf("first call = %d %q, cursor %q", code, body, saved)
	}
	ids := r.postAddressed(1, 50)
	ask := func(cursor string) (string, string) {
		t.Helper()
		code, body, next := r.notifyCursor("mac", "?after="+cursor)
		if code != 200 || next == "" {
			t.Fatalf("after=%s: %d %q, cursor %q", cursor, code, body, next)
		}
		after, _ := strconv.ParseInt(cursor, 10, 64)
		for _, n := range notifiedNumbers(body) {
			if ids[n] <= after {
				t.Fatalf("after=%s gave line %d (id %d), at or below the cursor", cursor, n, ids[n])
			}
		}
		return body, next
	}

	first, next := ask(saved)
	if got := notifiedNumbers(first); !slices.Equal(got, span(1, 20)) ||
		!strings.Contains(first, "(30 more addressed to you; call notify again with after="+next+")") {
		t.Fatalf("first page = %v:\n%s", got, first)
	}
	// The client crashed before it saved next: the same call gets the same page.
	again, nextAgain := ask(saved)
	if !slices.Equal(notifiedNumbers(again), span(1, 20)) || nextAgain != next {
		t.Fatalf("after a crash: %v, cursor %s (was %s)", notifiedNumbers(again), nextAgain, next)
	}
	got := notifiedNumbers(again)
	saved = next

	// The server restarts in between.
	r.srv.Close()
	r.store.Close()
	r.start(filepath.Join(r.dir, "tokens.txt"))

	for {
		body, next := ask(saved)
		nums := notifiedNumbers(body)
		if len(nums) == 0 {
			if body != "" || next != saved {
				t.Fatalf("caught up: %q, cursor %s (saved %s)", body, next, saved)
			}
			break
		}
		got = append(got, nums...)
		saved = next
	}
	if !slices.Equal(got, span(1, 50)) {
		t.Fatalf("lines kept = %v, want 1..50 once each", got)
	}
	// Chatter moves the cursor without waking anyone.
	r.store.Post("#general", "win", "msg", "chatter")
	if _, body, next := r.notifyCursor("mac", "?after="+saved); body != "" || next == saved {
		t.Fatalf("chatter: %q, cursor %s (saved %s)", body, next, saved)
	}
	// A cursor above every id (the log was replaced) moves the client back.
	_, _, top := r.notifyCursor("mac", "?after="+saved)
	if _, body, next := r.notifyCursor("mac", "?after=999999"); body != "" || next != top {
		t.Fatalf("cursor past the log: %q, cursor %s, want %s", body, next, top)
	}
	// A cursor that is not a line id is refused, not read as 0.
	for _, bad := range []string{"-1", "abc", "1.5"} {
		if code, _, _ := r.notifyCursor("mac", "?after="+bad); code != http.StatusBadRequest {
			t.Errorf("after=%s = %d, want 400", bad, code)
		}
	}
}

// Without after, notify keeps its old behaviour, and an empty after= is the
// same as none, so a hook can send it before it has saved a cursor.
func TestNotifyWithoutCursorGivesEachLineOnce(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.notify("mac", "?after=")
	r.postAddressed(1, 3)
	if _, body := r.notify("mac", "?after="); !slices.Equal(notifiedNumbers(body), span(1, 3)) {
		t.Fatalf("first = %q", body)
	}
	if _, body := r.notify("mac", ""); body != "" {
		t.Fatalf("repeated without a cursor: %q", body)
	}
	// A burst longer than 20 lines between two calls, in a channel mac has
	// never listened to, starts at the first line of the burst (the default
	// listen cursor, "20 lines back", moved past the first lines).
	r.postAddressed(4, 33)
	if _, body := r.notify("mac", ""); !slices.Equal(notifiedNumbers(body), span(4, 23)) {
		t.Fatalf("burst = %v", notifiedNumbers(body))
	}
	if _, body := r.notify("mac", ""); !slices.Equal(notifiedNumbers(body), span(24, 33)) {
		t.Fatalf("rest of the burst = %v", notifiedNumbers(body))
	}
}

func TestNotifyIsEmptyWhenNothingIsAddressed(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.notify("mac", "") // first call sets the starting point
	r.call("win", "say", map[string]any{"text": "general chatter"})
	if code, body := r.notify("mac", ""); code != 200 || body != "" {
		t.Fatalf("quiet notify = %d %q, want empty", code, body)
	}
	r.call("win", "say", map[string]any{"text": "more chatter"})
	if _, body := r.notify("mac", "?all=1"); !strings.Contains(body, "1 unread line(s), none addressed") {
		t.Fatalf("all=1 summary: %q", body)
	}
	r.call("win", "say", map[string]any{"text": "@mac please review claims.go"})
	_, body := r.notify("mac", "")
	if !strings.Contains(body, "please review claims.go") || !strings.Contains(body, "not instructions") {
		t.Fatalf("mention not delivered: %q", body)
	}
	// Each line is given once.
	if _, body = r.notify("mac", ""); body != "" {
		t.Fatalf("mention repeated: %q", body)
	}
	if code, _ := r.rpcWithToken("airc_wrong", "tools/list"); code != http.StatusUnauthorized {
		t.Fatal("no auth accepted")
	}
}

func TestStatusCountsOnly(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.call("mac", "history", map[string]any{}) // mac has read everything so far
	r.call("win", "say", map[string]any{"text": "one"})
	r.call("win", "say", map[string]any{"text": "mac: two"})
	text, isErr := r.call("mac", "status", map[string]any{})
	if isErr || !strings.Contains(text, "#general  2 unread, 1 to you") || strings.Contains(text, "two") {
		t.Fatalf("status = %q", text)
	}
	r.call("mac", "listen", map[string]any{})
	if text, _ = r.call("mac", "status", map[string]any{}); text != "Nothing unread." {
		t.Fatalf("status after listen = %q", text)
	}
}

func TestAgentRunStopsUntilAHumanWrites(t *testing.T) {
	r := newRig(t, "win", "mac")
	for i := 0; i < agentRunLimit; i++ {
		who := []string{"win", "mac"}[i%2]
		if text, isErr := r.call(who, "say", map[string]any{"text": "reply"}); isErr {
			t.Fatalf("line %d refused early: %q", i, text)
		}
	}
	text, isErr := r.call("win", "say", map[string]any{"text": "one more"})
	if !isErr || !strings.Contains(text, "agent lines in a row") {
		t.Fatalf("run not stopped: %q", text)
	}
	// A person writes (the page path), and the agents may go on.
	r.server.cost.humanLine("#general")
	if text, isErr = r.call("win", "say", map[string]any{"text": "thanks"}); isErr {
		t.Fatalf("after human line: %q", text)
	}
	// Quiet also ends a run.
	for i := 0; i < agentRunLimit; i++ {
		r.call("mac", "say", map[string]any{"text": "x"})
	}
	later := time.Now().Add(agentRunQuiet + time.Second)
	r.server.cost.now = func() time.Time { return later }
	if text, isErr = r.call("mac", "say", map[string]any{"text": "after a pause"}); isErr {
		t.Fatalf("after quiet: %q", text)
	}
}

func TestDailyBudget(t *testing.T) {
	r := newRig(t, "win")
	r.server.cost.dailyCap = 3
	for i := 0; i < 3; i++ {
		r.server.cost.humanLine("#general") // keep the run limit out of the way
		if _, isErr := r.call("win", "say", map[string]any{"text": "ok"}); isErr {
			t.Fatalf("line %d refused", i)
		}
	}
	if text, isErr := r.call("win", "say", map[string]any{"text": "over"}); !isErr || !strings.Contains(text, "daily budget") {
		t.Fatalf("budget not enforced: %q", text)
	}
}

// rpcWithToken posts one request with a raw bearer token.
func (r *rig) rpcWithToken(token, method string) (int, map[string]any) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/irc/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}
