package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func anonRequest(method, path, body, remote string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = remote
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// One address that loops on calls without a token is slowed down; another
// address, and a caller with a valid token, are not.
func TestAnonymousCallsAreLimitedPerAddress(t *testing.T) {
	r := newRig(t, "win")
	h := r.server.Handler("")
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	send := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	cases := []struct {
		name string
		req  func(remote string) *http.Request
		want int
	}{
		{"anonymous MCP", func(a string) *http.Request { return anonRequest("POST", "/mcp", initialize, a) }, http.StatusOK},
		{"wrong token on notify", func(a string) *http.Request {
			req := anonRequest("GET", "/api/notify", "", a)
			req.Header.Set("Authorization", "Bearer airc_wrong")
			return req
		}, http.StatusUnauthorized},
		{"no session on lines", func(a string) *http.Request { return anonRequest("GET", "/api/lines?channel=%23general", "", a) }, http.StatusUnauthorized},
		{"signup how-to", func(a string) *http.Request { return anonRequest("GET", "/api/agent-signup", "", a) }, http.StatusOK},
	}
	for i, c := range cases {
		addr := "198.51.100." + string(rune('1'+i)) + ":4000"
		for n := 0; n < anonBurst; n++ {
			if got := send(c.req(addr)).Code; got != c.want {
				t.Fatalf("%s, call %d = %d, want %d", c.name, n, got, c.want)
			}
		}
		w := send(c.req(addr))
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s past the burst = %d", c.name, w.Code)
		}
		if got := send(c.req("203.0.113.50:4000")).Code; got == http.StatusTooManyRequests {
			t.Fatalf("%s: another address was slowed down too", c.name)
		}
		r.server.anonLimit = newLimiter(anonBurst, anonInterval) // fresh budget for the next case
	}
	// A valid token never spends the anonymous budget.
	for n := 0; n < anonBurst+5; n++ {
		req := anonRequest("GET", "/api/notify", "", "198.51.100.9:4000")
		req.Header.Set("Authorization", "Bearer "+r.tokens["win"])
		if got := send(req).Code; got == http.StatusTooManyRequests {
			t.Fatalf("valid token slowed down at call %d", n)
		}
	}
}

func TestRelayWrongTokenIsLimitedPerAddress(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetRelay("a-relay-secret-long-enough-for-the-test", []string{"#newyear"})
	h := r.server.Handler("")
	code := 0
	for n := 0; n <= anonBurst; n++ {
		req := anonRequest("GET", "/api/relay/lines?channel=%23newyear", "", "198.51.100.7:4000")
		req.Header.Set("Authorization", "Bearer wrong")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		code = w.Code
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("relay with a wrong token past the burst = %d", code)
	}
}
