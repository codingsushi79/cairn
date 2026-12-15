// Package tools implements the coding tools available to agents.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/codingsushi79/cairn/internal/llm"
)

// Kind groups tools by the permission they need.
type Kind int

const (
	KindRead    Kind = iota // never asks
	KindEdit                // file modifications
	KindExec                // shell commands
	KindNetwork             // outbound requests
	KindMeta                // todo, subagents
	KindMCP                 // tools from MCP servers
)

// Result of a tool call.
type Result struct {
	Content string // sent to the model
	Display string // one-line summary for the UI
	Diff    string // unified-ish diff for edits
	IsError bool
}

type Tool struct {
	Spec llm.ToolSpec
	Kind Kind
	// Concurrent tools may run in parallel with other concurrent tools.
	Concurrent bool
	Run        func(ctx context.Context, env *Env, in json.RawMessage) Result
	// Label renders a short call description, e.g. `Read(main.go)`.
	Label func(in json.RawMessage) string
	// Preview (optional) shows what an edit will change, for approval.
	Preview func(env *Env, in json.RawMessage) string
}

// Env is shared state for tool execution within a session.
type Env struct {
	Cwd  string
	mu   sync.Mutex
	read map[string]bool
	undo []snapshot
	// Changes tracks lines added/removed per file this session.
	changes map[string]*Change
	Todos   []Todo
	// OnTodos is called after todo_write.
	OnTodos func([]Todo)
}

type Todo struct {
	Content string `json:"content"`
	Status  string `json:"status"` // pending | in_progress | completed
}

type snapshot struct {
	path     string
	prev     []byte
	existed  bool
	add, del int // lines this change added/removed, for the changes list
}

type Change struct {
	Path     string
	Add, Del int
}

func NewEnv(cwd string) *Env {
	return &Env{Cwd: cwd, read: map[string]bool{}, changes: map[string]*Change{}}
}

// snapshot records a file's content before it is modified, for Undo.
func (e *Env) snapshot(p string) {
	b, err := os.ReadFile(p)
	e.mu.Lock()
	e.undo = append(e.undo, snapshot{path: p, prev: b, existed: err == nil})
	e.mu.Unlock()
}

func (e *Env) noteChange(p, diff string) {
	add, del := diffStat(diff)
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.undo) - 1; i >= 0; i-- {
		if e.undo[i].path == p {
			e.undo[i].add, e.undo[i].del = add, del
			break
		}
	}
	c := e.changes[p]
	if c == nil {
		c = &Change{Path: p}
		e.changes[p] = c
	}
	c.Add += add
	c.Del += del
}

// Changes lists files modified this session, most changed first.
func (e *Env) Changes() []Change {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Change
	for _, c := range e.changes {
		x := *c
		x.Path = e.Rel(x.Path)
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Add+out[i].Del > out[j].Add+out[j].Del })
	return out
}

// Undo reverts the most recent file modification and returns its path.
func (e *Env) Undo() (string, error) {
	e.mu.Lock()
	if len(e.undo) == 0 {
		e.mu.Unlock()
		return "", fmt.Errorf("nothing to undo")
	}
	s := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	if c := e.changes[s.path]; c != nil {
		c.Add -= s.add
		c.Del -= s.del
		if c.Add <= 0 && c.Del <= 0 {
			delete(e.changes, s.path)
		}
	}
	e.mu.Unlock()
	if !s.existed {
		return e.Rel(s.path), os.Remove(s.path)
	}
	return e.Rel(s.path), os.WriteFile(s.path, s.prev, 0o644)
}

// Snapshot saves a file's current content so a later change can be undone.
func (e *Env) Snapshot(p string) { e.snapshot(p) }

// RecordChange adds to the changed-files list for a change made outside the
// edit tools (e.g. an applied patch).
func (e *Env) RecordChange(p string, add, del int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.undo) - 1; i >= 0; i-- {
		if e.undo[i].path == p {
			e.undo[i].add, e.undo[i].del = add, del
			break
		}
	}
	c := e.changes[p]
	if c == nil {
		c = &Change{Path: p}
		e.changes[p] = c
	}
	c.Add += add
	c.Del += del
}

// UndoDepth is the number of modifications that can be undone.
func (e *Env) UndoDepth() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.undo)
}

func (e *Env) Abs(p string) string {
	if p == "" {
		return e.Cwd
	}
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(e.Cwd, p)
	}
	return filepath.Clean(p)
}

func (e *Env) Rel(p string) string {
	if r, err := filepath.Rel(e.Cwd, p); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return p
}

func (e *Env) markRead(p string) { e.mu.Lock(); e.read[p] = true; e.mu.Unlock() }
func (e *Env) wasRead(p string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.read[p]
}

func errResult(format string, a ...any) Result {
	msg := fmt.Sprintf(format, a...)
	return Result{Content: msg, Display: msg, IsError: true}
}

func obj(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func field(in json.RawMessage, key string) string {
	var m map[string]any
	if json.Unmarshal(in, &m) != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func short(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len([]rune(s)) > n {
		return string([]rune(s)[:n-1]) + "…"
	}
	return s
}

// ValidateInput checks raw tool input is a JSON object carrying the
// schema's required fields. With eager input streaming the provider does
// not validate, so this runs before every tool.
func ValidateInput(t Tool, in json.RawMessage) error {
	var m map[string]any
	if err := json.Unmarshal(in, &m); err != nil {
		return fmt.Errorf("INVALID_JSON: %v", err)
	}
	if req, ok := t.Spec.Schema["required"].([]string); ok {
		for _, k := range req {
			if _, ok := m[k]; !ok {
				return fmt.Errorf("missing required field %q", k)
			}
		}
	}
	return nil
}

// Builtin returns all built-in tools keyed by name.
func Builtin() map[string]Tool {
	ts := []Tool{readFile(), writeFile(), editFile(), bashTool(), globTool(), grepTool(), lsTool(), fetchTool(), todoTool()}
	m := map[string]Tool{}
	for _, t := range ts {
		m[t.Spec.Name] = t
	}
	return m
}

// Names returns sorted tool names.
func Names(m map[string]Tool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Aliases maps other tools' names (e.g. Claude Code agent files) to ours.
var Aliases = map[string]string{
	"read": "read_file", "write": "write_file", "edit": "edit_file", "multiedit": "edit_file",
	"bash": "bash", "glob": "glob", "grep": "grep", "ls": "ls", "webfetch": "web_fetch",
	"todowrite": "todo_write", "task": "task", "agent": "task",
}

func Canonical(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if a, ok := Aliases[n]; ok {
		return a
	}
	return n
}
