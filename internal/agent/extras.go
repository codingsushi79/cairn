package agent

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
	"github.com/codingsushi79/cairn/internal/mcpclient"
	"github.com/codingsushi79/cairn/internal/router"
	"github.com/codingsushi79/cairn/internal/tools"
)

// ---------- MCP servers ----------

// ConnectMCP starts the configured MCP servers and makes their tools
// available. Returns errors by server name.
func (s *Session) ConnectMCP() map[string]error {
	servers := s.Cfg.ActiveMCP(s.Cwd)
	if len(servers) == 0 {
		return nil
	}
	clients, errs := mcpclient.ConnectAll(servers, llm.Depth(), 20*time.Second)
	s.mu.Lock()
	s.MCP = append(s.MCP, clients...)
	s.mu.Unlock()
	return errs
}

// ConnectServers starts the given MCP servers and adds them.
func (s *Session) ConnectServers(servers map[string]config.MCPServer) map[string]error {
	if len(servers) == 0 {
		return nil
	}
	clients, errs := mcpclient.ConnectAll(servers, llm.Depth(), 20*time.Second)
	s.mu.Lock()
	s.MCP = append(s.MCP, clients...)
	s.mu.Unlock()
	return errs
}

// CloseMCP stops MCP servers.
func (s *Session) CloseMCP() {
	for _, c := range s.MCP {
		c.Close()
	}
	s.MCP = nil
}

var toolNameRE = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func mcpToolName(server, tool string) string {
	n := "mcp__" + toolNameRE.ReplaceAllString(server, "_") + "__" + toolNameRE.ReplaceAllString(tool, "_")
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

func (s *Session) mcpTools() map[string]tools.Tool {
	out := map[string]tools.Tool{}
	s.mu.Lock()
	clients := append([]*mcpclient.Client{}, s.MCP...)
	s.mu.Unlock()
	for _, c := range clients {
		for _, t := range c.Tools {
			c, t := c, t
			schema := t.InputSchema
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			kind := tools.KindMCP
			if c.Cfg.Trusted || t.Annotations.ReadOnlyHint {
				kind = tools.KindRead
			}
			name := mcpToolName(c.Name, t.Name)
			out[name] = tools.Tool{
				Spec:       llm.ToolSpec{Name: name, Description: fmt.Sprintf("[%s MCP server] %s", c.Name, t.Description), Schema: schema},
				Kind:       kind,
				Concurrent: t.Annotations.ReadOnlyHint,
				Label: func(in json.RawMessage) string {
					return fmt.Sprintf("%s:%s(%s)", c.Name, t.Name, clip(string(in), 60))
				},
				Run: func(ctx context.Context, env *tools.Env, in json.RawMessage) tools.Result {
					text, isErr, err := c.Call(ctx, t.Name, in)
					if err != nil {
						return tools.Result{Content: err.Error(), Display: err.Error(), IsError: true}
					}
					disp := fmt.Sprintf("%d lines", strings.Count(text, "\n")+1)
					if len(text) > 100_000 {
						text = text[:100_000] + "\n…(truncated)"
					}
					return tools.Result{Content: text, Display: disp, IsError: isErr}
				},
			}
		}
	}
	return out
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ---------- images ----------

// AttachImage reads an image file for the next turn.
func AttachImage(path string) (llm.Image, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return llm.Image{}, err
	}
	if len(b) > 8<<20 {
		return llm.Image{}, errors.New("image is larger than 8 MB")
	}
	mt := ""
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		mt = "image/png"
	case ".jpg", ".jpeg":
		mt = "image/jpeg"
	case ".gif":
		mt = "image/gif"
	case ".webp":
		mt = "image/webp"
	default:
		return llm.Image{}, fmt.Errorf("unsupported image type %s", filepath.Ext(path))
	}
	return llm.Image{MediaType: mt, Path: path, Data: encodeBase64(b)}, nil
}

// ---------- checkpoints ----------

// Checkpoint marks the state before a user turn, for /rewind.
type Checkpoint struct {
	Prompt string    `json:"prompt"`
	Time   time.Time `json:"time"`
	Msgs   int       `json:"msgs"`
	// Undo depth before the turn; -1 when file changes can't be rewound
	// (the session was resumed from disk).
	Undo int `json:"-"`
}

