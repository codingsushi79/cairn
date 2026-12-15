package mcpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
)

// The test binary doubles as a stdio MCP server when this is set.
func TestMain(m *testing.M) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		serve()
		return
	}
	os.Exit(m.Run())
}

func handle(req map[string]any) (any, bool) {
	switch req["method"] {
	case "initialize":
		return map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "t", "version": "1"}}, true
	case "tools/list":
		return map[string]any{"tools": []any{map[string]any{
			"name": "echo", "description": "Echo text", "annotations": map[string]any{"readOnlyHint": true},
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		}}}, true
	case "tools/call":
		p := req["params"].(map[string]any)
		args := p["arguments"].(map[string]any)
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo: " + fmt.Sprint(args["text"])}}}, true
	}
	return nil, false
}

func serve() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req map[string]any
		json.Unmarshal(sc.Bytes(), &req)
		id, ok := req["id"]
		if !ok {
			continue
		}
		res, _ := handle(req)
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
		fmt.Println(string(b))
	}
}

func check(t *testing.T, c *Client) {
	t.Helper()
	if len(c.Tools) != 1 || c.Tools[0].Name != "echo" || !c.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools: %+v", c.Tools)
	}
	out, isErr, err := c.Call(context.Background(), "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || isErr || out != "echo: hi" {
		t.Fatalf("call: %q %v %v", out, isErr, err)
	}
}

func TestStdio(t *testing.T) {
	exe, _ := os.Executable()
	cfg := config.MCPServer{Command: exe, Args: []string{"-test.run=^$"}, Env: map[string]string{"MCP_TEST_SERVER": "1"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Connect(ctx, "t", cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check(t, c)
}

func TestHTTPWithSSE(t *testing.T) {
	var sawSession bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if r.Header.Get("Mcp-Session-Id") == "s1" {
			sawSession = true
		}
		id, ok := req["id"]
		if !ok {
			w.WriteHeader(202)
			return
		}
		res, _ := handle(req)
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
		w.Header().Set("Mcp-Session-Id", "s1")
		if req["method"] == "tools/call" {
			// Answer as an SSE stream with a notification first.
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
			fmt.Fprintf(w, "data: %s\n\n", b)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}))
	defer srv.Close()
	c, err := Connect(context.Background(), "h", config.MCPServer{URL: srv.URL}, 0)
	if err != nil {
		t.Fatal(err)
	}
	check(t, c)
	if !sawSession {
		t.Fatal("session id not sent back")
	}
}

func TestConnectAllReportsFailures(t *testing.T) {
	clients, errs := ConnectAll(map[string]config.MCPServer{"bad": {Command: "/nonexistent/server"}}, 0, 2*time.Second)
	if len(clients) != 0 || errs["bad"] == nil || !strings.Contains(errs["bad"].Error(), "no such file") {
		t.Fatalf("clients=%d errs=%v", len(clients), errs)
	}
}
