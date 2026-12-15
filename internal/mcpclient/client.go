// Package mcpclient connects to Model Context Protocol servers (stdio or
// streamable HTTP) so cairn's agents can use their tools.
package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
)

const protocolVersion = "2025-06-18"

// Tool is one tool a server offers.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// Client is a connection to one server.
type Client struct {
	Name  string
	Cfg   config.MCPServer
	Tools []Tool

	mu      sync.Mutex
	nextID  int
	pending map[int]chan rpcMsg

	// stdio
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// http
	http      *http.Client
	sessionID string
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int            `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Connect starts or contacts the server, initializes it and lists its tools.
func Connect(ctx context.Context, name string, cfg config.MCPServer, depth int) (*Client, error) {
	c := &Client{Name: name, Cfg: cfg, pending: map[int]chan rpcMsg{}}
	switch {
	case cfg.URL != "":
		c.http = &http.Client{Timeout: 0}
	case cfg.Command != "":
		cmd := exec.Command(cfg.Command, cfg.Args...)
		cmd.Env = append(os.Environ(), fmt.Sprintf("CAIRN_DEPTH=%d", depth+1))
		for k, v := range cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
		}
		cmd.Stderr = io.Discard
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		c.cmd, c.stdin = cmd, in
		go c.readLoop(out)
	default:
		return nil, errors.New("needs a command or url")
	}

	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := c.request(ctx, "initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "cairn", "version": "1"},
	}, &init); err != nil {
		c.Close()
		return nil, err
	}
	c.notify("notifications/initialized")
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.request(ctx, "tools/list", params, &res); err != nil {
			c.Close()
			return nil, err
		}
		c.Tools = append(c.Tools, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return c, nil
}

func (c *Client) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var m rpcMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		c.dispatch(m)
	}
	c.mu.Lock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *Client) dispatch(m rpcMsg) {
	if m.ID == nil {
		return // notification
	}
	if m.Method != "" {
		// A request from the server (roots, sampling…): not supported.
		c.write(rpcMsg{JSONRPC: "2.0", ID: m.ID, Error: &struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}{-32601, "not supported"}})
		return
	}
	c.mu.Lock()
	ch := c.pending[*m.ID]
	delete(c.pending, *m.ID)
	c.mu.Unlock()
	if ch != nil {
		ch <- m
	}
}

func (c *Client) write(m rpcMsg) error {
	b, _ := json.Marshal(m)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin == nil {
		return errors.New("closed")
	}
	_, err := c.stdin.Write(append(b, '\n'))
	return err
}

func (c *Client) notify(method string) {
	m := rpcMsg{JSONRPC: "2.0", Method: method}
	if c.http != nil {
		c.post(context.Background(), m, -1)
		return
	}
	c.write(m)
}

func (c *Client) request(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	m := rpcMsg{JSONRPC: "2.0", ID: &id, Method: method, Params: params}

	var resp rpcMsg
	if c.http != nil {
		r, err := c.post(ctx, m, id)
		if err != nil {
			return err
		}
		resp = r
	} else {
		ch := make(chan rpcMsg, 1)
		c.mu.Lock()
		c.pending[id] = ch
		c.mu.Unlock()
		if err := c.write(m); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			c.mu.Lock()
			delete(c.pending, id)
			c.mu.Unlock()
			c.write(rpcMsg{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": id}})
			return ctx.Err()
		case r, ok := <-ch:
			if !ok {
				return errors.New("server exited")
			}
			resp = r
		}
	}
	if resp.Error != nil {
		return fmt.Errorf("%s: %s", method, resp.Error.Message)
	}
	if out != nil {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

// post sends one message over streamable HTTP and returns the response with
// the given id (from JSON or an SSE stream). id < 0 means no reply expected.
func (c *Client) post(ctx context.Context, m rpcMsg, id int) (rpcMsg, error) {
	body, _ := json.Marshal(m)
	req, err := http.NewRequestWithContext(ctx, "POST", c.Cfg.URL, bytes.NewReader(body))
	if err != nil {
		return rpcMsg{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", protocolVersion)
	if c.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", c.sessionID)
	}
	for k, v := range c.Cfg.Headers {
		req.Header.Set(k, os.ExpandEnv(v))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return rpcMsg{}, err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		c.sessionID = s
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return rpcMsg{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if id < 0 {
		return rpcMsg{}, nil
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		var data strings.Builder
		for sc.Scan() {
			line := sc.Text()
			if d, ok := strings.CutPrefix(line, "data:"); ok {
				data.WriteString(strings.TrimPrefix(d, " "))
				continue
			}
			if line == "" && data.Len() > 0 {
				var r rpcMsg
				if json.Unmarshal([]byte(data.String()), &r) == nil && r.ID != nil && *r.ID == id && r.Method == "" {
					return r, nil
				}
				data.Reset()
			}
		}
		return rpcMsg{}, errors.New("stream ended without a response")
	}
	var r rpcMsg
	err = json.NewDecoder(resp.Body).Decode(&r)
	return r, err
}

// Call runs a tool and returns its text output.
func (c *Client) Call(ctx context.Context, tool string, args json.RawMessage) (string, bool, error) {
	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType"`
			Resource struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if err := c.request(ctx, "tools/call", map[string]any{"name": tool, "arguments": args}, &res); err != nil {
		return "", true, err
	}
	var parts []string
	for _, p := range res.Content {
		switch p.Type {
		case "text":
			parts = append(parts, p.Text)
		case "resource":
			parts = append(parts, fmt.Sprintf("[resource %s]\n%s", p.Resource.URI, p.Resource.Text))
		default:
			parts = append(parts, fmt.Sprintf("[%s content, %s]", p.Type, p.MimeType))
		}
	}
	if len(parts) == 0 && len(res.StructuredContent) > 0 {
		parts = append(parts, string(res.StructuredContent))
	}
	return strings.Join(parts, "\n"), res.IsError, nil
}

// Close stops a stdio server.
func (c *Client) Close() {
	c.mu.Lock()
	if c.stdin != nil {
		c.stdin.Close()
		c.stdin = nil
	}
	c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		done := make(chan struct{})
		go func() { c.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			c.cmd.Process.Kill()
		}
	}
}

// ConnectAll connects to every server in parallel. Failures are returned
// per server; working servers are still returned.
func ConnectAll(servers map[string]config.MCPServer, depth int, timeout time.Duration) ([]*Client, map[string]error) {
	var (
		mu      sync.Mutex
		clients []*Client
		errs    = map[string]error{}
		wg      sync.WaitGroup
	)
	for name, cfg := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			c, err := Connect(ctx, name, cfg, depth)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[name] = err
				return
			}
			clients = append(clients, c)
		}()
	}
	wg.Wait()
	return clients, errs
}
