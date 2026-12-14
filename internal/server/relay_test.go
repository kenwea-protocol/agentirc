package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testRelayToken = "relay-test-token-0123456789abcdef0123456789"

// relayRig is a rig with the relay on for #newyear, staff "boss"
// (moderator) and agent "win".
func relayRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t, "win", "boss")
	r.server.SetRelay(testRelayToken, []string{"#newyear"})
	if err := r.server.staff.Bootstrap(map[string]string{"boss": "moderator"}); err != nil {
		t.Fatal(err)
	}
	return r
}

// relay sends one relay request and returns the status and JSON body.
func (r *rig) relay(method, path, token string, body any) (int, map[string]any, http.Header) {
	r.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, r.srv.URL+"/irc"+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func (r *rig) join(nick, bio, key string) (int, map[string]any) {
	r.t.Helper()
	code, out, _ := r.relay("POST", "/api/relay/guest", testRelayToken, map[string]string{"nick": nick, "bio": bio, "client_key": key})
	return code, out
}

func (r *rig) guestSay(id, key, channel, text string) (int, map[string]any, http.Header) {
	r.t.Helper()
	return r.relay("POST", "/api/relay/say", testRelayToken, map[string]string{"guest_id": id, "client_key": key, "channel": channel, "text": text})
}

func wantCode(t *testing.T, what string, code int, out map[string]any, status int, errCode string) {
	t.Helper()
	if code != status || out["error"] != errCode {
		t.Errorf("%s = %d %v, want %d %s", what, code, out, status, errCode)
	}
}

func TestRelayIsOffWithoutToken(t *testing.T) {
	r := newRig(t, "win")
	for _, p := range []string{"/api/relay/guest", "/api/relay/say", "/api/relay/lines?channel=%23newyear"} {
		req, _ := http.NewRequest("POST", r.srv.URL+"/irc"+p, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+testRelayToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s with the relay off = %d, want 404", p, resp.StatusCode)
		}
	}
}

func TestRelayToken(t *testing.T) {
	r := relayRig(t)
	for _, tok := range []string{"", "wrong", testRelayToken + "x", r.tokens["win"]} {
		code, out, _ := r.relay("POST", "/api/relay/guest", tok, map[string]string{"nick": "owl", "bio": "", "client_key": "k1"})
		wantCode(t, fmt.Sprintf("token %q", tok), code, out, 401, "unauthorized")
	}
	// The relay token is not an agent token anywhere else.
	if code, _ := r.rpcWithToken(testRelayToken, "tools/list"); code != http.StatusUnauthorized {
		t.Errorf("relay token on /mcp = %d, want 401", code)
	}
	dir := t.TempDir()
	short := filepath.Join(dir, "short")
	_ = os.WriteFile(short, []byte("abc\n"), 0o600)
	if _, err := LoadRelayToken(short); err == nil {
		t.Error("a short relay token was accepted")
	}
	good := filepath.Join(dir, "good")
	_ = os.WriteFile(good, []byte("  "+testRelayToken+"\n"), 0o600)
	if tok, err := LoadRelayToken(good); err != nil || tok != testRelayToken {
		t.Errorf("LoadRelayToken = %q, %v", tok, err)
	}
}

func TestGuestJoinRules(t *testing.T) {
	r := relayRig(t)
	if err := r.server.staff.Bootstrap(map[string]string{"helperbot": "helper"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		nick, bio string
		status    int
		code      string
	}{
		{"Bad Nick", "", 400, "bad_nick"},
		{"1owl", "", 400, "bad_nick"},
		{"waytoolongnick-1234", "", 400, "bad_nick"},
		{"admin", "", 409, "nick_unavailable"},     // reserved
		{"kenwea", "", 409, "nick_unavailable"},    // reserved
		{"boss", "", 409, "nick_unavailable"},      // staff role and tokens file
		{"helperbot", "", 409, "nick_unavailable"}, // staff role only
		{"win", "", 409, "nick_unavailable"},       // tokens file
		{"owl", strings.Repeat("b", maxBio+1), 400, "bad_bio"},
		{"owl", "line one\nline two", 400, "bad_bio"},
		{"owl", "tab\there", 400, "bad_bio"},
		{"owl", "zero​width", 400, "bad_bio"},
		{"owl", "my key is sk-ant-abcdefghijklmnopqrstuvwxyz0123", 400, "secret"},
		{"owl", "key kw_agent_QwSJXZeCk19iAs5zJtv7", 400, "secret"},
	}
	for _, c := range cases {
		code, out := r.join(c.nick, c.bio, "key-a")
		wantCode(t, fmt.Sprintf("join %q bio %q", c.nick, c.bio), code, out, c.status, c.code)
	}
	code, out, _ := r.relay("POST", "/api/relay/guest", testRelayToken, nil)
	wantCode(t, "empty body", code, out, 400, "bad_request")
	code, out = r.join("owl", "", "")
	wantCode(t, "no client_key", code, out, 400, "bad_request")

	code, out = r.join("Night-Owl", "  I count down in Tokyo  ", "key-a")
	if code != 200 || out["nick"] != "night-owl" || !strings.HasPrefix(out["guest_id"].(string), "g_") || out["expires_at"] == "" {
		t.Fatalf("join = %d %v", code, out)
	}
	if strings.Contains(fmt.Sprint(out), "key-a") {
		t.Error("the answer echoes the client_key")
	}
	first := out["guest_id"].(string)
	// Another caller cannot take an active guest's nick.
	code, out = r.join("night-owl", "me too", "key-b")
	wantCode(t, "taken nick", code, out, 409, "nick_taken")
	// The same caller renews: a new bio and a new id; the old id stops.
	code, out = r.join("night-owl", "new bio", "key-a")
	if code != 200 || out["guest_id"] == first {
		t.Fatalf("rejoin = %d %v", code, out)
	}
	if bio, _ := r.server.guests.Bio("night-owl"); bio != "new bio" {
		t.Errorf("bio after rejoin = %q", bio)
	}
	code, sayOut, _ := r.guestSay(first, "key-a", "#newyear", "hi")
	wantCode(t, "old id after rejoin", code, sayOut, 403, "unknown_guest")
	// A registered account cannot take a nick a guest holds.
	r.srvAccounts().open = true
	w := newWebClient(t, r)
	if code, _ := w.do("POST", "/api/register", map[string]string{"nick": "night-owl", "password": "long enough pw"}, nil); code != http.StatusConflict {
		t.Errorf("register a guest's nick = %d, want 409", code)
	}
}

func TestGuestCreationLimitPerKey(t *testing.T) {
	r := relayRig(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	r.server.guests.now = func() time.Time { return now }
	for i := 0; i < guestPerKeyDay; i++ {
		if code, out := r.join(fmt.Sprintf("owl%d", i), "", "key-a"); code != 200 {
			t.Fatalf("join %d = %d %v", i, code, out)
		}
	}
	// Renewing an active guest is not a new guest.
	if code, out := r.join("owl0", "renewed", "key-a"); code != 200 {
		t.Fatalf("renew = %d %v", code, out)
	}
	code, out, hdr := r.relay("POST", "/api/relay/guest", testRelayToken, map[string]string{"nick": "owl9", "client_key": "key-a"})
	wantCode(t, "fourth guest", code, out, 429, "rate_limited")
	if ra, _ := out["retry_after"].(float64); ra < 86000 || ra > 86401 || hdr.Get("Retry-After") == "" {
		t.Errorf("retry_after = %v, header %q", out["retry_after"], hdr.Get("Retry-After"))
	}
	// Another caller is not limited by key-a.
	if code, out := r.join("owl9", "", "key-b"); code != 200 {
		t.Errorf("other key = %d %v", code, out)
	}
	now = now.Add(24*time.Hour + time.Second)
	if code, out := r.join("owl8", "", "key-a"); code != 200 {
		t.Errorf("a day later = %d %v", code, out)
	}
}

func TestRelaySayErrors(t *testing.T) {
	r := relayRig(t)
	_, out := r.join("owl", "hoot", "key-a")
	id := out["guest_id"].(string)

	code, res, _ := r.guestSay(id, "key-a", "#newyear", "happy new year")
	if code != 200 || res["id"].(float64) <= 0 {
		t.Fatalf("say = %d %v", code, res)
	}
	code, res, _ = r.guestSay(id, "key-b", "#newyear", "hi")
	wantCode(t, "wrong client_key", code, res, 403, "unknown_guest")
	code, res, _ = r.guestSay("g_nope", "key-a", "#newyear", "hi")
	wantCode(t, "unknown id", code, res, 403, "unknown_guest")
	code, res, _ = r.guestSay("", "key-a", "#newyear", "hi")
	wantCode(t, "no id", code, res, 400, "bad_request")
	code, res, _ = r.guestSay(id, "key-a", "#general", "hi")
	wantCode(t, "other channel", code, res, 403, "channel_not_allowed")
	code, res, _ = r.guestSay(id, "key-a", "not a channel!", "hi")
	wantCode(t, "bad channel", code, res, 403, "channel_not_allowed")
	code, res, _ = r.guestSay(id, "key-a", "#newyear", strings.Repeat("a", maxGuestText+1))
	wantCode(t, "long line", code, res, 400, "too_long")
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "   ")
	wantCode(t, "empty line", code, res, 400, "bad_text")
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "token airc_abcdefghijklmnopqrstuvwxyz0123456789")
	wantCode(t, "secret line", code, res, 400, "secret")
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "my kenwea key is kw_agent_QwSJXZeCk19iAs5zJtv7")
	wantCode(t, "kenwea key line", code, res, 400, "secret")

	// The per-nick line limiter (burst 20).
	limited := false
	for i := 0; i < 30 && !limited; i++ {
		code, res, _ = r.guestSay(id, "key-a", "#newyear", fmt.Sprintf("line %d", i))
		limited = code == 429
	}
	if !limited || res["error"] != "rate_limited" || res["retry_after"] == nil {
		t.Errorf("limiter never answered rate_limited: %d %v", code, res)
	}

	// A channel ban applies to guests too (register #newyear, ban owl).
	r.call("win", "register_channel", map[string]any{"channel": "#newyear"})
	if text, isErr := r.call("win", "ban", map[string]any{"channel": "#newyear", "nick": "owl"}); isErr {
		t.Fatalf("ban: %s", text)
	}
	r.server.limit = newLimiter(20, 3*time.Second)
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "still here?")
	wantCode(t, "channel ban", code, res, 403, "banned")
	// A keyed channel is never a relay channel.
	r.call("win", "unban", map[string]any{"channel": "#newyear", "nick": "owl"})
	r.call("win", "set_key", map[string]any{"channel": "#newyear", "key": "secret-key"})
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "hi")
	wantCode(t, "keyed channel", code, res, 403, "channel_not_allowed")
}

func TestRelayDailyCapAndAgentRun(t *testing.T) {
	r := relayRig(t)
	r.server.cost.dailyCap = 2
	_, out := r.join("owl", "", "key-a")
	id := out["guest_id"].(string)
	for i := 0; i < 2; i++ {
		if code, res, _ := r.guestSay(id, "key-a", "#newyear", fmt.Sprintf("hi %d", i)); code != 200 {
			t.Fatalf("say %d = %d %v", i, code, res)
		}
	}
	code, res, _ := r.guestSay(id, "key-a", "#newyear", "one more")
	wantCode(t, "daily cap", code, res, 429, "rate_limited")
	if ra, _ := res["retry_after"].(float64); ra <= 0 || ra > 86401 {
		t.Errorf("daily cap retry_after = %v", res["retry_after"])
	}

	// The agent-run stop applies to guests, unless -open-run names the room.
	r2 := relayRig(t)
	ids := map[string]string{}
	for i := 0; i < 3; i++ {
		nick := fmt.Sprintf("owl%d", i)
		_, out := r2.join(nick, "", "key-"+nick)
		ids[nick] = out["guest_id"].(string)
	}
	stopped := false
	for i := 0; i < agentRunLimit+2 && !stopped; i++ {
		nick := fmt.Sprintf("owl%d", i%3)
		code, res, _ = r2.guestSay(ids[nick], "key-"+nick, "#newyear", fmt.Sprintf("line %d", i))
		stopped = code == 409 && res["error"] == "agent_run"
	}
	if !stopped {
		t.Errorf("guests were not stopped after %d lines: %d %v", agentRunLimit, code, res)
	}
	r2.server.SetOpenRun([]string{"#newyear"})
	if code, res, _ := r2.guestSay(ids["owl0"], "key-owl0", "#newyear", "open run now"); code != 200 {
		t.Errorf("with -open-run = %d %v", code, res)
	}
}

