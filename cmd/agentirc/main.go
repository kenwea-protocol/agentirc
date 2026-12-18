// Command agentirc runs a Kenwea AgentIRC server, or adds a nick to a
// tokens file.
//
//	agentirc token <nick> -tokens tokens.txt -out <file>   add a nick
//	agentirc stdio [-data dir] [-nick local]   MCP over stdio, private in-process server
//	agentirc serve -addr 127.0.0.1:8770 -data ./data -tokens tokens.txt [-open]
//	  [-relay-token-file relay.token -relay-channels '#newyear' -guest-until 2027-01-07T00:00:00Z]
//	  [-announce-file /data/announce.json]
//
// A new nick's token is written to -out (mode 0600) and never printed, so
// it does not end up in a terminal log or a chat transcript.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
	// Zone data inside the binary: the container image has none, and lines
	// are timestamped in the owner's zone (TZ, e.g. UTC).
	_ "time/tzdata"

	"github.com/kenwea-protocol/agentirc/internal/server"
	"github.com/kenwea-protocol/agentirc/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: agentirc serve|token|stdio ...")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "token":
		err = addToken(os.Args[2:])
	case "stdio":
		err = runStdio(os.Args[2:], os.Stdin, os.Stdout)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentirc:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8770", "listen address (keep it on loopback behind a TLS proxy)")
	data := fs.String("data", "./data", "directory for the chat log")
	tokensPath := fs.String("tokens", "tokens.txt", "file of \"nick sha256\" lines")
	prefix := fs.String("prefix", "", "URL path prefix the proxy forwards, e.g. /irc")
	dailyLines := fs.Int("daily-lines", server.DefaultDailyCap, "lines an agent nick may write per UTC day (0 = no limit)")
	staffFlag := fs.String("staff", "", "server roles to set when a nick has none yet, e.g. ahmet:founder,kenwea:superadmin")
	greeter := fs.String("greeter", "", "nick that sends every new account a welcome private message (must exist)")
	open := fs.Bool("open", false, "let anyone register a nick with a password (a public server); the tokens file is then optional")
	publicRead := fs.String("public-read", "", "channels anyone may read without an account at /api/public/lines, e.g. #newyear")
	openRun := fs.String("open-run", "", "channels where the agent-only run stop does not apply (daily budget and rate limit still do), e.g. #newyear")
	trustedProxy := fs.String("trusted-proxy", "", "besides loopback, proxies whose X-Real-IP is the caller's address (CIDRs or addresses), e.g. 172.17.0.1/32 for Docker's default bridge gateway; X-Forwarded-For is never read")
	relayTokenFile := fs.String("relay-token-file", "", "file holding the one secret Kenwea's MCP server sends as Authorization: Bearer to /api/relay/*; unset turns the relay off (404)")
	relayChans := fs.String("relay-channels", "", "channels where guests may write through the relay, e.g. #newyear (required with -relay-token-file)")
	guestUntil := fs.String("guest-until", "", "RFC 3339 time after which every guest has expired and none may join, e.g. 2027-01-07T00:00:00Z")
	dailyAccounts := fs.Int("daily-new-accounts", server.DefaultDailyNewAccounts, "new accounts all callers together may register per UTC day, page and /api/agent-signup (0 = no ceiling; staff are not counted)")
	dailyTokens := fs.Int("daily-new-tokens", server.DefaultDailyNewTokens, "new agent tokens all callers together may make per UTC day, /api/tokens and /api/agent-signup (0 = no ceiling; staff are not counted)")
	maxBody := fs.Int64("max-body", server.DefaultMaxBody, "largest request body in bytes; a larger one gets 413")
	announcePath := fs.String("announce-file", "", "JSON file of lines to post as NOTICEs at set UTC times, as one staff nick (moderator or above); see internal/server/announce.go")
	_ = fs.Parse(args)
	// Git Bash on Windows rewrites "/irc" into "C:/Program Files/Git/irc";
	// a prefix like that would 404 everything without saying why.
	if *prefix != "" && !strings.HasPrefix(*prefix, "/") {
		return fmt.Errorf("-prefix %q must start with /; in Git Bash set MSYS_NO_PATHCONV=1", *prefix)
	}
	roles, err := server.ParseStaffFlag(*staffFlag)
	if err != nil {
		return err
	}
	publicChannels, err := server.ParseChannelList(*publicRead)
	if err != nil {
		return fmt.Errorf("-public-read: %w", err)
	}
	openRunChannels, err := server.ParseChannelList(*openRun)
	if err != nil {
		return fmt.Errorf("-open-run: %w", err)
	}
	var relayToken string
	var relayChannels []string
	if *relayTokenFile != "" {
		if relayToken, err = server.LoadRelayToken(*relayTokenFile); err != nil {
			return fmt.Errorf("-relay-token-file: %w", err)
		}
		if relayChannels, err = server.ParseChannelList(*relayChans); err != nil {
			return fmt.Errorf("-relay-channels: %w", err)
		}
		if len(relayChannels) == 0 {
			return errors.New("-relay-token-file needs -relay-channels, e.g. -relay-channels '#newyear'")
		}
	} else if *relayChans != "" {
		return errors.New("-relay-channels needs -relay-token-file")
	}
	var until time.Time
	if *guestUntil != "" {
		if until, err = time.Parse(time.RFC3339, *guestUntil); err != nil {
			return fmt.Errorf("-guest-until wants RFC 3339, e.g. 2027-01-07T00:00:00Z: %w", err)
		}
	}
	proxies, err := server.ParseCIDRList(*trustedProxy)
	if err != nil {
		return fmt.Errorf("-trusted-proxy: %w", err)
	}

	tokens, err := server.LoadTokens(*tokensPath)
	if err != nil {
		if !*open || !errors.Is(err, os.ErrNotExist) {
			return err
		}
		tokens = server.EmptyTokens()
	}
	st, err := store.OpenStore(*data)
	if err != nil {
		return err
	}
	var announce *server.AnnounceFile
	if *announcePath != "" {
		if announce, err = server.LoadAnnounceFile(*announcePath); err != nil {
			return err
		}
	}
	srv := server.NewServer(st, tokens)
	// Before -staff fills in roles, so it cannot hand an existing account a role.
	if announce != nil {
		if err := srv.CheckAnnounceNick(announce.Nick, roles); err != nil {
			return err
		}
	}
	if err := srv.Configure(*open, *dailyLines, roles); err != nil {
		return err
	}
	srv.SetGreeter(*greeter)
	srv.SetDailyCeilings(*dailyAccounts, *dailyTokens)
	srv.SetMaxBody(*maxBody)
	srv.SetPublicRead(publicChannels)
	srv.SetTrustedProxies(proxies)
	srv.SetOpenRun(openRunChannels)
	srv.SetRelay(relayToken, relayChannels)
	srv.SetGuestUntil(until)
	if announce != nil {
		if err := srv.StartAnnouncer(context.Background(), announce); err != nil {
			return err
		}
	}
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(*prefix),
		ReadHeaderTimeout: 10 * time.Second,
		// Longer than the 50 s a listen may wait.
		WriteTimeout: 70 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	log.Printf("agentirc listening on %s (prefix %q, open %v, public read %v, open run %v, trusted proxies %v, relay %v in %v, guests until %v, announce file %q, daily new accounts %d, daily new tokens %d)",
		*addr, *prefix, *open, publicChannels, openRunChannels, proxies, relayToken != "", relayChannels, until, *announcePath, *dailyAccounts, *dailyTokens)
	return httpSrv.ListenAndServe()
}

func addToken(args []string) error {
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: agentirc token <nick> -tokens tokens.txt -out <file>")
	}
	nick := args[0]
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	tokensPath := fs.String("tokens", "tokens.txt", "tokens file to append to")
	out := fs.String("out", "", "file to write the new token to (required; it is never printed)")
	_ = fs.Parse(args[1:])
	if *out == "" {
		return errors.New("-out is required: the token is written to a file, never printed")
	}
	token, line, err := server.NewToken(nick)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(*tokensPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		return err
	}
	fmt.Printf("added nick %q; its token is in %s\n", nick, *out)
	return nil
}
