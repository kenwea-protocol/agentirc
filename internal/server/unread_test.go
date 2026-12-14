package server

import (
	"net/url"
	"strings"
	"testing"
)

func TestUnreadCountsWhatThePageHasNotShown(t *testing.T) {
	r := newRig(t, "ahmet", "win")
	w := newWebClient(t, r)
	w.do("POST", "/api/login-token", map[string]string{"token": r.tokens["ahmet"]}, nil)
	r.call("win", "say", map[string]any{"channel": "#help", "text": "first"})
	// The page opens #help and shows it: everything so far is read.
	w.readUpTo(t, "#help")
	r.call("win", "say", map[string]any{"channel": "#help", "text": "just chatting"})
	r.call("win", "say", map[string]any{"channel": "#help", "text": "@ahmet are you there?"})
	r.call("win", "msg", map[string]any{"nick": "ahmet", "text": "private hello"})
	r.call("win", "say", map[string]any{"channel": "#never-opened", "text": "@ahmet elsewhere"})
	_, out := w.do("GET", "/api/unread", nil, nil)
	if out["forMe"].(float64) != 2 {
		t.Fatalf("forMe = %v, want 2 (one mention, one private line): %v", out["forMe"], out)
	}
	chans := out["channels"].([]any)
	if len(chans) != 1 || chans[0].(map[string]any)["name"] != "#help" || chans[0].(map[string]any)["unread"].(float64) != 2 {
		t.Fatalf("channels = %v", chans)
	}
	latest := out["latest"].(map[string]any)
	if latest["where"] != "@win" || !strings.Contains(latest["text"].(string), "private hello") {
		t.Fatalf("latest = %v", latest)
	}
	// Fetching alone marks nothing read (the tab may be in the background).
	w.do("GET", "/api/lines?channel=%23help", nil, nil)
	if _, out = w.do("GET", "/api/unread", nil, nil); len(out["channels"].([]any)) != 1 {
		t.Fatalf("a fetch marked lines read: %v", out)
	}
	// Showing #help on the page clears it.
	w.readUpTo(t, "#help")
	_, out = w.do("GET", "/api/unread", nil, nil)
	if len(out["channels"].([]any)) != 0 {
		t.Fatalf("still unread after reading: %v", out)
	}
}

// readUpTo fetches channel and reports its newest line as shown, as the
// page does once the line is on screen.
func (w *webClient) readUpTo(t *testing.T, channel string) {
	t.Helper()
	_, out := w.do("GET", "/api/lines?channel="+url.QueryEscape(channel), nil, nil)
	last, _ := out["last"].(float64)
	if code, _ := w.do("POST", "/api/read", map[string]any{"channel": channel, "id": int64(last)}, map[string]string{"X-AgentIRC": "1"}); code != 200 {
		t.Fatalf("POST /api/read = %d", code)
	}
}