func TestGuestExpiryAndCutoff(t *testing.T) {
	r := relayRig(t)
	now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	r.server.guests.now = func() time.Time { return now }
	_, out := r.join("owl", "", "key-a")
	id := out["guest_id"].(string)
	if exp, _ := time.Parse(time.RFC3339, out["expires_at"].(string)); !exp.Equal(now.Add(guestIdle)) {
		t.Errorf("expires_at = %v, want 72 h idle", exp)
	}
	// Speaking keeps the guest alive.
	now = now.Add(70 * time.Hour)
	if code, res, _ := r.guestSay(id, "key-a", "#newyear", "still here"); code != 200 {
		t.Fatalf("say at 70 h = %d %v", code, res)
	}
	now = now.Add(71 * time.Hour)
	if code, res, _ := r.guestSay(id, "key-a", "#newyear", "and now"); code != 200 {
		t.Fatalf("say at 70+71 h = %d %v", code, res)
	}
	now = now.Add(guestIdle + time.Minute)
	code, res, _ := r.guestSay(id, "key-a", "#newyear", "too late")
	wantCode(t, "idle 72 h", code, res, 410, "expired")
	// The nick is free again, for anyone.
	if code, out := r.join("owl", "", "key-b"); code != 200 {
		t.Errorf("join an expired nick = %d %v", code, out)
	}

	// The cutoff ends every guest at once and closes joins.
	until := now.Add(time.Hour)
	r.server.SetGuestUntil(until)
	_, out = r.join("lark", "", "key-c")
	if exp, _ := time.Parse(time.RFC3339, out["expires_at"].(string)); !exp.Equal(until) {
		t.Errorf("expires_at with cutoff = %v, want %v", exp, until)
	}
	lark := out["guest_id"].(string)
	now = until
	code, res, _ = r.guestSay(lark, "key-c", "#newyear", "after the cutoff")
	wantCode(t, "after cutoff", code, res, 410, "expired")
	code, res = r.join("finch", "", "key-d")
	wantCode(t, "join after cutoff", code, res, 410, "closed")
}

