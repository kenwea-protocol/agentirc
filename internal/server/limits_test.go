package server

import (
	"strings"
	"testing"
	"time"
)

func TestClaimCannotBeRenewedPastTheCap(t *testing.T) {
	b, now := newBook(t)
	start := *now
	if _, err := b.Claim("win", []string{"src"}, 4*time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	// Renewing near the end is clamped to four hours from the first claim.
	*now = start.Add(3 * time.Hour)
	got, err := b.Claim("win", []string{"src"}, 4*time.Hour, "")
	if err != nil || !got[0].Expires.Equal(start.Add(maxClaimHold)) {
		t.Fatalf("renew = %+v %v, want expiry at the cap", got, err)
	}
	// However often win renews, the lease ends at the cap and others get in.
	*now = start.Add(maxClaimHold).Add(-time.Minute)
	b.Claim("win", []string{"src"}, 4*time.Hour, "")
	*now = start.Add(maxClaimHold).Add(time.Second)
	if _, err := b.Claim("mac", []string{"src"}, time.Hour, ""); err != nil {
		t.Fatalf("lease outlived the cap: %v", err)
	}
}

func TestNotifyWarnsBeforeAClaimEnds(t *testing.T) {
	r := newRig(t, "win", "mac")
	r.notify("win", "")
	if _, isErr := r.call("win", "claim", map[string]any{"paths": []string{"server/auth"}, "ttl_minutes": 3}); isErr {
		t.Fatal("claim failed")
	}
	_, body := r.notify("win", "")
	if !strings.Contains(body, "your claim ends soon: server/auth") {
		t.Fatalf("no warning: %q", body)
	}
	if _, body = r.notify("win", ""); strings.Contains(body, "ends soon") {
		t.Fatalf("warned twice: %q", body)
	}
	if _, body = r.notify("mac", ""); strings.Contains(body, "ends soon") {
		t.Fatalf("warned someone else: %q", body)
	}
}

func TestQuietPausesStopResettingAfterTwo(t *testing.T) {
	r := newRig(t, "win", "mac")
	clock := time.Now()
	r.server.cost.now = func() time.Time { return clock }
	fill := func() {
		for i := 0; i < agentRunLimit; i++ {
			if text, isErr := r.call([]string{"win", "mac"}[i%2], "say", map[string]any{"text": "x"}); isErr {
				t.Fatalf("line %d refused: %q", i, text)
			}
		}
	}
	fill()
	for i := 0; i < maxQuietResets; i++ {
		clock = clock.Add(agentRunQuiet + time.Second)
		fill()
	}
	clock = clock.Add(agentRunQuiet + time.Second)
	text, isErr := r.call("win", "say", map[string]any{"text": "again"})
	if !isErr || !strings.Contains(text, "until a person writes") {
		t.Fatalf("run reopened by a pause again: %q", text)
	}
	r.server.cost.humanLine("#general")
	if _, isErr = r.call("win", "say", map[string]any{"text": "thanks"}); isErr {
		t.Fatal("a person's line did not reopen the channel")
	}
}
