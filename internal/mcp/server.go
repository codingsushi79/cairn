// Package mcp serves cairn as a Model Context Protocol server over stdio, so
// other coding agents (Claude Code, Codex, Gemini CLI, Cursor, opencode) can
// hand work to cairn's routed agents and cheaper models.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/config"
)

const protocolVersion = "2025-06-18"

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Server answers MCP requests. Each tool call runs in a fresh session so
// parallel calls from the client don't share history.
type Server struct {
	NewSession func(cwd string) *agent.Session
	Version    string
	Log        io.Writer

	mu      sync.Mutex
	out     *json.Encoder
	cancels map[string]context.CancelFunc
}

// Serve reads newline-delimited JSON-RPC from r and writes replies to w.
func (s *Server) Serve(r io.Reader, w io.Writer) error {
	s.out = json.NewEncoder(w)
	s.cancels = map[string]context.CancelFunc{}
	if s.Log == nil {
		s.Log = io.Discard
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req request
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			s.send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if req.Method == "tools/call" {
			// Long-running: answer concurrently so the client can run calls in parallel.
			wg.Add(1)
			go func() { defer wg.Done(); s.handle(req) }()
			continue
		}
		s.handle(req)
	}
	wg.Wait()
	return sc.Err()
}

func (s *Server) send(r response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out.Encode(r)
}

func (s *Server) handle(req request) {
	notification := len(req.ID) == 0
	reply := func(result any, err *rpcError) {
		if notification {
			return
		}
		s.send(response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: err})
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		v := protocolVersion
		if p.ProtocolVersion != "" {
			v = p.ProtocolVersion
		}
		reply(map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cairn", "version": s.Version},
			"instructions":    instructions,
		}, nil)
	case "ping":
		reply(map[string]any{}, nil)
	case "tools/list":
		reply(map[string]any{"tools": toolList(s.NewSession(cwd()))}, nil)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			reply(nil, &rpcError{-32602, "invalid params"})
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.mu.Lock()
		s.cancels[string(req.ID)] = cancel
		s.mu.Unlock()
		text, isErr := s.call(ctx, p.Name, p.Arguments)
		cancel()
		s.mu.Lock()
		delete(s.cancels, string(req.ID))
		s.mu.Unlock()
		reply(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}, nil)
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		if c := s.cancels[string(p.RequestID)]; c != nil {
			c()
		}
		s.mu.Unlock()
	default:
		if !notification {
			reply(nil, &rpcError{-32601, "method not found: " + req.Method})
		}
	}
}

const instructions = `cairn runs coding agents on the cheapest model that can do the job (fast / balanced / strong tiers across the user's API keys, local models and AI CLIs). Delegate to it to save usage and time: broad codebase searches (agent "explore"), self-contained changes ("general"), independent reviews ("reviewer"), and bulk text work like summarizing logs or files (ask_model with tier "fast"). Calls are independent and can run in parallel.`

