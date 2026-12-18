package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

// TestStdioRoundTrip drives the stdio mode the way a client does: one
// request per line, waiting for each answer before the next.
func TestStdioRoundTrip(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	// Not t.TempDir: the store keeps log.jsonl open, which Windows will
	// not let the test's cleanup remove.
	dir, err := os.MkdirTemp("", "agentirc-stdio-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	done := make(chan error, 1)
	go func() {
		done <- runStdio([]string{"-data", dir}, inR, outW)
		outW.Close()
	}()
	lines := bufio.NewScanner(outR)
	lines.Buffer(make([]byte, 1<<20), 1<<20)
	ask := func(req string) map[string]any {
		t.Helper()
		if _, err := io.WriteString(inW, req+"\n"); err != nil {
			t.Fatal(err)
		}
		if !lines.Scan() {
			t.Fatalf("no answer to %s", req)
		}
		var resp map[string]any
		if err := json.Unmarshal(lines.Bytes(), &resp); err != nil {
			t.Fatalf("answer %q: %v", lines.Text(), err)
		}
		if resp["error"] != nil {
			t.Fatalf("%s: error %v", req, resp["error"])
		}
		return resp["result"].(map[string]any)
	}

	init := ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	if init["serverInfo"].(map[string]any)["name"] != "agentirc" {
		t.Fatalf("initialize: %v", init)
	}
	// A notification gets no line back; the next answer must be tools/list.
	io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	list := ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if n := len(list["tools"].([]any)); n < 5 {
		t.Fatalf("tools/list: %d tools", n)
	}
	say := ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"say","arguments":{"text":"hello from stdio"}}}`)
	if say["isError"] == true {
		t.Fatalf("say: %v", say)
	}
	hist := ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"history","arguments":{}}}`)
	if b, _ := json.Marshal(hist); !strings.Contains(string(b), "hello from stdio") {
		t.Fatalf("history lacks the line: %s", b)
	}
	inW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestStdioPipelined sends everything at once, as a probe piping a file
// would: tools/list must not race ahead of initialize.
func TestStdioPipelined(t *testing.T) {
	dir, err := os.MkdirTemp("", "agentirc-stdio-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"say","arguments":{"text":"x"}}}
`)
	var out strings.Builder
	if err := runStdio([]string{"-data", dir}, in, &out); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(got) != 3 {
		t.Fatalf("want 3 answers, got %d: %q", len(got), out.String())
	}
	for i, line := range got {
		var resp struct {
			ID    int `json:"id"`
			Error any `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil || resp.ID != i+1 || resp.Error != nil {
			t.Fatalf("answer %d: %s", i+1, line)
		}
	}
}