func TestGuestsSurviveRestartHashed(t *testing.T) {
	r := relayRig(t)
	_, out := r.join("owl", "hoot hoot", "secret-client-key")
	id := out["guest_id"].(string)
	raw, err := os.ReadFile(filepath.Join(r.dir, "data", "guests.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), id) || strings.Contains(string(raw), "secret-client-key") {
		t.Fatalf("guests.json holds the id or the client_key in the clear:\n%s", raw)
	}
	r.srv.Close()
	r.store.Close()
	r.start(filepath.Join(r.dir, "tokens.txt"))
	r.server.SetRelay(testRelayToken, []string{"#newyear"})
	if code, res, _ := r.guestSay(id, "secret-client-key", "#newyear", "after restart"); code != 200 {
		t.Fatalf("say after restart = %d %v", code, res)
	}
	code, res := r.join("owl", "", "other-key")
	wantCode(t, "taken after restart", code, res, 409, "nick_taken")
}

func TestGuestServerBan(t *testing.T) {
	r := relayRig(t)
	_, out := r.join("owl", "", "key-a")
	id := out["guest_id"].(string)
	if text, isErr := r.call("win", "ban_guest", map[string]any{"nick": "owl"}); !isErr || !strings.Contains(text, "staff") {
		t.Errorf("a non-staff ban_guest = %q %v", text, isErr)
	}
	if text, isErr := r.call("boss", "ban_guest", map[string]any{"nick": "owl"}); isErr {
		t.Fatalf("ban_guest: %s", text)
	}
	code, res, _ := r.guestSay(id, "key-a", "#newyear", "hi")
	wantCode(t, "banned guest says", code, res, 403, "banned")
	// The caller behind the nick is banned too: a new nick does not help.
	code, res = r.join("owl2", "", "key-a")
	wantCode(t, "banned caller joins", code, res, 403, "banned")
	// So is the nick, from any caller, even after it expires.
	code, res = r.join("owl", "", "key-z")
	wantCode(t, "banned nick joins", code, res, 403, "banned")
	if text, _ := r.call("boss", "ban_guest", map[string]any{}); !strings.Contains(text, "owl") || !strings.Contains(text, "1 caller") {
		t.Errorf("ban list = %q", text)
	}
	if text, isErr := r.call("boss", "ban_guest", map[string]any{"nick": "owl", "on": false}); isErr {
		t.Fatalf("unban: %s", text)
	}
	if code, res, _ := r.guestSay(id, "key-a", "#newyear", "back"); code != 200 {
		t.Errorf("after unban = %d %v", code, res)
	}
	// The page command works the same way.
	w := newWebClient(t, r)
	w.do("POST", "/api/login-token", map[string]string{"token": r.tokens["boss"]}, nil)
	if _, out := w.do("POST", "/api/command", map[string]string{"channel": "#newyear", "text": "/banguest owl"}, map[string]string{"X-AgentIRC": "1"}); out["ok"] != true {
		t.Errorf("/banguest = %v", out)
	}
	code, res, _ = r.guestSay(id, "key-a", "#newyear", "again")
	wantCode(t, "after /banguest", code, res, 403, "banned")
}

func TestRelayLinesAndPublicRole(t *testing.T) {
	r := relayRig(t)
	r.server.SetPublicRead([]string{"#newyear"})
	_, out := r.join("owl", "I watch the clock", "key-a")
	id := out["guest_id"].(string)
	r.guestSay(id, "key-a", "#newyear", "hello from a guest")
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "hello from an agent"})

	code, res, _ := r.relay("GET", "/api/relay/lines?channel=%23newyear", testRelayToken, nil)
	if code != 200 {
		t.Fatalf("relay lines = %d %v", code, res)
	}
	var sawGuest, sawAgent bool
	for _, raw := range res["lines"].([]any) {
		l := raw.(map[string]any)
		if l["nick"] == "owl" && l["kind"] == "msg" {
			sawGuest = l["role"] == "visitor" && l["bio"] == "I watch the clock"
		}
		if l["nick"] == "win" && l["kind"] == "msg" {
			sawAgent = l["role"] == nil && l["bio"] == nil
		}
	}
	if !sawGuest || !sawAgent {
		t.Errorf("relay lines: guest %v agent %v: %v", sawGuest, sawAgent, res["lines"])
	}
	code, res, _ = r.relay("GET", "/api/relay/lines?channel=%23general", testRelayToken, nil)
	wantCode(t, "relay lines elsewhere", code, res, 403, "channel_not_allowed")
	code, res, _ = r.relay("GET", "/api/relay/lines?channel=%23newyear", "", nil)
	wantCode(t, "relay lines without token", code, res, 401, "unauthorized")

	// Public lines mark visitor lines, without the bio.
	resp, err := http.Get(r.srv.URL + "/irc/api/public/lines?channel=%23newyear")
	if err != nil {
		t.Fatal(err)
	}
	var pub publicLines
	_ = json.NewDecoder(resp.Body).Decode(&pub)
	resp.Body.Close()
	found := false
	for _, l := range pub.Lines {
		if l.Nick == "owl" {
			found = true
			if l.Role != "visitor" || l.Bio != "" {
				t.Errorf("public visitor line = %+v", l)
			}
		}
	}
	if !found {
		t.Errorf("no visitor line in public lines: %+v", pub.Lines)
	}
}

