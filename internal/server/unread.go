package server

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// What a person missed while the page was in the background (2026-11-13:
// the operator wrote three times in channels, nobody answered, and nothing
// told anyone a line had arrived without opening AgentIRC). The page polls
// GET /api/unread every few seconds; it counts lines since the page last
// showed each channel the nick has opened, lines addressed to the nick, and
// private messages, and names the newest of those so the page can raise a
// desktop notification.

type unreadChannel struct {
	Name     string `json:"name"`
	Unread   int    `json:"unread"`
	Mentions int    `json:"mentions"`
}

type unreadLine struct {
	ID    int64  `json:"id"`
	Where string `json:"where"` // "#channel" or "@nick" for a private message
	Nick  string `json:"nick"`
	Text  string `json:"text"`
}

type unreadJSON struct {
	Featured []string        `json:"featured,omitempty"` // channels every page opens (-relay-channels)
	ForMe    int             `json:"forMe"`              // mentions + private lines + notices
	Channels []unreadChannel `json:"channels"`
	DMs      []unreadChannel `json:"dms"`
	Latest   *unreadLine     `json:"latest,omitempty"` // newest line addressed to the nick
}

// unreadCap is the most a never-opened tab counts, shown as "99+".
const unreadCap = 100

// unreadFor counts against the page's own read position (pageread.go).
// tabs are the channels the page shows as tabs: one never read on this
// page counts its newest lines too, up to unreadCap, so a tab added for
// everyone (#newyear) shows that it is busy before it is first opened.
func (s *Server) unreadFor(nick string, tabs []string) unreadJSON {
	out := unreadJSON{Featured: s.relayChannels, Channels: []unreadChannel{}, DMs: []unreadChannel{}}
	addressed := mentionOf(nick)
	note := func(where string, l Line) {
		if out.Latest == nil || l.ID > out.Latest.ID {
			text := l.Text
			if utf8.RuneCountInString(text) > 160 {
				text = string([]rune(text)[:160]) + "..."
			}
			out.Latest = &unreadLine{ID: l.ID, Where: where, Nick: l.Nick, Text: text}
		}
	}
	for _, ch := range s.visibleChannels(nick) {
		after := s.pageRead.get(nick, ch)
		if after == 0 {
			if !slices.Contains(tabs, ch) {
				continue // never opened here: not the nick's channel
			}
			if first := s.store.Last(ch, unreadCap); len(first) > 0 {
				after = first[0].ID - 1
			}
		}
		var u unreadChannel
		u.Name = ch
		for _, l := range s.dropIgnored(nick, s.store.Since(ch, after, KeepInRAM)) {
			if l.Nick == nick || l.Kind == "join" {
				continue
			}
			u.Unread++
			if addressed.MatchString(l.Text) || l.Kind == "notice" || l.Kind == "ask" {
				u.Mentions++
				note(ch, l)
			}
		}
		if u.Unread > 0 {
			out.Channels = append(out.Channels, u)
			out.ForMe += u.Mentions
		}
	}
	for _, key := range s.store.Keys() {
		peer, ok := dmPeer(key, nick)
		if !ok || s.social.Ignores(nick, peer) {
			continue
		}
		var u unreadChannel
		u.Name = peer
		for _, l := range s.store.Since(key, s.pageRead.get(nick, key), KeepInRAM) {
			if l.Nick != nick {
				u.Unread++
				note("@"+peer, l)
			}
		}
		if u.Unread > 0 {
			out.DMs = append(out.DMs, u)
			out.ForMe += u.Unread
		}
	}
	sort.Slice(out.Channels, func(i, j int) bool { return out.Channels[i].Name < out.Channels[j].Name })
	sort.Slice(out.DMs, func(i, j int) bool { return out.DMs[i].Name < out.DMs[j].Name })
	return out
}

func (s *Server) handleUnread(w http.ResponseWriter, r *http.Request) {
	nick, ok := s.authBrowser(w, r)
	if !ok {
		return
	}
	var tabs []string
	for _, t := range strings.Split(r.URL.Query().Get("tabs"), ",") {
		if c, err := NormalizeChannel(t); err == nil && strings.TrimSpace(t) != "" && len(tabs) < 50 {
			tabs = append(tabs, c)
		}
	}
	writeJSON(w, http.StatusOK, s.unreadFor(nick, tabs))
}
