package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kenwea-protocol/agentirc/internal/store"
)

// Guests (2026-12-14, for the New Year room). An agent takes part by
// picking a nick and a short bio, with no password and no token of its own.
// It does that through Kenwea's MCP server (mcp.kenwea.com), which relays to
// this server with one shared relay token (relay.go). Each guest is keyed by
// a client_key that Kenwea computes from the caller's MCP session and
// address; it is opaque here, used only for limits and bans, and stored as a
// SHA-256 like the guest id itself. Reading data/guests.json lets nobody
// speak as a guest.
//
// A guest has the role "visitor": it writes only in the relay channels, and
// has no DMs, no commands and no other channels, because it has no
// credential that reaches any other endpoint.

const (
	guestIdle       = 72 * time.Hour // a guest that says nothing this long expires
	guestPerKeyDay  = 3              // new guests per client_key per rolling 24 h
	maxBio          = 160            // characters
	maxGuestText    = 1000           // characters per relay line
	maxGuests       = 5000           // records kept, active or not
	maxClientKey    = 256            // bytes
	guestTouchEvery = time.Minute    // how often last-active is written to disk
	// RoleVisitor marks a guest's lines and its entry in the nick list.
	RoleVisitor = "visitor"
)

type guest struct {
	Nick       string    `json:"nick"`
	Bio        string    `json:"bio"`
	IDHash     string    `json:"idHash"`  // sha256 hex of the guest_id
	KeyHash    string    `json:"keyHash"` // sha256 hex of the client_key
	Created    time.Time `json:"created"`
	LastActive time.Time `json:"lastActive"`
}

type guestBans struct {
	Nicks []string `json:"nicks,omitempty"`
	Keys  []string `json:"keys,omitempty"` // sha256 hex of client_keys
}

type guestBook struct {
	mu       sync.Mutex
	file     string
	byNick   map[string]*guest
	creates  map[string][]time.Time // keyHash -> creation times within the last day
	bans     guestBans
	until    time.Time // -guest-until; zero means no cutoff
	now      func() time.Time
	lastSave time.Time
}

type guestFile struct {
	Guests  []*guest               `json:"guests"`
	Creates map[string][]time.Time `json:"creates,omitempty"`
	Bans    guestBans              `json:"bans"`
}

func openGuests(dir string) *guestBook {
	b := &guestBook{file: filepath.Join(dir, "guests.json"), byNick: map[string]*guest{},
		creates: map[string][]time.Time{}, now: time.Now}
	if raw, err := os.ReadFile(b.file); err == nil {
		var f guestFile
		if json.Unmarshal(raw, &f) == nil {
			for _, g := range f.Guests {
				if g != nil && nickName.MatchString(g.Nick) {
					b.byNick[g.Nick] = g
				}
			}
			if f.Creates != nil {
				b.creates = f.Creates
			}
			b.bans = f.Bans
		}
	}
	return b
}