func (s *Session) checkpoint(prompt string) {
	s.Checkpoints = append(s.Checkpoints, Checkpoint{Prompt: prompt, Time: time.Now(), Msgs: len(s.Messages), Undo: s.Env.UndoDepth()})
}

// Rewind restores the conversation (and, if files, the files cairn
// changed) to before checkpoint i. Returns the files reverted.
func (s *Session) Rewind(i int, files bool) ([]string, error) {
	if i < 0 || i >= len(s.Checkpoints) {
		return nil, errors.New("no such checkpoint")
	}
	cp := s.Checkpoints[i]
	var reverted []string
	if files {
		if cp.Undo < 0 {
			return nil, errors.New("file changes from before this session was resumed can't be rewound; rewind the conversation only")
		}
		for s.Env.UndoDepth() > cp.Undo {
			p, err := s.Env.Undo()
			if err != nil {
				return reverted, err
			}
			reverted = append(reverted, p)
		}
	}
	if cp.Msgs <= len(s.Messages) {
		s.Messages = s.Messages[:cp.Msgs]
	}
	s.Checkpoints = s.Checkpoints[:i]
	s.prevTier, s.prevFailures = nil, 0
	s.lastOutcome = nil
	_ = s.Save()
	return dedupeStrings(reverted), nil
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range in {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// ---------- budget ----------

var spendMu sync.Mutex

func spendFile() string { return filepath.Join(config.DataDir(), "spend.json") }

// addDailySpend records cost against today's total and returns the total.
func addDailySpend(cost float64) float64 {
	spendMu.Lock()
	defer spendMu.Unlock()
	m := map[string]float64{}
	b, _ := os.ReadFile(spendFile())
	json.Unmarshal(b, &m)
	day := time.Now().Format("2006-01-02")
	m[day] += cost
	// Keep a month.
	for k := range m {
		if t, err := time.Parse("2006-01-02", k); err == nil && time.Since(t) > 31*24*time.Hour {
			delete(m, k)
		}
	}
	out, _ := json.Marshal(m)
	os.MkdirAll(config.DataDir(), 0o755)
	os.WriteFile(spendFile(), out, 0o600)
	return m[day]
}

// DailySpend is what all cairn sessions spent today.
func DailySpend() float64 {
	spendMu.Lock()
	defer spendMu.Unlock()
	m := map[string]float64{}
	b, _ := os.ReadFile(spendFile())
	json.Unmarshal(b, &m)
	return m[time.Now().Format("2006-01-02")]
}

// ErrBudget stops a turn when a spending cap is reached.
var ErrBudget = errors.New("budget reached")

// budgetCheck returns an error when a cap is hit.
func (s *Session) budgetCheck() error {
	cost, _, _ := s.Totals()
	if b := s.Budget; b > 0 && cost >= b {
		return fmt.Errorf("%w: this session spent $%.2f of its $%.2f cap (/budget to raise it)", ErrBudget, cost, b)
	}
	if d := s.Cfg.Budget.Daily; d > 0 {
		if spent := DailySpend(); spent >= d {
			return fmt.Errorf("%w: $%.2f spent today, daily cap $%.2f (budget.daily in config)", ErrBudget, spent, d)
		}
	}
	return nil
}

// budgetTight is true past 80% of a cap: hard tasks then go to the
// balanced tier instead of strong.
func (s *Session) budgetTight() bool {
	cost, _, _ := s.Totals()
	if b := s.Budget; b > 0 && cost >= 0.8*b {
		return true
	}
	if d := s.Cfg.Budget.Daily; d > 0 && DailySpend() >= 0.8*d {
		return true
	}
	return false
}

// ---------- learned routing ----------

type outcome struct {
	Turns int `json:"turns"`
	Fails int `json:"fails"`
}

// lastTurn remembers the previous turn so the next prompt can grade it.
type lastTurn struct {
	key      string
	failures int
}

func learnFile(cwd string) string {
	h := sha1.Sum([]byte(cwd))
	return filepath.Join(config.DataDir(), "routing", hex.EncodeToString(h[:8])+".json")
}

var learnMu sync.Mutex

func loadLearned(cwd string) map[string]outcome {
	learnMu.Lock()
	defer learnMu.Unlock()
	m := map[string]outcome{}
	b, _ := os.ReadFile(learnFile(cwd))
	json.Unmarshal(b, &m)
	return m
}

func recordOutcome(cwd, key string, failed bool) {
	learnMu.Lock()
	defer learnMu.Unlock()
	m := map[string]outcome{}
	p := learnFile(cwd)
	b, _ := os.ReadFile(p)
	json.Unmarshal(b, &m)
	o := m[key]
	o.Turns++
	if failed {
		o.Fails++
	}
	// Recent behaviour matters most: halve old counts.
	if o.Turns > 40 {
		o.Turns, o.Fails = o.Turns/2, o.Fails/2
	}
	m[key] = o
	out, _ := json.Marshal(m)
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, out, 0o600)
}

func learnKey(d router.Decision) string {
	reason := d.Reason
	if i := strings.Index(reason, " (learned"); i >= 0 {
		reason = reason[:i]
	}
	return d.Tier.String() + "|" + reason
}

// gradePrevious records whether the previous turn worked, judged by the
// user's next prompt and by the tool failures in it.
func (s *Session) gradePrevious(prompt string) {
	lt := s.lastOutcome
	if lt == nil {
		return
	}
	s.lastOutcome = nil
	failed := router.Unhappy(prompt) || lt.failures >= 3
	recordOutcome(s.Cwd, lt.key, failed)
}

// applyLearning moves a decision up a tier when this project's history
// shows that tier struggling with this kind of task.
func (s *Session) applyLearning(d router.Decision) router.Decision {
	if d.Tier >= config.TierStrong || s.Pin != "" {
		return d
	}
	o, ok := loadLearned(s.Cwd)[learnKey(d)]
	if !ok || o.Turns < 4 || float64(o.Fails)/float64(o.Turns) < 0.4 {
		return d
	}
	up := d.Tier + 1
	m, ok := s.Router.ForTier(up)
	if !ok {
		return d
	}
	d.Model, d.Tier, d.Effort = m, up, router.EffortFor(up)
	d.Reason += fmt.Sprintf(" (learned: %d/%d similar turns needed a retry)", o.Fails, o.Turns)
	return d
}

// LearnedStats lists this project's routing history, for /router.
func LearnedStats(cwd string) map[string][2]int {
	out := map[string][2]int{}
	for k, o := range loadLearned(cwd) {
		out[k] = [2]int{o.Fails, o.Turns}
	}
	return out
}

// ---------- hooks ----------

// runHooks runs hooks for an event; file is set for after_edit. It returns
// a report for the model when a hook fails, else "".
func (s *Session) runHooks(ctx context.Context, event, file string) (string, []string) {
	var failures, ran []string
	for _, h := range s.Cfg.ActiveHooks(s.Cwd) {
		if h.On != event {
			continue
		}
		if h.Match != "" && file != "" {
			if ok, _ := filepath.Match(h.Match, filepath.Base(file)); !ok {
				continue
			}
		}
		cmdline := h.Run
		if file != "" {
			cmdline = strings.ReplaceAll(cmdline, "{file}", shellQuote(file))
		}
		t := time.Duration(h.Timeout) * time.Second
		if t <= 0 {
			t = 60 * time.Second
		}
		cctx, cancel := context.WithTimeout(ctx, t)
		cmd := exec.CommandContext(cctx, "sh", "-c", cmdline)
		cmd.Dir = s.Cwd
		out, err := cmd.CombinedOutput()
		cancel()
		ran = append(ran, cmdline)
		if err != nil {
			o := strings.TrimSpace(string(out))
			if len(o) > 4000 {
				o = o[len(o)-4000:]
			}
			failures = append(failures, fmt.Sprintf("Hook `%s` failed (%v):\n%s", cmdline, err, o))
		}
	}
	return strings.Join(failures, "\n\n"), ran
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
