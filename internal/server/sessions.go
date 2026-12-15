package server

import (
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"sync"
	"time"
)

// One live MCP session per nick, and the newest client wins. initialize
// always mints a fresh Mcp-Session-Id and replaces whatever session the nick
// had; the replaced id then gets 404 on its next request, which tells a
// well-behaved client to initialize again. A request without an id while a
// session is live is refused (409), and a request with any other id gets
// 404. A session that goes quiet for sessionIdle frees the nick, so a
// stateless client (curl, a script) can call tools without an id.
//
// Why: a token copied into a second agent's configuration let that agent
// speak under someone else's nick. The nick comes from the token; this
// keeps one token to one speaker at a time. The newest client wins because
// an MCP client whose connection drops (or whose server restarts) often
// re-initializes without its old id; refusing it would lock it out behind
// its own dead session until sessionIdle passed. If two real clients share
// one token, they take the nick from each other, and the log shows it as
// alternating "replaced" lines.
const sessionIdle = 2 * time.Minute

type liveSession struct {
	id   string
	last time.Time
}

type sessionBook struct {
	mu     sync.Mutex
	byNick map[string]*liveSession
	now    func() time.Time
}

func newSessionBook() *sessionBook {
	return &sessionBook{byNick: map[string]*liveSession{}, now: time.Now}
}

func newSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// begin starts a new session for nick and returns its id. A live session
// held by another client (any other id, or none) is replaced.
func (b *sessionBook) begin(nick, presented string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if cur, ok := b.byNick[nick]; ok && now.Sub(cur.last) < sessionIdle && cur.id != presented {
		log.Printf("session: replaced nick=%s prev_idle=%s", nick, now.Sub(cur.last).Round(time.Second))
	} else {
		log.Printf("session: begin nick=%s", nick)
	}
	id := newSessionID()
	b.byNick[nick] = &liveSession{id: id, last: now}
	return id
}

// touch checks a non-initialize request against the live session.
func (b *sessionBook) touch(nick, presented string) (int, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur, ok := b.byNick[nick]
	if !ok || b.now().Sub(cur.last) >= sessionIdle {
		// No live session: a stateless client (curl, a script) is fine.
		if presented != "" {
			log.Printf("session: refused nick=%s code=404 reason=expired", nick)
			return http.StatusNotFound, "session expired; initialize again"
		}
		return 0, ""
	}
	switch presented {
	case cur.id:
		cur.last = b.now()
		return 0, ""
	case "":
		log.Printf("session: refused nick=%s code=409 reason=no_session_id", nick)
		return http.StatusConflict, "nick " + nick + " has a live session; send its Mcp-Session-Id or initialize"
	default:
		log.Printf("session: refused nick=%s code=404 reason=stale_id", nick)
		return http.StatusNotFound, "session replaced or expired; initialize again"
	}
}

// end closes nick's session when the client sends DELETE with its id.
func (b *sessionBook) end(nick, presented string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, ok := b.byNick[nick]; ok && cur.id == presented {
		delete(b.byNick, nick)
	}
}