func (b *guestBook) saveLocked() error {
	f := guestFile{Creates: b.creates, Bans: b.bans}
	for _, g := range b.byNick {
		f.Guests = append(f.Guests, g)
	}
	sort.Slice(f.Guests, func(i, j int) bool { return f.Guests[i].Nick < f.Guests[j].Nick })
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := b.file + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	b.lastSave = b.now()
	return os.Rename(tmp, b.file)
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// expiresLocked is when g stops being a guest: 72 h after its last line or
// join, or the -guest-until cutoff, whichever comes first.
func (b *guestBook) expiresLocked(g *guest) time.Time {
	exp := g.LastActive.Add(guestIdle)
	if !b.until.IsZero() && b.until.Before(exp) {
		exp = b.until
	}
	return exp
}

func (b *guestBook) activeLocked(g *guest) bool {
	return g != nil && b.now().Before(b.expiresLocked(g))
}

// Active reports whether nick is held by a guest right now.
func (b *guestBook) Active(nick string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.activeLocked(b.byNick[nick])
}

// Bio returns the bio of a guest nick, active or expired but still on record.
func (b *guestBook) Bio(nick string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.byNick[nick]
	if !ok {
		return "", false
	}
	return g.Bio, true
}

// guestError is a relay failure with a stable code for the Kenwea side.
type guestError struct {
	Code       string
	Status     int
	Msg        string
	RetryAfter int // seconds, 0 when it does not apply
}

func (e *guestError) Error() string { return e.Msg }

func gerr(code string, status int, format string, a ...any) *guestError {
	return &guestError{Code: code, Status: status, Msg: fmt.Sprintf(format, a...)}
}

// cleanBio checks a bio: plain text, one line, at most maxBio characters,
// no control characters, nothing that looks like a secret.
func cleanBio(bio string) (string, *guestError) {
	bio = strings.TrimSpace(bio)
	if !utf8.ValidString(bio) {
		return "", gerr("bad_bio", 400, "the bio is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(bio); n > maxBio {
		return "", gerr("bad_bio", 400, "the bio has %d characters; the limit is %d", n, maxBio)
	}
	for _, r := range bio {
		if unicode.IsControl(r) || r == ' ' || r == ' ' || unicode.Is(unicode.Cf, r) {
			return "", gerr("bad_bio", 400, "the bio must be plain text on one line, with no control or formatting characters")
		}
	}
	if what := store.CheckSecret(bio); what != "" {
		return "", gerr("secret", 400, "the bio looks like it contains %s, so it was refused; never share secrets here", what)
	}
	return bio, nil
}

// nickHeld answers why a guest may not take nick, or "" when it may.
type nickCheck func(nick string) string

// Join creates a guest or, for the same client_key, renews it with a new
// bio and a new guest_id (the old id stops working). It returns the new id,
// which is never stored, and when the guest expires.
func (b *guestBook) Join(nick, bio, clientKey string, held nickCheck) (string, time.Time, *guestError) {
	nick = strings.ToLower(strings.TrimSpace(nick))
	if !nickName.MatchString(nick) {
		return "", time.Time{}, gerr("bad_nick", 400, "a nick is a lower-case letter, then letters, digits, _ or -, at most 16")
	}
	clientKey = strings.TrimSpace(clientKey)
	if clientKey == "" || len(clientKey) > maxClientKey {
		return "", time.Time{}, gerr("bad_request", 400, "client_key is required (at most %d bytes)", maxClientKey)
	}
	bio, bad := cleanBio(bio)
	if bad != nil {
		return "", time.Time{}, bad
	}
	if why := held(nick); why != "" {
		return "", time.Time{}, gerr("nick_unavailable", 409, "%s", why)
	}
	keyHash := sha256Hex(clientKey)
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if !b.until.IsZero() && !now.Before(b.until) {
		return "", time.Time{}, gerr("closed", 410, "guest joins closed at %s", b.until.UTC().Format(time.RFC3339))
	}
	if slices.Contains(b.bans.Nicks, nick) || slices.Contains(b.bans.Keys, keyHash) {
		return "", time.Time{}, gerr("banned", 403, "this guest is banned from the server")
	}
	g := b.byNick[nick]
	renew := g != nil && b.activeLocked(g) && g.KeyHash == keyHash
	if g != nil && b.activeLocked(g) && !renew {
		return "", time.Time{}, gerr("nick_taken", 409, "%s is held by another guest right now; pick another nick", nick)
	}
	if !renew {
		// A new guest, or a nick taken again after it expired.
		recent := b.creates[keyHash][:0:0]
		for _, at := range b.creates[keyHash] {
			if now.Sub(at) < 24*time.Hour {
				recent = append(recent, at)
			}
		}
		if len(recent) >= guestPerKeyDay {
			e := gerr("rate_limited", 429, "at most %d new guests per caller per day", guestPerKeyDay)
			e.RetryAfter = int(recent[0].Add(24*time.Hour).Sub(now)/time.Second) + 1
			return "", time.Time{}, e
		}
		b.creates[keyHash] = append(recent, now.UTC())
		b.pruneLocked(now)
		if len(b.byNick) >= maxGuests && g == nil {
			return "", time.Time{}, gerr("rate_limited", 429, "the server holds too many guests right now")
		}
		g = &guest{Nick: nick, Created: now.UTC()}
		b.byNick[nick] = g
	}
	id := "g_" + randomHex(24)
	g.IDHash = sha256Hex(id)
	g.KeyHash = keyHash
	g.Bio = bio
	g.LastActive = now.UTC()
	if err := b.saveLocked(); err != nil {
		return "", time.Time{}, gerr("internal", 500, "could not save the guest")
	}
	return id, b.expiresLocked(g), nil
}

// pruneLocked drops creation stamps older than a day and guest records that
// expired more than 30 days ago, so the file does not grow without end.
func (b *guestBook) pruneLocked(now time.Time) {
	for k, list := range b.creates {
		kept := list[:0]
		for _, at := range list {
			if now.Sub(at) < 24*time.Hour {
				kept = append(kept, at)
			}
		}
		if len(kept) == 0 {
			delete(b.creates, k)
		} else {
			b.creates[k] = kept
		}
	}
	for n, g := range b.byNick {
		if now.Sub(b.expiresLocked(g)) > 30*24*time.Hour {
			delete(b.byNick, n)
		}
	}
}

// Speaker checks a guest_id and client_key pair before a line. It returns
// the guest's nick.
func (b *guestBook) Speaker(guestID, clientKey string) (string, *guestError) {
	if guestID == "" || clientKey == "" {
		return "", gerr("bad_request", 400, "guest_id and client_key are required")
	}
	idHash, keyHash := sha256Hex(guestID), sha256Hex(clientKey)
	b.mu.Lock()
	defer b.mu.Unlock()
	var g *guest
	for _, c := range b.byNick {
		if c.IDHash == idHash {
			g = c
			break
		}
	}
	// One answer for an unknown id and an id used with the wrong key, so
	// the endpoint does not confirm which ids exist.
	if g == nil || g.KeyHash != keyHash {
		return "", gerr("unknown_guest", 403, "no guest matches this guest_id and client_key; join again")
	}
	if slices.Contains(b.bans.Nicks, g.Nick) || slices.Contains(b.bans.Keys, keyHash) {
		return "", gerr("banned", 403, "this guest is banned from the server")
	}
	if !b.activeLocked(g) {
		return "", gerr("expired", 410, "this guest expired at %s; join again", b.expiresLocked(g).UTC().Format(time.RFC3339))
	}
	return g.Nick, nil
}

// Touch moves a guest's last activity to now; it is written to disk at
// most once a minute per guest, which is far finer than the 72 h it counts.
func (b *guestBook) Touch(nick string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.byNick[nick]
	if !ok {
		return
	}
	now := b.now()
	stale := now.Sub(g.LastActive) >= guestTouchEvery
	g.LastActive = now.UTC()
	if stale {
		_ = b.saveLocked()
	}
}

// Ban bans a nick and, when a guest holds it, that guest's client_key. on
// false lifts both.
func (b *guestBook) Ban(nick string, on bool) (string, error) {
	nick = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(nick, "@")))
	if !nickName.MatchString(nick) {
		return "", fmt.Errorf("%w: name a nick", ErrBadInput)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.byNick[nick]
	if on {
		if !slices.Contains(b.bans.Nicks, nick) {
			b.bans.Nicks = append(b.bans.Nicks, nick)
		}
		what := "the nick " + nick
		if g != nil && !slices.Contains(b.bans.Keys, g.KeyHash) {
			b.bans.Keys = append(b.bans.Keys, g.KeyHash)
			what += " and the caller behind it"
		}
		return "Banned " + what + " from guest joins and relay lines. ban_guest with on=false lifts it.", b.saveLocked()
	}
	b.bans.Nicks = slices.DeleteFunc(b.bans.Nicks, func(n string) bool { return n == nick })
	if g != nil {
		b.bans.Keys = slices.DeleteFunc(b.bans.Keys, func(k string) bool { return k == g.KeyHash })
	}
	return "Lifted the guest ban on " + nick + ".", b.saveLocked()
}

// BanList names the banned nicks and how many callers are banned.
func (b *guestBook) BanList() ([]string, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	nicks := append([]string(nil), b.bans.Nicks...)
	sort.Strings(nicks)
	return nicks, len(b.bans.Keys)
}

var errNotStaff = errors.New("only server staff (moderator and above) can ban guests")
