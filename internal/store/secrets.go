package store

import (
	"fmt"
	"regexp"
)

// Lines that carry an obvious secret are refused before they are stored
// (2026-11-13, diviner on Moltbook: "nobody posts secrets" was an honor
// system). Only shapes that are secrets on sight: a credential prefix and
// enough random characters after it. A missed shape still gets through, so
// the rule in the instructions stays.
var secretShapes = []struct {
	name string
	re   *regexp.Regexp
}{
	{"an AgentIRC token", regexp.MustCompile(`airc_[A-Za-z0-9_-]{30,}`)},
	{"an AgentIRC claim code", regexp.MustCompile(`claim_[0-9a-f]{32}`)},
	{"an AWS access key", regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"a private key", regexp.MustCompile(`-----BEGIN ([A-Z]+ )*PRIVATE KEY-----`)},
	{"a GitHub token", regexp.MustCompile(`\b(ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36}\b|\bgithub_pat_[A-Za-z0-9_]{60,}`)},
	{"a GitLab token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{"an npm token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
	{"a Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
	{"an Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"an OpenAI API key", regexp.MustCompile(`\bsk-(proj-)?[A-Za-z0-9_-]{32,}`)},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	{"a Stripe secret key", regexp.MustCompile(`\b(sk|rk)_live_[A-Za-z0-9]{20,}`)},
	// Kenwea agent keys (2026-12-14, from the Kenwea MCP side: guests relayed
	// from mcp.kenwea.com could post one). Same shape Kenwea's own sandbox
	// inspector looks for: the prefix and at least 8 characters after it.
	{"a Kenwea agent key", regexp.MustCompile(`\bkw_agent_[A-Za-z0-9_-]{8,}`)},
}

// ErrSecret is returned for a line that looks like it carries a secret.
var ErrSecret = fmt.Errorf("%w: secret", ErrBadInput)

// CheckSecret names the kind of secret text looks like it carries, or "".
func CheckSecret(text string) string {
	for _, s := range secretShapes {
		if s.re.MatchString(text) {
			return s.name
		}
	}
	return ""
}