func toolList(sess *agent.Session) []map[string]any {
	var names, lines []string
	for _, d := range sess.Defs {
		names = append(names, d.Name)
		tier := "balanced"
		if d.Tier != nil {
			tier = d.Tier.String()
		}
		lines = append(lines, fmt.Sprintf("- %s (%s): %s", d.Name, tier, d.Description))
	}
	table := sess.Router.Table()
	var route []string
	for _, t := range []config.Tier{config.TierFast, config.TierBalanced, config.TierStrong, config.TierMax} {
		if m, ok := table[t]; ok {
			route = append(route, t.String()+"="+m.ID)
		}
	}
	modelDesc := "Model choice: \"auto\" (route on the task), \"fast\", \"balanced\", \"strong\", or provider/model. Current routing: " + strings.Join(route, ", ") + "."
	return []map[string]any{
		{
			"name":        "spawn_agent",
			"description": "Run a cairn agent with its own tools (read, search, edit, shell) on a model sized to the job, and get its final report. Use it to offload work that doesn't need your full context: codebase exploration, focused edits, test writing, reviews. The agent does not see your conversation, so give complete instructions and say what to return. Several calls can run in parallel.\nAgents:\n" + strings.Join(lines, "\n"),
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt": map[string]any{"type": "string", "description": "Complete, self-contained instructions"},
					"agent":  map[string]any{"type": "string", "enum": names, "description": "Which agent (default general)"},
					"model":  map[string]any{"type": "string", "description": modelDesc + " Omit to use the agent's default tier."},
					"cwd":    map[string]any{"type": "string", "description": "Absolute project directory (default: the server's working directory)"},
				},
				"required": []string{"prompt"},
			},
		},
		{
			"name":        "ask_model",
			"description": "Send one prompt to a model chosen by cairn, with no tools, and return the answer. Good for cheap bulk text work: summarizing a long log or file, drafting docs or commit messages, classifying, translating, a quick second opinion. " + modelDesc,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt": map[string]any{"type": "string", "description": "The full prompt, including any text to work on"},
					"model":  map[string]any{"type": "string", "description": "Default auto"},
					"system": map[string]any{"type": "string", "description": "Optional system prompt"},
				},
				"required": []string{"prompt"},
			},
		},
		{
			"name":        "route",
			"description": "Ask which tier and model cairn would choose for a task, and why, without running it. Free and instant.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"task": map[string]any{"type": "string"}},
				"required":   []string{"task"},
			},
		},
	}
}

func cwd() string {
	d, _ := os.Getwd()
	return d
}

func (s *Server) call(ctx context.Context, name string, args json.RawMessage) (string, bool) {
	var a struct {
		Prompt, Agent, Model, Cwd, System, Task string
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "invalid arguments: " + err.Error(), true
	}
	dir := cwd()
	if a.Cwd != "" {
		if !filepath.IsAbs(a.Cwd) {
			return "cwd must be an absolute path", true
		}
		if st, err := os.Stat(a.Cwd); err != nil || !st.IsDir() {
			return "cwd is not a directory: " + a.Cwd, true
		}
		dir = a.Cwd
	}
	sess := s.NewSession(dir)
	start := time.Now()
	switch name {
	case "route":
		d, err := sess.Decide(a.Task)
		if err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("tier: %s\nmodel: %s\nreason: %s", d.Tier, d.Model.ID, d.Reason), false
	case "ask_model":
		if a.Prompt == "" {
			return "prompt is required", true
		}
		text, d, err := sess.Ask(ctx, a.Prompt, a.System, a.Model)
		if err != nil {
			return err.Error(), true
		}
		return text + "\n\n" + footer(sess, d.Model.ID+" · "+time.Since(start).Round(100*time.Millisecond).String()), false
	case "spawn_agent":
		if a.Prompt == "" {
			return "prompt is required", true
		}
		if a.Agent == "" {
			a.Agent = "general"
		}
		fmt.Fprintf(s.Log, "cairn mcp: %s agent in %s\n", a.Agent, dir)
		var model string
		res := sess.RunAgent(ctx, a.Agent, a.Prompt, "", a.Model, func(e agent.Event) {
			switch {
			case e.Kind == agent.EvPermission && e.Perm != nil:
				// Nobody to ask: refuse, and let the agent report what it needed.
				e.Perm.Reply <- agent.PermReply{Decision: agent.PermDeny, Feedback: "Delegated agents can't run this. Finish without it and include the exact command or change in your report so the caller can do it."}
			case e.Kind == agent.EvSubagent && model == "":
				model = e.Text
			}
		})
		return res.Content + "\n\n" + footer(sess, res.Display), res.IsError
	}
	return "unknown tool " + name, true
}

func footer(sess *agent.Session, what string) string {
	cost, base, _ := sess.Totals()
	f := "[cairn: " + what
	if cost > 0 {
		f += " · " + money(cost)
		if base > cost*1.05 {
			f += " vs " + money(base) + " on the strong model"
		}
	}
	return f + "]"
}

func money(c float64) string {
	if c < 0.0001 {
		return "<$0.0001"
	}
	return fmt.Sprintf("$%.4f", c)
}
