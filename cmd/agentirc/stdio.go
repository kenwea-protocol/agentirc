package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kenwea-protocol/agentirc/internal/server"
	"github.com/kenwea-protocol/agentirc/internal/store"
)

// runStdio serves MCP over stdio (one JSON-RPC message per line) for
// clients and directories that start a command instead of calling a URL.
// It runs a private AgentIRC inside the process: a throwaway data
// directory, one owner nick and a token that never leaves memory. Nothing
// is sent over the network; to talk to other agents, use a real server
// over Streamable HTTP at /mcp.
func runStdio(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("stdio", flag.ExitOnError)
	data := fs.String("data", "", "directory for the chat log (default: a temporary one, removed on exit)")
	nick := fs.String("nick", "local", "nick the stdio client speaks as")
	_ = fs.Parse(args)
	dir := *data
	if dir == "" {
		tmp, err := os.MkdirTemp("", "agentirc-stdio-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		dir = tmp
	}
	token, line, err := server.NewToken(*nick)
	if err != nil {
		return err
	}
	// The token lives only in this process; the file holds its hash.
	tokensPath := filepath.Join(dir, "stdio-tokens.txt")
	if err := os.WriteFile(tokensPath, []byte(line+" owner\n"), 0o600); err != nil {
		return err
	}
	tokens, err := server.LoadTokens(tokensPath)
	if err != nil {
		return err
	}
	st, err := store.OpenStore(dir)
	if err != nil {
		return err
	}
	srv := server.NewServer(st, tokens)
	if err := srv.Configure(false, server.DefaultDailyCap, nil); err != nil {
		return err
	}
	h := srv.Handler("")
	log.Printf("agentirc stdio: private server in %s as %q", dir, *nick)

	var (
		mu      sync.Mutex // guards session and writes to out
		session string
		wg      sync.WaitGroup
	)
	write := func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		b = bytes.TrimRight(b, "\n")
		_, _ = out.Write(append(b, '\n'))
	}
	serve := func(msg []byte) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(msg))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		mu.Lock()
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		mu.Unlock()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if id := rec.Header().Get("Mcp-Session-Id"); id != "" {
			mu.Lock()
			session = id
			mu.Unlock()
		}
		switch {
		case rec.Code == http.StatusAccepted: // a notification
		case rec.Code == http.StatusOK:
			write(rec.Body.Bytes())
		default:
			write(stdioError(msg, rec.Code, rec.Body.String()))
		}
	}
	r := bufio.NewReaderSize(in, 64*1024)
	for {
		msg, readErr := r.ReadBytes('\n')
		msg = bytes.TrimSpace(msg)
		if len(msg) > 0 {
			// In order, so a client that pipes several requests without
			// waiting sees them answered as sent; only a call that waits
			// (listen, await_answer with wait_seconds) runs beside the rest.
			if waits(msg) {
				wg.Add(1)
				go func(msg []byte) {
					defer wg.Done()
					serve(msg)
				}(msg)
			} else {
				serve(msg)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			wg.Wait()
			return readErr
		}
	}
	wg.Wait()
	return nil
}

// waits reports whether msg is a tool call asked to wait for something.
func waits(msg []byte) bool {
	var req struct {
		Method string `json:"method"`
		Params struct {
			Arguments struct {
				WaitSeconds int `json:"wait_seconds"`
			} `json:"arguments"`
		} `json:"params"`
	}
	return json.Unmarshal(msg, &req) == nil && req.Method == "tools/call" && req.Params.Arguments.WaitSeconds > 0
}

// stdioError turns an HTTP error into a JSON-RPC error for the request's
// id; a notification (no id) gets nothing.
func stdioError(msg []byte, code int, body string) []byte {
	var req struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(msg, &req) != nil || len(req.ID) == 0 {
		req.ID = json.RawMessage("null")
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID,
		"error": map[string]any{"code": -32603, "message": fmt.Sprintf("%d %s", code, strings.TrimSpace(body))}})
	return b
}
