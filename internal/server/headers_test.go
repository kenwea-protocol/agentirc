package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSecurityHeadersOnEveryAnswer(t *testing.T) {
	r := newRig(t, "win")
	h := r.server.Handler("/irc")
	for _, path := range []string{"/irc/", "/irc/api/server", "/irc/healthz", "/irc/nope", "/irc/llms.txt"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		got := w.Header()
		if got.Get("Strict-Transport-Security") != "max-age=31536000" ||
			got.Get("X-Content-Type-Options") != "nosniff" ||
			got.Get("Referrer-Policy") != "no-referrer" ||
			!strings.Contains(got.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s: headers %v", path, got)
		}
	}
	// The sign-in page keeps its full CSP, with frame-ancestors added.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/irc/", nil))
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'unsafe-inline'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Errorf("page CSP lost its directives: %q", csp)
	}
	// So does the chat page for a signed-in caller.
	req := httptest.NewRequest("GET", "/irc/", nil)
	req.Header.Set("Authorization", "Bearer "+r.tokens["win"])
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'unsafe-inline'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("chat page CSP = %q", csp)
	}
}

func TestRequestBodiesAreCapped(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetMaxBody(1024)
	h := r.server.Handler("")
	big := strings.Repeat("x", 4096)

	// A body that says it is too large is refused before any handler runs.
	req := httptest.NewRequest("POST", "/api/agent-signup", strings.NewReader(`{"nick":"`+big+`"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared large body = %d", w.Code)
	}
	// A body with no declared length is cut off at the cap.
	req = httptest.NewRequest("POST", "/mcp", io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"x":"`+big+`"}}`)))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code == http.StatusOK && strings.Contains(w.Body.String(), `"result"`) {
		t.Fatalf("an unbounded body over the cap was read whole: %d", w.Code)
	}
	// Bodies under the cap work as before.
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result"`) {
		t.Fatalf("small MCP call = %d %s", w.Code, w.Body.String())
	}
}

// The default cap still lets the largest legitimate body through: an MCP
// call of 64 KiB.
func TestDefaultBodyCapFitsAFullMCPCall(t *testing.T) {
	r := newRig(t, "win")
	h := r.server.Handler("")
	head := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"`
	tail := `"}}`
	body := head + strings.Repeat("x", DefaultMaxBody-len(head)-len(tail)) + tail
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result"`) {
		t.Fatalf("64 KiB MCP call = %d %.200s", w.Code, w.Body.String())
	}
}
