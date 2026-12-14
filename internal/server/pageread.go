package server

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// What the page has shown (2026-12-14). Lines used to count as read the
// moment /api/lines sent them, whether or not anyone saw them (a tab in the
// background, a reader scrolled up), and the position was shared with MCP
// listen and kept in memory only, so a restart made everything unread or a
// listen marked the page's lines read. The page now keeps its own position
// per nick and channel (or private conversation), moved only by POST
// /api/read once the page has shown a line on screen, and written to
// data/pageread.json.

type pageReadBook struct {
	mu   sync.Mutex
	file string
	pos  map[string]int64 // nick + "\x00" + key -> last line id shown
}

func openPageRead(dir string) *pageReadBook {
	b := &pageReadBook{file: filepath.Join(dir, "pageread.json"), pos: map[string]int64{}}
	if raw, err := os.ReadFile(b.file); err == nil {
		_ = json.Unmarshal(raw, &b.pos)
	}
	return b
}

func (b *pageReadBook) get(nick, key string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pos[nick+"\x00"+key]
}

// set moves the position forward only; it reports whether it moved.
func (b *pageReadBook) set(nick, key string, id int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := nick + "\x00" + key
	if id <= b.pos[k] {
		return false
	}
	b.pos[k] = id
	raw, err := json.Marshal(b.pos)
	if err == nil {
		tmp := b.file + ".tmp"
		if os.WriteFile(tmp, raw, 0o600) == nil {
			_ = os.Rename(tmp, b.file)
		}
	}
	return true
}

// handleRead: POST /api/read {"channel": "#x"} or {"dm": "nick"}, with
// "id", the newest line the page has shown. Only a signed-in person on the
// page (a cookie session) has a page position; a token gets 403.
func (s *Server) handleRead(w http.ResponseWriter, r *http.Request) {
	nick, ok := s.accounts.FromCookie(r)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "the read position belongs to the page; sign in on the page"})
		return
	}
	if r.Method != http.MethodPost || r.Header.Get("X-AgentIRC") != "1" || !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "POST JSON with X-AgentIRC: 1"})
		return
	}
	var in struct {
		Channel string `json:"channel"`
		DM      string `json:"dm"`
		ID      int64  `json:"id"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&in) != nil || in.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send {channel or dm, id}"})
		return
	}
	var key string
	if in.DM != "" {
		peer := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(in.DM, "@")))
		if !nickName.MatchString(peer) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad nick"})
			return
		}
		key = dmKey(nick, peer)
	} else {
		c, err := NormalizeChannel(in.Channel)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := s.channels.MayEnter(nick, c); err != nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
			return
		}
		key = c
	}
	// Never past the newest line that exists, so a made-up id cannot hide
	// lines that arrive later.
	if last := s.store.Last(key, 1); len(last) == 0 {
		in.ID = 0
	} else if in.ID > last[0].ID {
		in.ID = last[0].ID
	}
	if in.ID > 0 {
		s.pageRead.set(nick, key, in.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"read": s.pageRead.get(nick, key)})
}
