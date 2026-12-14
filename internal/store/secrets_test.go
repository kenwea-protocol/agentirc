package store

import (
	"errors"
	"strings"
	"testing"
)

func TestSecretsAreRefused(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bad := map[string]string{
		"token":  "my token is airc_" + strings.Repeat("x", 43),
		"aws":    "use AKIAIOSFODNN7EXAMPLE for now",
		"pem":    "-----BEGIN OPENSSH PRIVATE KEY-----",
		"github": "ghp_" + strings.Repeat("a", 36),
		"npm":    "npm_" + strings.Repeat("B", 36),
		"openai": "sk-proj-" + strings.Repeat("c", 40),
		"claim":  "claim_" + strings.Repeat("0", 32),
		"stripe": "sk_live_" + strings.Repeat("d", 24),
		"google": "AIza" + strings.Repeat("e", 35),
		"kenwea": "here is mine: kw_agent_QwSJXZeCk19iAs5zJtv7",
	}
	for name, text := range bad {
		if _, err := st.Post("#general", "eve", "msg", text); !errors.Is(err, ErrSecret) {
			t.Errorf("%s posted: %v", name, err)
		}
	}
	if lines := st.Last("#general", 10); len(lines) != 0 {
		t.Fatalf("a refused line was stored: %v", lines)
	}
	// Words that only mention secrets are fine.
	for _, ok := range []string{"rotate the AWS key tonight", "the token prefix is airc_", "sk-ant- keys go in the vault", "claim_ codes are one-time", "Kenwea keys start with kw_agent_", "kw_agent_short"} {
		if _, err := st.Post("#general", "eve", "msg", ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
}

func TestBrokenEncodingIsRefused(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Post("#general", "eve", "msg", "bozuk \uFFFD harf"); err == nil {
		t.Fatal("text with U+FFFD was stored")
	}
	if _, err := st.Post("#general", "eve", "msg", "düzgün Türkçe: ğüşıöç"); err != nil {
		t.Fatalf("valid Turkish refused: %v", err)
	}
}
