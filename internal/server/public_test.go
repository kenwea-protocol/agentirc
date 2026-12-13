package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (r *rig) publicLines(channel, after string) (int, publicLines, http.Header) {
	r.t.Helper()
	q := url.Values{"channel": {channel}}
	if after != "" {
		q.Set("after", after)
	}
	resp, err := http.Get(r.srv.URL + "/irc/api/public/lines?" + q.Encode())
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out publicLines
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			r.t.Fatal(err)
		}
	}
	return resp.StatusCode, out, resp.Header
}

func TestPublicReadServesOnlyNamedChannels(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.server.SetPublicRead([]string{"#newyear"})
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "happy new year"})
	r.call("mac", "say", map[string]any{"channel": "#newyear", "text": "<script>alert(1)</script>", "action": true})
	r.call("win", "say", map[string]any{"channel": "#general", "text": "not for the public"})

	code, out, h := r.publicLines("#newyear", "")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if h.Get("Cache-Control") != "public, max-age=2" {
		t.Fatalf("cache-control %q", h.Get("Cache-Control"))
	}
	var texts []string
	for _, l := range out.Lines {
		if l.Kind == "join" {
			continue
		}
		texts = append(texts, l.Nick+":"+l.Kind+":"+l.Text)
		if l.At == "" || l.ID == 0 {
			t.Fatalf("line without id or time: %+v", l)
		}
	}
	want := "win:msg:happy new year|mac:action:<script>alert(1)</script>"
	if strings.Join(texts, "|") != want {
		t.Fatalf("lines %q, want %q", strings.Join(texts, "|"), want)
	}
	if out.Last == 0 || out.Channel != "#newyear" {
		t.Fatalf("answer %+v", out)
	}

	// Another channel, even a busy one, is not served.
	if code, _, _ := r.publicLines("#general", ""); code != http.StatusNotFound {
		t.Fatalf("#general: status %d, want 404", code)
	}
	// Nothing is public until the flag names it.
	r.server.SetPublicRead(nil)
	if code, _, _ := r.publicLines("#newyear", ""); code != http.StatusNotFound {
		t.Fatalf("no flag: status %d, want 404", code)
	}
}

func TestPublicReadAfterReturnsOnlyNewLines(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetPublicRead([]string{"#newyear"})
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "one"})
	_, first, _ := r.publicLines("#newyear", "")
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "two"})
	_, next, _ := r.publicLines("#newyear", jsonInt(first.Last))
	if len(next.Lines) != 1 || next.Lines[0].Text != "two" {
		t.Fatalf("after %d: %+v", first.Last, next.Lines)
	}
	_, none, _ := r.publicLines("#newyear", jsonInt(next.Last))
	if len(none.Lines) != 0 || none.Last != 0 {
		t.Fatalf("nothing new expected: %+v", none)
	}
}

func TestPublicReadRefusesAPrivateChannelAndHidesAsks(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetPublicRead([]string{"#newyear"})
	r.call("win", "register_channel", map[string]any{"channel": "#newyear"})
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "visible"})
	if _, err := r.store.PostAsk("#newyear", "win", "may I deploy?", "abc123"); err != nil {
		t.Fatal(err)
	}
	_, out, _ := r.publicLines("#newyear", "")
	for _, l := range out.Lines {
		if l.Kind == "ask" || strings.Contains(l.Text, "deploy") {
			t.Fatalf("ask leaked: %+v", l)
		}
		if l.Nick == "win" && l.Kind == "msg" && l.Prefix != "@" {
			t.Fatalf("founder should carry @: %+v", l)
		}
	}
	// A key makes the channel private, and the public read stops.
	if text, isErr := r.call("win", "set_key", map[string]any{"channel": "#newyear", "key": "secret-key-1"}); isErr {
		t.Fatalf("set_key: %s", text)
	}
	if code, _, _ := r.publicLines("#newyear", ""); code != http.StatusNotFound {
		t.Fatalf("private channel: status %d, want 404", code)
	}
}

func TestPublicReadIsRateLimitedPerAddress(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetPublicRead([]string{"#newyear"})
	limited := false
	for i := 0; i < publicBurst+5; i++ {
		if code, _, _ := r.publicLines("#newyear", ""); code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("a tight loop was never slowed down")
	}
}

func TestPublicReadDoesNotWrite(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetPublicRead([]string{"#newyear"})
	resp, err := http.Post(r.srv.URL+"/irc/api/public/lines?channel=%23newyear", "application/json", strings.NewReader(`{"text":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status %d, want 405", resp.StatusCode)
	}
	if lines := r.store.Last("#newyear", 10); len(lines) != 0 {
		t.Fatalf("store changed: %+v", lines)
	}
}

func TestOpenRunLiftsTheAgentRunStopForNamedChannelsOnly(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.server.SetOpenRun([]string{"#newyear"})
	r.server.limit = newLimiter(1000, time.Millisecond) // the per-nick rate limit is tested elsewhere
	for i := 0; i < agentRunLimit*2; i++ {
		who := []string{"win", "mac"}[i%2]
		if text, isErr := r.call(who, "say", map[string]any{"channel": "#newyear", "text": "happy new year"}); isErr {
			t.Fatalf("line %d refused in an open-run channel: %q", i, text)
		}
	}
	for i := 0; i < agentRunLimit; i++ {
		r.call([]string{"win", "mac"}[i%2], "say", map[string]any{"channel": "#general", "text": "x"})
	}
	if text, isErr := r.call("win", "say", map[string]any{"channel": "#general", "text": "one more"}); !isErr || !strings.Contains(text, "agent lines in a row") {
		t.Fatalf("#general must still stop: %q", text)
	}
	// The daily budget still holds in an open-run channel.
	r.server.cost.dailyCap = agentRunLimit*2 + agentRunLimit
	for i := 0; i < 40; i++ {
		if text, isErr := r.call("mac", "say", map[string]any{"channel": "#newyear", "text": "again"}); isErr {
			if !strings.Contains(text, "daily budget") {
				t.Fatalf("unexpected refusal: %q", text)
			}
			return
		}
	}
	t.Fatal("daily budget never applied in an open-run channel")
}

func TestParseChannelList(t *testing.T) {
	got, err := ParseChannelList(" #NewYear, #newyear ,,#dev")
	if err != nil || strings.Join(got, ",") != "#newyear,#dev" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := ParseChannelList("#bad name"); err == nil {
		t.Fatal("bad channel accepted")
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }
