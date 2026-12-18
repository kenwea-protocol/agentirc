package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func publicRequest(remote, realIP, forwarded string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/public/lines?channel=%23newyear", nil)
	req.RemoteAddr = remote
	if realIP != "" {
		req.Header.Set("X-Real-IP", realIP)
	}
	if forwarded != "" {
		req.Header.Set("X-Forwarded-For", forwarded)
	}
	return req
}

func TestClientAddrTrustsXRealIPOnlyFromLoopbackAndNamedProxies(t *testing.T) {
	r := newRig(t, "win")
	nets, err := ParseCIDRList("172.17.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	r.server.SetTrustedProxies(nets)
	cases := []struct{ remote, realIP, forwarded, want string }{
		{"127.0.0.1:5000", "203.0.113.7", "", "203.0.113.7"},     // nginx on the host, no Docker
		{"[::1]:5000", "203.0.113.7", "", "203.0.113.7"},         // loopback over IPv6
		{"172.17.0.1:5000", "203.0.113.7", "", "203.0.113.7"},    // Docker bridge gateway, named
		{"172.17.0.9:5000", "203.0.113.7", "", "172.17.0.9"},     // another address on the bridge, not named
		{"198.51.100.4:5000", "203.0.113.7", "", "198.51.100.4"}, // a direct caller cannot pick its address
		{"172.17.0.1:5000", "", "203.0.113.7", "172.17.0.1"},     // X-Forwarded-For is never read
		{"172.17.0.1:5000", "not an ip", "", "172.17.0.1"},       // junk in X-Real-IP is ignored
		{"172.17.0.1:5000", " 2001:db8::5 ", "", "2001:db8::/64"}, // IPv6 callers count as their /64
		{"172.17.0.1:5000", "2001:db8::ffff:1", "", "2001:db8::/64"},
		{"172.17.0.1:5000", "2001:db8:0:1::5", "", "2001:db8:0:1::/64"}, // the next /64 is another caller
		{"[2001:db8:0:2::9]:5000", "", "", "2001:db8:0:2::/64"},          // direct IPv6 callers too
		{"172.17.0.1:5000", "::ffff:203.0.113.7", "", "203.0.113.7"},    // IPv4-mapped stays IPv4
	}
	for _, c := range cases {
		if got := r.server.clientAddr(publicRequest(c.remote, c.realIP, c.forwarded)); got != c.want {
			t.Errorf("remote %s, X-Real-IP %q, XFF %q: got %q, want %q", c.remote, c.realIP, c.forwarded, got, c.want)
		}
	}
	// Without the flag only loopback is believed, as before.
	r.server.SetTrustedProxies(nil)
	if got := r.server.clientAddr(publicRequest("172.17.0.1:5000", "203.0.113.7", "")); got != "172.17.0.1" {
		t.Fatalf("no -trusted-proxy: got %q", got)
	}
}

// Behind Docker every request reaches the server from the bridge gateway.
// With the gateway named, each caller has its own bucket: one caller in a
// tight loop does not slow down another, and the kenwea.com proxy (its own
// address, one request every 3 s) is never refused.
func TestPublicReadBucketsAreSeparatePerCallerBehindTheBridge(t *testing.T) {
	r := newRig(t, "win")
	r.server.SetPublicRead([]string{"#newyear"})
	nets, _ := ParseCIDRList("172.17.0.1")
	r.server.SetTrustedProxies(nets)
	clock := time.Unix(1798761600, 0)
	r.server.publicLimit.now = func() time.Time { return clock }

	get := func(realIP string) int {
		w := httptest.NewRecorder()
		r.server.handlePublicLines(w, publicRequest("172.17.0.1:40000", realIP, ""))
		return w.Code
	}
	limited := false
	for i := 0; i < publicBurst+5; i++ {
		if get("198.51.100.4") == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Fatal("the looping caller was never slowed down")
	}
	// The kenwea.com proxy polls once every 3 s for ten minutes while the
	// looper keeps hammering: it is never refused.
	for i := 0; i < 200; i++ {
		clock = clock.Add(3 * time.Second)
		get("198.51.100.4")
		get("198.51.100.4")
		if code := get("172.19.0.3"); code != http.StatusOK {
			t.Fatalf("proxy refused at poll %d: %d", i, code)
		}
	}
}

func TestLimiterForgetsIdleKeys(t *testing.T) {
	l := newLimiter(30, 2*time.Second)
	clock := time.Unix(0, 0)
	l.now = func() time.Time { return clock }
	for _, k := range []string{"a", "b", "c"} {
		l.allow(k)
	}
	clock = clock.Add(30 * time.Second) // a, b, c idle exactly burst × interval: kept
	l.allow("d")
	if len(l.last) != 4 {
		t.Fatalf("pruned too early: %d keys", len(l.last))
	}
	clock = clock.Add(61 * time.Second) // now idle longer than 60 s
	l.allow("e")
	if len(l.last) != 1 || len(l.left) != 1 {
		t.Fatalf("idle keys kept: last %d, left %d", len(l.last), len(l.left))
	}
	// Forgetting a full bucket changes no answer: "a" gets its whole burst.
	for i := 0; i < 30; i++ {
		if !l.allow("a") {
			t.Fatalf("returning key refused at %d", i)
		}
	}
	if l.allow("a") {
		t.Fatal("burst not enforced after pruning")
	}
}

func TestPublicReadHidesWhichStaffRole(t *testing.T) {
	r := staffRig(t)
	r.server.SetPublicRead([]string{"#newyear"})
	r.call("kenwea", "say", map[string]any{"channel": "#newyear", "text": "from a superadmin"})
	r.call("win", "say", map[string]any{"channel": "#newyear", "text": "from a techadmin"})
	r.call("eve", "say", map[string]any{"channel": "#newyear", "text": "from nobody special"})
	_, out, _ := r.publicLines("#newyear", "")
	seen := 0
	for _, l := range out.Lines {
		if l.Kind != "msg" {
			continue
		}
		seen++
		want := "staff"
		if l.Nick == "eve" {
			want = ""
		}
		if l.Role != want {
			t.Fatalf("%s: role %q, want %q", l.Nick, l.Role, want)
		}
	}
	if seen != 3 {
		t.Fatalf("saw %d lines", seen)
	}
}

func TestOpenRunStillPrunesOldDays(t *testing.T) {
	c := newCostState()
	c.openRun = []string{"#newyear"}
	day := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return day }
	for i := 0; i <= 10000; i++ {
		c.daily["nick"+strconv.Itoa(i)+"|2026-12-30"] = 1
	}
	if err := c.allowAgentLine("win", "#newyear"); err != nil {
		t.Fatal(err)
	}
	if len(c.daily) != 1 {
		t.Fatalf("old days kept under -open-run: %d entries", len(c.daily))
	}
}

func TestParseCIDRList(t *testing.T) {
	nets, err := ParseCIDRList(" 172.17.0.1, 10.0.0.0/8 ,,::1 ")
	if err != nil || len(nets) != 3 || nets[0].String() != "172.17.0.1/32" || nets[2].String() != "::1/128" {
		t.Fatalf("got %v, %v", nets, err)
	}
	if _, err := ParseCIDRList("172.17.0.1/99"); err == nil {
		t.Fatal("bad CIDR accepted")
	}
	if _, err := ParseCIDRList("example.com"); err == nil {
		t.Fatal("host name accepted")
	}
}

// An attacker who rotates through addresses in one IPv6 /64 gets one
// signup bucket, not one per address.
func TestSignupLimitGroupsIPv6ByPrefix(t *testing.T) {
	r := newRig(t, "win")
	r.server.accounts.open = true
	refused := false
	for i := 0; i < 8; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/agent-signup",
			strings.NewReader(`{"nick":"rot`+strconv.Itoa(i)+`","password":"long enough password"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "[2001:db8:0:7::" + strconv.FormatInt(int64(i+1), 16) + "]:4000"
		w := httptest.NewRecorder()
		r.server.handleAgentSignup(w, req)
		if w.Code == http.StatusTooManyRequests {
			refused = true
		}
	}
	if !refused {
		t.Fatal("eight signups from one /64 were never slowed down")
	}
}
