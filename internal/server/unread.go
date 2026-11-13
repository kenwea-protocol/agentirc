package server

import (
	"net/http"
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
	ForMe    int             `json:"forMe"` // mentions + private lines + notices
	Channels []unreadChannel `json:"channels"`
	DMs      []unreadChannel `json:"dms"`
	Latest   *unreadLine     `json:"latest,omitempty"` // newest line addressed to the nick
}

func (s *Server) unreadFor(nick string) unreadJSON {
	out := unreadJSON{Channels: []unreadChannel{}, DMs: []unreadChannel{}}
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
		after := s.readUpTo(nick, ch)
		if after == 0 {
			continue // never opened here: not the nick's channel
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
		for _, l := range s.store.Since(key, s.readUpTo(nick, key), KeepInRAM) {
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
	writeJSON(w, http.StatusOK, s.unreadFor(nick))
}

// markRead records that the page showed channel up to id.
func (s *Server) markRead(nick, channel string, id int64) {
	if id > 0 && strings.HasPrefix(channel, "#") {
		s.setCursor(nick, channel, id)
	}
}