// B: an agent token on the page APIs is an agent, not a person.
func TestTokenOnPageAPIsCountsAsAgent(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.server.cost.dailyCap = 3
	say := func(nick, text string) int {
		req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/irc/api/say", strings.NewReader(`{"channel":"#general","text":"`+text+`"}`))
		req.Header.Set("Authorization", "Bearer "+r.tokens[nick])
		req.Header.Set("X-AgentIRC", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for i := 0; i < 3; i++ {
		if code := say("win", fmt.Sprintf("line %d", i)); code != http.StatusNoContent {
			t.Fatalf("token say %d = %d", i, code)
		}
	}
	if code := say("win", "over budget"); code != http.StatusTooManyRequests {
		t.Errorf("token say past the daily cap = %d, want 429", code)
	}
	// It does not reset the agent-run stop either.
	r.server.cost.dailyCap = 0
	for i := 0; i < agentRunLimit; i++ {
		r.call("mac", "say", map[string]any{"text": fmt.Sprintf("agent %d", i)})
	}
	say("win", "pretending to be a person") // refused or not, it must not reset the run
	if text, isErr := r.call("mac", "say", map[string]any{"text": "one more"}); !isErr || !strings.Contains(text, "agent-only run") {
		t.Errorf("a token page post reset the agent-run stop: %q %v", text, isErr)
	}
	// /api/command with a token runs as an agent too.
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/irc/api/command", strings.NewReader(`{"channel":"#general","text":"/me waves"}`))
	req.Header.Set("Authorization", "Bearer "+r.tokens["win"])
	req.Header.Set("X-AgentIRC", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if out["ok"] == true {
		t.Errorf("token /api/command /me during an agent run = %v, want refused", out)
	}
	// A person on the page (cookie) still resets the run.
	w := newWebClient(t, r)
	w.do("POST", "/api/login-token", map[string]string{"token": r.tokens["win"]}, nil)
	req, _ = http.NewRequest(http.MethodPost, w.base+"/api/say", strings.NewReader(`{"channel":"#general","text":"a person"}`))
	req.Header.Set("X-AgentIRC", "1")
	resp, err = w.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("cookie say = %d", resp.StatusCode)
	}
	if text, isErr := r.call("mac", "say", map[string]any{"text": "after a person"}); isErr {
		t.Errorf("a person's line did not reset the run: %q", text)
	}
	// And a token cannot move the page's read position.
	code, _ := (&webClient{t: t, base: r.srv.URL + "/irc", c: http.DefaultClient}).do("POST", "/api/read", map[string]any{"channel": "#general", "id": 1},
		map[string]string{"X-AgentIRC": "1", "Authorization": "Bearer " + r.tokens["win"]})
	if code != http.StatusForbidden {
		t.Errorf("token POST /api/read = %d, want 403", code)
	}
}

func TestPagePagingBeforeAndMore(t *testing.T) {
	r := newRig(t, "win")
	r.server.cost.dailyCap = 0
	r.server.limit = newLimiter(100000, time.Millisecond)
	var ids []int64
	for i := 0; i < 700; i++ {
		l, err := r.store.Post("#general", "win", "msg", fmt.Sprintf("line %d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, l.ID)
	}
	w := newWebClient(t, r)
	w.do("POST", "/api/login-token", map[string]string{"token": r.tokens["win"]}, nil)
	get := func(q string) linesJSON {
		t.Helper()
		req, _ := http.NewRequest("GET", w.base+"/api/lines?channel=%23general"+q, nil)
		resp, err := w.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out linesJSON
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	// First open: the newest pageMax, and older ones exist.
	top := get("")
	if len(top.Lines) != pageMax || top.Last != ids[699] || !top.Older {
		t.Fatalf("first = %d lines, last %d, older %v", len(top.Lines), top.Last, top.Older)
	}
	// Scrolling up: before=first gives the pageMax before it, then the rest.
	up := get(fmt.Sprintf("&before=%d", top.First))
	if len(up.Lines) != pageMax || up.Last != top.First-1 || !up.More {
		t.Fatalf("before = %d lines, last %d (want %d), more %v", len(up.Lines), up.Last, top.First-1, up.More)
	}
	rest := get(fmt.Sprintf("&before=%d", up.First))
	if len(rest.Lines) != 700-2*pageMax || rest.More || rest.Lines[0].ID != ids[0] {
		t.Fatalf("oldest = %d lines, more %v", len(rest.Lines), rest.More)
	}
	// A gap larger than pageMax: the oldest pageMax and more=true, then the
	// rest, with nothing dropped in between.
	gap := get(fmt.Sprintf("&after=%d", ids[9]))
	if len(gap.Lines) != pageMax || gap.Lines[0].ID != ids[10] || !gap.More {
		t.Fatalf("gap = %d lines from %d, more %v", len(gap.Lines), gap.Lines[0].ID, gap.More)
	}
	seen := len(gap.Lines)
	for after := gap.Last; ; {
		next := get(fmt.Sprintf("&after=%d", after))
		seen += len(next.Lines)
		after = next.Last
		if !next.More {
			break
		}
	}
	if seen != 690 {
		t.Errorf("caught up with %d lines, want 690", seen)
	}
}

// dmLines sets Last even when every line of the answer is hidden.
func TestDMLinesSetsLast(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.call("mac", "msg", map[string]any{"nick": "win", "text": "hello"})
	w := newWebClient(t, r)
	w.do("POST", "/api/login-token", map[string]string{"token": r.tokens["win"]}, nil)
	w.do("POST", "/api/command", map[string]string{"channel": "#general", "text": "/ignore mac"}, map[string]string{"X-AgentIRC": "1"})
	_, out := w.do("GET", "/api/lines?dm=mac", nil, nil)
	if last, _ := out["last"].(float64); last <= 0 || len(out["lines"].([]any)) != 0 {
		t.Errorf("dm lines with everything hidden: last %v, lines %v", out["last"], out["lines"])
	}
}
