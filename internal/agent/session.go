// Package agent runs the agent loop: model calls, tool execution,
// permissions, subagents, compaction and usage accounting.
package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
	"github.com/codingsushi79/cairn/internal/mcpclient"
	"github.com/codingsushi79/cairn/internal/router"
	"github.com/codingsushi79/cairn/internal/tools"
)

type EventKind int

const (
	EvTurnStart  EventKind = iota // Decision set
	EvModelCall                   // a model request started
	EvText                        // streaming text
	EvThinking                    // streaming reasoning
	EvToolStart                   // ToolID, Label
	EvToolEnd                     // ToolID, Label, Result
	EvPermission                  // Perm set; UI must reply
	EvTodos                       // Todos set
	EvNotice                      // informational Text
	EvUsage                       // stats changed
	EvSubagent                    // progress inside a subagent (ParentID, Text)
	EvExternal                    // external CLI agent activity (Label, Text)
	EvTurnEnd                     // Err, Stats
	EvHook                        // a hook ran: Label = command, Text = failure output
)

type Event struct {
	Kind     EventKind
	Agent    string // subagent name; "" for the main agent
	ParentID string
	Text     string
	ToolID   string
	Label    string
	Result   tools.Result
	Decision *router.Decision
	Perm     *PermRequest
	Todos    []tools.Todo
	Err      error
	Turn     *TurnStats
}

type PermDecision int

const (
	PermAllow PermDecision = iota
	PermAllowAlways
	PermDeny
)

type PermReply struct {
	Decision PermDecision
	Feedback string
}

type PermRequest struct {
	Agent   string
	Kind    tools.Kind
	Label   string
	Detail  string // command or file path
	Prefix  string // for bash "always allow"
	Preview string // diff of a pending edit
	Reply   chan PermReply
}

type ModelStats struct {
	Model    string      `json:"model"`
	Calls    int         `json:"calls"`
	Usage    llm.Usage   `json:"usage"`
	Cost     float64     `json:"cost"`
	Baseline float64     `json:"baseline"` // cost had the strong model done it
	Tier     config.Tier `json:"tier"`
}

type TurnStats struct {
	Duration  time.Duration
	Usage     llm.Usage
	Cost      float64
	ToolCalls int
	Model     string
}

// Session is one conversation.
type Session struct {
	ID          string                 `json:"id"`
	Cwd         string                 `json:"cwd"`
	Created     time.Time              `json:"created"`
	Updated     time.Time              `json:"updated"`
	Messages    []llm.Message          `json:"messages"`
	Title       string                 `json:"title,omitempty"`
	Stats       map[string]*ModelStats `json:"stats"`
	Pending     string                 `json:"pending,omitempty"` // context to prepend to the next user turn
	Checkpoints []Checkpoint           `json:"checkpoints,omitempty"`

	// PendingImages are attached to the next user turn.
	PendingImages []llm.Image `json:"-"`
	// Budget caps this session's spend in dollars (0 = none).
	Budget float64             `json:"-"`
	MCP    []*mcpclient.Client `json:"-"`
	// OnHook reports hook runs to the UI.
	OnHook func(event, cmd, failure string) `json:"-"`

	Cfg    *config.Config   `json:"-"`
	Reg    *config.Registry `json:"-"`
	Router *router.Router   `json:"-"`
	Env    *tools.Env       `json:"-"`
	Defs   []Def            `json:"-"`
	Mode   string           `json:"-"` // ask | auto-edit | plan | yolo
	Pin    string           `json:"-"` // "", tier name or provider/model
	// Writer, when set (tier name or provider/model), writes the final reply
	// of each turn while the routed model does the tool work.
	Writer string `json:"-"`

	liveMu sync.RWMutex // guards Pin and Writer, which UIs change mid-turn

	mu           sync.Mutex
	permMu       sync.Mutex
	allow        map[string]bool
	prevTier     *config.Tier
	prevFailures int
	lastInput    int64
	turnUsage    llm.Usage
	turnCost     float64
	turnTools    int
	lastOutcome  *lastTurn
}

func NewSession(cwd string, cfg *config.Config, reg *config.Registry) *Session {
	defs, _ := LoadDefs(cwd)
	s := &Session{
		ID:      time.Now().Format("20060102-150405"),
		Cwd:     cwd,
		Created: time.Now(),
		Stats:   map[string]*ModelStats{},
		Cfg:     cfg, Reg: reg,
		Router: router.New(reg, cfg),
		Env:    tools.NewEnv(cwd),
		Defs:   defs,
		Mode:   cfg.PermissionMode,
		allow:  map[string]bool{},
		Budget: cfg.Budget.Session,
	}
	if cfg.Model != "" && cfg.Model != "auto" {
		s.Pin = cfg.Model
	}
	return s
}

func (s *Session) ReloadDefs() []error {
	defs, errs := LoadDefs(s.Cwd)
	s.Defs = defs
	return errs
}

// Totals returns aggregate cost, baseline (all-strong) cost and usage.
func (s *Session) Totals() (cost, baseline float64, u llm.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.Stats {
		cost += m.Cost
		baseline += m.Baseline
		u.Add(m.Usage)
	}
	return
}

func (s *Session) StatsList() []ModelStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ModelStats
	for _, m := range s.Stats {
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cost > out[j].Cost })
	return out
}

func (s *Session) record(m config.ModelInfo, tier config.Tier, u llm.Usage) {
	cost := u.CostUSD
	if cost == 0 && m.Priced() {
		cost = m.Cost(u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	}
	baseline := cost
	if strong, ok := s.Router.ForTier(config.TierStrong); ok && strong.Priced() && !m.Agentic {
		baseline = max(cost, strong.Cost(u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens))
	}
	if cost > 0 {
		addDailySpend(cost)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Stats[m.ID]
	if st == nil {
		st = &ModelStats{Model: m.ID, Tier: tier}
		s.Stats[m.ID] = st
	}
	st.Calls++
	st.Usage.Add(u)
	st.Cost += cost
	st.Baseline += baseline
	s.turnUsage.Add(u)
	s.turnCost += cost
}

// SetPin changes the pinned model ("" or "auto" = routing). It takes effect
// at the next model call, even in the middle of a turn.
func (s *Session) SetPin(pin string) {
	if pin == "auto" {
		pin = ""
	}
	s.liveMu.Lock()
	s.Pin = pin
	s.liveMu.Unlock()
}

// LivePin returns the current pin.
func (s *Session) LivePin() string {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.Pin
}

// SetWriter picks the model that writes final replies ("" or "off" = none).
func (s *Session) SetWriter(w string) {
	if w == "off" || w == "none" {
		w = ""
	}
	s.liveMu.Lock()
	s.Writer = w
	s.liveMu.Unlock()
}

// LiveWriter returns the current writer setting.
func (s *Session) LiveWriter() string {
	s.liveMu.RLock()
	defer s.liveMu.RUnlock()
	return s.Writer
}

// Decide picks the model for a user turn.
func (s *Session) Decide(text string) (router.Decision, error) {
	return s.DecideWith(text, s.LivePin(), router.Signals{PrevTier: s.prevTier, PrevFailures: s.prevFailures, Turns: len(s.Messages)})
}

// DecideWith picks a model for text: pin is "", "auto", a tier name or
// provider/model.
func (s *Session) DecideWith(text, pin string, sig router.Signals) (router.Decision, error) {
	if pin == "" || pin == "auto" {
		d, ok := s.Router.Route(text, sig)
		if !ok {
			return d, errors.New("no models available: set an API key (e.g. ANTHROPIC_API_KEY, OPENAI_API_KEY), run `ant auth login`, start Ollama, or install an AI CLI. Run `cairn doctor` for details")
		}
		return d, nil
	}
	if t, ok := config.ParseTier(pin); ok {
		m, ok := s.Router.ForTier(t)
		if !ok {
			return router.Decision{}, fmt.Errorf("no model available for tier %s", t)
		}
		return router.Decision{Model: m, Tier: t, Effort: router.EffortFor(t), Reason: "pinned tier"}, nil
	}
	m, ok := s.Reg.Find(pin)
	if !ok {
		return router.Decision{}, fmt.Errorf("model %q not available (see /models)", pin)
	}
	return router.Decision{Model: m, Tier: m.Tier, Effort: router.EffortFor(m.Tier), Reason: "pinned"}, nil
}

type ctxKey int

const (
	keyEmit ctxKey = iota
	keyCallID
)

// toolset returns the tools offered to an agent.
func (s *Session) toolset(names []string, withTask bool) map[string]tools.Tool {
	all := tools.Builtin()
	out := map[string]tools.Tool{}
	if len(names) == 0 {
		out = all
	} else {
		for _, n := range names {
			if t, ok := all[n]; ok {
				out[n] = t
			}
		}
	}
	wantMCP := len(names) == 0
	for _, n := range names {
		if n == "mcp" {
			wantMCP = true
		}
	}
	for n, t := range s.mcpTools() {
		if wantMCP || containsStr(names, n) {
			out[n] = t
		}
	}
	if s.Mode == "plan" {
		for n, t := range out {
			if t.Kind == tools.KindEdit || t.Kind == tools.KindExec || t.Kind == tools.KindMCP {
				delete(out, n)
			}
		}
	}
	if withTask {
		out["task"] = s.taskTool()
	}
	return out
}

// RunTurn handles one user message end to end.
func (s *Session) RunTurn(ctx context.Context, text string, emit func(Event)) {
	start := time.Now()
	s.mu.Lock()
	s.turnUsage, s.turnCost, s.turnTools = llm.Usage{}, 0, 0
	s.mu.Unlock()

	s.gradePrevious(text)
	if err := s.budgetCheck(); err != nil {
		emit(Event{Kind: EvTurnEnd, Err: err})
		return
	}
	dec, err := s.Decide(text)
	if err != nil {
		emit(Event{Kind: EvTurnEnd, Err: err})
		return
	}
	if s.LivePin() == "" {
		dec = s.applyLearning(dec)
		if dec.Tier >= config.TierStrong && s.budgetTight() {
			if m, ok := s.Router.ForTier(config.TierBalanced); ok {
				dec.Model, dec.Tier, dec.Effort = m, config.TierBalanced, router.EffortFor(config.TierBalanced)
				dec.Reason += " (budget over 80%: using balanced)"
			}
		}
	}
	emit(Event{Kind: EvTurnStart, Decision: &dec})

	if s.lastInput > s.Cfg.Routing.CompactAt && len(s.Messages) > 4 {
		emit(Event{Kind: EvNotice, Text: fmt.Sprintf("Context at %dk tokens; compacting with the fast model…", s.lastInput/1000)})
		if err := s.Compact(ctx); err != nil {
			emit(Event{Kind: EvNotice, Text: "compaction failed: " + err.Error()})
		}
	}

	if s.Title == "" {
		s.Title = firstLine(text, 60)
	}
	s.checkpoint(text)
	undoBefore := s.Env.UndoDepth()
	if s.Pending != "" {
		text = s.Pending + "\n\n" + text
		s.Pending = ""
	}
	s.Messages = append(s.Messages, llm.Message{Role: llm.RoleUser, Text: text, Images: s.PendingImages})
	s.PendingImages = nil

	extra := ""
	if s.Mode == "plan" {
		extra = planModeNote
	}
	agentsNote := s.agentsNote()
	spec := loopSpec{
		system: SystemPrompt(s.Cwd, s.Defs, agentsNote+extra),
		tools:  s.toolset(nil, true),
		dec:    dec,
	}
	failures, err := s.loop(ctx, spec, &s.Messages, emit)
	if err != nil && dec.Tier == config.TierMax && s.LivePin() == "" && premiumUnavailable(err) {
		// The account can't use the usage-billed model (no access, or no
		// credits): turn premium off for this session and retry on strong.
		s.Cfg.Routing.Premium = false
		if n := len(s.Messages); n > 0 && s.Messages[n-1].Role == llm.RoleAssistant && s.Messages[n-1].Text == "(interrupted)" {
			s.Messages = s.Messages[:n-1]
		}
		if m, ok := s.Router.ForTier(config.TierStrong); ok {
			dec.Model, dec.Tier, dec.Effort = m, config.TierStrong, router.EffortFor(config.TierStrong)
			dec.Reason = "premium model unavailable"
			emit(Event{Kind: EvNotice, Text: "Premium model unavailable on this account (" + firstLine(err.Error(), 100) + "). Using " + m.Model + " instead; premium is off for this session."})
			emit(Event{Kind: EvTurnStart, Decision: &dec})
			spec.dec = dec
			failures, err = s.loop(ctx, spec, &s.Messages, emit)
		}
	}
	if err == nil && s.Env.UndoDepth() > undoBefore {
		// Files changed: run after_turn hooks; failures go to the next turn.
		if report, ran := s.runHooks(ctx, "after_turn", ""); len(ran) > 0 {
			if s.OnHook != nil {
				s.OnHook("after_turn", strings.Join(ran, "; "), report)
			}
			if report != "" {
				s.Pending += "<hooks>\n" + report + "\n</hooks>\n"
			}
		}
	}
	t := dec.Tier
	s.prevTier, s.prevFailures = &t, failures
	s.lastOutcome = &lastTurn{key: learnKey(dec), failures: failures}
	s.Updated = time.Now()
	_ = s.Save()

	s.mu.Lock()
	st := &TurnStats{Duration: time.Since(start), Usage: s.turnUsage, Cost: s.turnCost, ToolCalls: s.turnTools, Model: dec.Model.ID}
	s.mu.Unlock()
	emit(Event{Kind: EvTurnEnd, Err: err, Turn: st})
}

func (s *Session) agentsNote() string {
	var b strings.Builder
	b.WriteString("# Subagents (task tool)\n")
	for _, d := range s.Defs {
		fmt.Fprintf(&b, "- %s: %s\n", d.Name, d.Description)
	}
	return b.String()
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}

type loopSpec struct {
	system string
	tools  map[string]tools.Tool
	dec    router.Decision
	agent  string
}

// loop runs model calls and tools until the model stops calling tools.
// It returns the number of failed tool calls.
func (s *Session) loop(ctx context.Context, spec loopSpec, msgs *[]llm.Message, emit func(Event)) (int, error) {
	m := spec.dec.Model
	prov := s.Reg.Provider(m.Provider)
	if prov == nil {
		return 0, fmt.Errorf("provider %q not available", m.Provider)
	}
	specsFor := func(p llm.Provider) []llm.ToolSpec {
		var out []llm.ToolSpec
		if p.Agentic() {
			return out
		}
		names := make([]string, 0, len(spec.tools))
		for n := range spec.tools {
			names = append(names, n)
		}
		sort.Strings(names) // deterministic order keeps the prompt cache warm
		for _, n := range names {
			out = append(out, spec.tools[n].Spec)
		}
		return out
	}
	specs := specsFor(prov)
	startPin := s.LivePin()
	failures := 0
	for iter := 0; iter < 200; iter++ {
		if spec.agent == "" && iter > 0 {
			// The user may have switched models mid-turn: honour it from the
			// next call on, keeping the conversation so far.
			if pin := s.LivePin(); pin != startPin {
				startPin = pin
				if nd, err := s.DecideWith("", pin, router.Signals{PrevTier: &spec.dec.Tier}); err == nil && nd.Model.ID != m.ID {
					if np := s.Reg.Provider(nd.Model.Provider); np != nil {
						spec.dec, m, prov = nd, nd.Model, np
						specs = specsFor(prov)
						nd.Reason = "switched mid-turn"
						emit(Event{Kind: EvTurnStart, Decision: &nd})
						emit(Event{Kind: EvNotice, Text: "Switched to " + m.ID + " for the rest of this turn."})
					}
				}
			}
		}
		if err := s.budgetCheck(); err != nil {
			*msgs = append(*msgs, llm.Message{Role: llm.RoleAssistant, Text: "(stopped: budget reached)", Model: m.ID})
			return failures, err
		}
		emit(Event{Kind: EvModelCall, Agent: spec.agent})
		system := spec.system
		if prov.Agentic() && spec.agent == "" {
			system = "" // external CLIs bring their own system prompt and project docs
		}
		req := llm.Request{
			Model: m.Model, System: system, Messages: *msgs, Tools: specs, Effort: spec.dec.Effort,
			PermissionMode: s.Mode, SessionKey: s.ID + "/" + spec.agent,
		}
		// With a writer model the worker's text is held back: narration
		// before tool calls is flushed, a final answer is handed to the writer.
		hold := spec.agent == "" && iter >= 0 && s.writerFor(m) != nil
		var held []string
		resp, err := prov.Stream(ctx, req, func(e llm.Event) {
			switch e.Kind {
			case llm.EvText:
				if hold {
					held = append(held, e.Text)
					return
				}
				emit(Event{Kind: EvText, Agent: spec.agent, Text: e.Text})
			case llm.EvThinking:
				emit(Event{Kind: EvThinking, Agent: spec.agent, Text: e.Text})
			case llm.EvExternal:
				emit(Event{Kind: EvExternal, Agent: spec.agent, Label: e.Name, Text: e.Text})
			}
		})
		if err != nil {
			// Keep history well-formed: every user turn gets an answer.
			*msgs = append(*msgs, llm.Message{Role: llm.RoleAssistant, Text: "(interrupted)", Model: m.ID})
			if ctx.Err() != nil {
				return failures, context.Canceled
			}
			return failures, err
		}
		resp.Message.Model = m.ID
		if spec.agent == "" {
			s.lastInput = resp.Usage.InputTokens + resp.Usage.CacheReadTokens + resp.Usage.CacheWriteTokens
		}
		s.record(m, spec.dec.Tier, resp.Usage)
		emit(Event{Kind: EvUsage, Agent: spec.agent})
		*msgs = append(*msgs, resp.Message)

		calls := resp.Message.ToolCalls
		flush := func() {
			for _, t := range held {
				emit(Event{Kind: EvText, Agent: spec.agent, Text: t})
			}
			held = nil
		}
		if len(calls) == 0 && hold && resp.Stop != llm.StopRefusal && iter > 0 && strings.TrimSpace(resp.Message.Text) != "" {
			if w := s.writerFor(m); w != nil {
				if err := s.writeFinal(ctx, spec, w, msgs, emit); err != nil {
					flush() // writer failed: keep the worker's own answer
					emit(Event{Kind: EvNotice, Text: "Writer model failed (" + firstLine(err.Error(), 80) + "); kept " + m.ID + "'s answer."})
				}
				return failures, nil
			}
		}
		flush()
		if len(calls) == 0 {
			if resp.Stop == llm.StopRefusal {
				emit(Event{Kind: EvNotice, Agent: spec.agent, Text: "The model declined this request."})
			}
			return failures, nil
		}
		var results []llm.ToolResult
		switch resp.Stop {
		case llm.StopRefusal, llm.StopMaxTokens:
			// Inputs may be cut off: never run them.
			msg := "Not executed: your response hit the output limit, so this tool input may be truncated. Retry with smaller steps (e.g. several smaller edits instead of one large write)."
			if resp.Stop == llm.StopRefusal {
				msg = "Not executed: the response was stopped."
			}
			for _, c := range calls {
				results = append(results, llm.ToolResult{CallID: c.ID, Content: msg, IsError: true})
			}
			if resp.Stop == llm.StopRefusal {
				*msgs = append(*msgs, llm.Message{Role: llm.RoleUser, ToolResults: results})
				*msgs = append(*msgs, llm.Message{Role: llm.RoleAssistant, Text: "(stopped)", Model: m.ID})
				emit(Event{Kind: EvNotice, Agent: spec.agent, Text: "The model declined this request."})
				return failures, nil
			}
		default:
			results = s.execTools(ctx, spec, calls, emit)
		}
		for _, r := range results {
			if r.IsError {
				failures++
			}
		}
		*msgs = append(*msgs, llm.Message{Role: llm.RoleUser, ToolResults: results})
		if ctx.Err() != nil {
			*msgs = append(*msgs, llm.Message{Role: llm.RoleAssistant, Text: "(interrupted)", Model: m.ID})
			return failures, context.Canceled
		}
	}
	return failures, errors.New("stopped after 200 model calls")
}

func (s *Session) execTools(ctx context.Context, spec loopSpec, calls []llm.ToolCall, emit func(Event)) []llm.ToolResult {
	results := make([]llm.ToolResult, len(calls))
	run := func(i int) {
		c := calls[i]
		results[i] = llm.ToolResult{CallID: c.ID}
		t, ok := spec.tools[c.Name]
		if !ok {
			results[i].Content, results[i].IsError = fmt.Sprintf("Unknown tool %q. Available: %s", c.Name, strings.Join(tools.Names(spec.tools), ", ")), true
			emit(Event{Kind: EvToolEnd, Agent: spec.agent, ToolID: c.ID, Label: c.Name, Result: tools.Result{Display: "unknown tool", IsError: true}})
			return
		}
		label := t.Label(c.Input)
		emit(Event{Kind: EvToolStart, Agent: spec.agent, ToolID: c.ID, Label: label})
		s.mu.Lock()
		s.turnTools++
		s.mu.Unlock()
		var res tools.Result
		if err := tools.ValidateInput(t, c.Input); err != nil {
			raw := string(c.Input)
			if len(raw) > 2000 {
				raw = raw[:2000] + "…"
			}
			res = tools.Result{Content: fmt.Sprintf("Invalid input (%v). Received: %s", err, raw), Display: "invalid input", IsError: true}
		} else if ok, why := s.permit(ctx, spec.agent, t, c.Input, label, emit); !ok {
			res = tools.Result{Content: why, Display: "denied", IsError: true}
		} else if ctx.Err() != nil {
			res = tools.Result{Content: "Interrupted by user.", Display: "interrupted", IsError: true}
		} else {
			cctx := context.WithValue(context.WithValue(ctx, keyEmit, emit), keyCallID, c.ID)
			res = t.Run(cctx, s.Env, c.Input)
			if t.Kind == tools.KindEdit && !res.IsError {
				var a struct {
					Path string `json:"path"`
				}
				json.Unmarshal(c.Input, &a)
				if report, ran := s.runHooks(ctx, "after_edit", s.Env.Abs(a.Path)); len(ran) > 0 {
					if s.OnHook != nil {
						s.OnHook("after_edit", strings.Join(ran, "; "), report)
					}
					if report != "" {
						res.Content += "\n\n" + report
					}
				}
			}
		}
		results[i].Content, results[i].IsError = res.Content, res.IsError
		emit(Event{Kind: EvToolEnd, Agent: spec.agent, ToolID: c.ID, Label: label, Result: res})
	}
	// Run consecutive concurrent-safe calls in parallel, others in order.
	for i := 0; i < len(calls); {
		t, ok := spec.tools[calls[i].Name]
		if !ok || !t.Concurrent {
			run(i)
			i++
			continue
		}
		j := i
		var wg sync.WaitGroup
		for ; j < len(calls); j++ {
			tj, ok := spec.tools[calls[j].Name]
			if !ok || !tj.Concurrent {
				break
			}
			wg.Add(1)
			go func(k int) { defer wg.Done(); run(k) }(j)
		}
		wg.Wait()
		i = j
	}
	return results
}

// permit decides whether a tool call may run, asking the user if needed.
func (s *Session) permit(ctx context.Context, agentName string, t tools.Tool, in json.RawMessage, label string, emit func(Event)) (bool, string) {
	if t.Kind == tools.KindRead || t.Kind == tools.KindMeta {
		return true, ""
	}
	mode := s.Mode
	if mode == "plan" {
		return false, "Plan mode is on: edits and commands are disabled. Present a plan instead."
	}
	if mode == "yolo" {
		return true, ""
	}
	var m map[string]any
	json.Unmarshal(in, &m)
	detail, prefix, key := "", "", ""
	switch t.Kind {
	case tools.KindEdit:
		if mode == "auto-edit" {
			return true, ""
		}
		detail, _ = m["path"].(string)
		key = "edit"
	case tools.KindExec:
		detail, _ = m["command"].(string)
		if tools.IsSafeCommand(detail) {
			return true, ""
		}
		prefix = tools.CommandPrefix(detail)
		key = "bash:" + prefix
	case tools.KindNetwork:
		detail, _ = m["url"].(string)
		key = "network"
	case tools.KindMCP:
		detail = label
		name, _, _ := strings.Cut(label, "(")
		prefix = name
		key = "mcp:" + name
	}
	s.mu.Lock()
	allowed := s.allow[key]
	s.mu.Unlock()
	if allowed {
		return true, ""
	}

	s.permMu.Lock() // one prompt at a time
	defer s.permMu.Unlock()
	s.mu.Lock()
	allowed = s.allow[key]
	s.mu.Unlock()
	if allowed {
		return true, ""
	}
	req := &PermRequest{Agent: agentName, Kind: t.Kind, Label: label, Detail: detail, Prefix: prefix, Reply: make(chan PermReply, 1)}
	if t.Preview != nil {
		req.Preview = t.Preview(s.Env, in)
	}
	emit(Event{Kind: EvPermission, Agent: agentName, Perm: req})
	select {
	case <-ctx.Done():
		return false, "Interrupted by user."
	case r := <-req.Reply:
		switch r.Decision {
		case PermAllowAlways:
			s.mu.Lock()
			s.allow[key] = true
			s.mu.Unlock()
			return true, ""
		case PermAllow:
			return true, ""
		}
		msg := "The user denied this action."
		if r.Feedback != "" {
			msg += " They said: " + r.Feedback
		} else {
			msg += " Stop and ask the user how to proceed if the next step is unclear."
		}
		return false, msg
	}
}

// taskTool launches subagents.
func (s *Session) taskTool() tools.Tool {
	var names []string
	for _, d := range s.Defs {
		names = append(names, d.Name)
	}
	return tools.Tool{
		Spec: llm.ToolSpec{
			Name:        "task",
			Description: "Launch a subagent to handle a task autonomously; it returns its final report. Each agent runs on a model suited to its job (explore is fast and cheap). Launch several in one message to run them in parallel. Subagents don't see this conversation: give complete, specific instructions and say what to return. Available agents: " + strings.Join(names, ", ") + ".",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent":       map[string]any{"type": "string", "enum": names, "description": "Which agent to run"},
					"description": map[string]any{"type": "string", "description": "3-6 word summary shown to the user"},
					"prompt":      map[string]any{"type": "string", "description": "Complete instructions for the agent"},
				},
				"required": []string{"agent", "description", "prompt"},
			},
		},
		Kind: tools.KindMeta, Concurrent: true,
		Label: func(in json.RawMessage) string {
			var a struct{ Agent, Description string }
			json.Unmarshal(in, &a)
			return fmt.Sprintf("%s(%s)", titleCase(a.Agent), a.Description)
		},
		Run: func(ctx context.Context, env *tools.Env, in json.RawMessage) tools.Result {
			var a struct{ Agent, Description, Prompt string }
			json.Unmarshal(in, &a)
			emit, _ := ctx.Value(keyEmit).(func(Event))
			parent, _ := ctx.Value(keyCallID).(string)
			if emit == nil {
				emit = func(Event) {}
			}
			return s.RunSubagent(ctx, a.Agent, a.Prompt, parent, emit)
		},
	}
}

func titleCase(s string) string {
	if s == "" {
		return "Task"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// RunSubagent runs a named agent on a prompt and returns its report.
func (s *Session) RunSubagent(ctx context.Context, name, prompt, parentID string, emit func(Event)) tools.Result {
	return s.RunAgent(ctx, name, prompt, parentID, "", emit)
}

// RunAgent is RunSubagent with an optional model override: "" keeps the
// agent's own choice; "auto" routes on the prompt; otherwise a tier name or
// provider/model.
func (s *Session) RunAgent(ctx context.Context, name, prompt, parentID, model string, emit func(Event)) tools.Result {
	var def *Def
	for i := range s.Defs {
		if s.Defs[i].Name == name {
			def = &s.Defs[i]
		}
	}
	if def == nil {
		return tools.Result{Content: fmt.Sprintf("unknown agent %q", name), Display: "unknown agent", IsError: true}
	}
	var dec router.Decision
	switch {
	case model != "":
		d, err := s.DecideWith(prompt, model, router.Signals{})
		if err != nil {
			return tools.Result{Content: err.Error(), Display: "no model", IsError: true}
		}
		dec = d
	case def.Model != "":
		m, ok := s.Reg.Find(def.Model)
		if !ok {
			return tools.Result{Content: fmt.Sprintf("agent %s: model %s not available", name, def.Model), Display: "model unavailable", IsError: true}
		}
		dec = router.Decision{Model: m, Tier: m.Tier, Effort: router.EffortFor(m.Tier)}
	default:
		t := config.TierBalanced
		if def.Tier != nil {
			t = *def.Tier
		}
		m, ok := s.Router.ForTier(t)
		if !ok {
			return tools.Result{Content: "no model available", Display: "no model", IsError: true}
		}
		dec = router.Decision{Model: m, Tier: t, Effort: router.EffortFor(t)}
	}
	emit(Event{Kind: EvSubagent, Agent: name, ParentID: parentID, Text: fmt.Sprintf("%s %s", dec.Tier, dec.Model.ID)})

	sub := func(e Event) {
		switch e.Kind {
		case EvPermission, EvUsage, EvNotice:
			e.Agent = name
			emit(e)
		case EvToolStart:
			emit(Event{Kind: EvSubagent, Agent: name, ParentID: parentID, Text: e.Label})
		case EvExternal:
			emit(Event{Kind: EvSubagent, Agent: name, ParentID: parentID, Text: e.Label + " " + e.Text})
		}
	}
	msgs := []llm.Message{{Role: llm.RoleUser, Text: prompt}}
	spec := loopSpec{system: SubagentPrompt(*def, s.Cwd), tools: s.toolset(def.Tools, false), dec: dec, agent: name}
	start := time.Now()
	failures, err := s.loop(ctx, spec, &msgs, sub)
	calls := 0
	for _, m := range msgs {
		calls += len(m.ToolCalls)
	}
	if err != nil {
		return tools.Result{Content: fmt.Sprintf("agent %s failed: %v", name, err), Display: "failed: " + err.Error(), IsError: true}
	}
	report := ""
	if last := msgs[len(msgs)-1]; last.Role == llm.RoleAssistant {
		report = last.Text
	}
	if strings.TrimSpace(report) == "" {
		report = "(agent returned no report)"
	}
	_ = failures
	return tools.Result{
		Content: report,
		Display: fmt.Sprintf("%d tool calls · %s · %s", calls, dec.Model.Model, time.Since(start).Round(100*time.Millisecond)),
	}
}

// Compact summarizes the conversation with the fast model and replaces the
// history with the summary. Thinking blocks are dropped with the history.
func (s *Session) Compact(ctx context.Context) error {
	if len(s.Messages) == 0 {
		return nil
	}
	m, ok := s.Router.ForTier(config.TierFast)
	if !ok {
		return errors.New("no model available")
	}
	prov := s.Reg.Provider(m.Provider)
	var b strings.Builder
	for _, msg := range s.Messages {
		if msg.Text != "" {
			fmt.Fprintf(&b, "[%s]\n%s\n\n", msg.Role, msg.Text)
		}
		for _, c := range msg.ToolCalls {
			in := string(c.Input)
			if len(in) > 600 {
				in = in[:600] + "…"
			}
			fmt.Fprintf(&b, "[tool call] %s %s\n", c.Name, in)
		}
		for _, r := range msg.ToolResults {
			out := r.Content
			if len(out) > 1500 {
				out = out[:1500] + "…"
			}
			fmt.Fprintf(&b, "[tool result]\n%s\n\n", out)
		}
	}
	transcript := b.String()
	if len(transcript) > 600_000 {
		transcript = "…" + transcript[len(transcript)-600_000:]
	}
	resp, err := prov.Stream(ctx, llm.Request{
		Model:    m.Model,
		System:   "You compress coding-session transcripts so work can continue seamlessly.",
		Messages: []llm.Message{{Role: llm.RoleUser, Text: transcript + "\n\n---\nSummarize this session for the agent continuing it. Include: the user's goals and explicit requests; decisions and constraints; files created or modified (paths) and key code facts; commands run and their outcomes; errors and how they were resolved; the current state and the exact next steps. Be specific and dense; use bullet points."}},
		Effort:   llm.EffortLow,
	}, func(llm.Event) {})
	if err != nil {
		return err
	}
	s.record(m, config.TierFast, resp.Usage)
	s.Messages = nil
	s.Checkpoints = nil // earlier turns no longer exist to rewind to
	s.Pending = "<summary of the earlier conversation>\n" + strings.TrimSpace(resp.Message.Text) + "\n</summary>"
	s.lastInput = 0
	return nil
}

// --- persistence ---

func sessionsDir() string { return filepath.Join(config.DataDir(), "sessions") }

func (s *Session) Save() error {
	if len(s.Messages) == 0 {
		return nil
	}
	if err := os.MkdirAll(sessionsDir(), 0o755); err != nil {
		return err
	}
	s.mu.Lock()
	b, err := json.Marshal(s)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sessionsDir(), s.ID+".json"), b, 0o600)
}

// LoadLatest restores the most recent session for cwd into s.
func (s *Session) LoadLatest() error {
	files, _ := filepath.Glob(filepath.Join(sessionsDir(), "*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var saved Session
		if json.Unmarshal(b, &saved) != nil || saved.Cwd != s.Cwd {
			continue
		}
		s.ID, s.Created, s.Messages, s.Title, s.Pending = saved.ID, saved.Created, saved.Messages, saved.Title, saved.Pending
		s.Checkpoints = saved.Checkpoints
		for i := range s.Checkpoints {
			s.Checkpoints[i].Undo = -1
		}
		if saved.Stats != nil {
			s.Stats = saved.Stats
		}
		return nil
	}
	return errors.New("no previous session in this directory")
}

// Ask sends one prompt with no tools to a routed model and returns the reply
// with the decision used. model is as in DecideWith ("" = auto).
func (s *Session) Ask(ctx context.Context, prompt, system, model string) (string, router.Decision, error) {
	dec, err := s.DecideWith(prompt, model, router.Signals{})
	if err != nil {
		return "", dec, err
	}
	if system == "" {
		system = "Answer directly and concisely. No preamble."
	}
	msgs := []llm.Message{{Role: llm.RoleUser, Text: prompt}}
	spec := loopSpec{system: system, tools: map[string]tools.Tool{}, dec: dec, agent: "ask"}
	if _, err := s.loop(ctx, spec, &msgs, func(Event) {}); err != nil {
		return "", dec, err
	}
	last := msgs[len(msgs)-1]
	if last.Role != llm.RoleAssistant {
		return "", dec, errors.New("no reply")
	}
	return last.Text, dec, nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func encodeBase64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// premiumUnavailable reports whether err means the account lacks access to,
// or credits for, a usage-billed model.
func premiumUnavailable(err error) bool {
	e := strings.ToLower(err.Error())
	for _, k := range []string{"not_found", "not found", "permission", "403", "404", "402", "credit balance", "insufficient", "billing", "does not have access"} {
		if strings.Contains(e, k) {
			return true
		}
	}
	return false
}

// writerFor returns the model that should write final replies, or nil when no
// writer is set or it would be the same model as the worker.
func (s *Session) writerFor(worker config.ModelInfo) *config.ModelInfo {
	w := s.LiveWriter()
	if w == "" {
		return nil
	}
	d, err := s.DecideWith("", w, router.Signals{})
	if err != nil || d.Model.ID == worker.ID || s.Reg.Provider(d.Model.Provider) == nil {
		return nil
	}
	if s.Reg.Provider(d.Model.Provider).Agentic() {
		return nil // CLIs run their own tool loop; they can't just write
	}
	return &d.Model
}

const writerNote = "Write the final reply to the user now. Use only what the conversation above establishes; do not call tools. Be accurate, complete and concise; the draft above is from the model that did the work, so keep its facts but improve the writing."

// writeFinal replaces the worker's last (held-back) message with a reply
// written by the writer model, streaming it to the UI.
func (s *Session) writeFinal(ctx context.Context, spec loopSpec, w *config.ModelInfo, msgs *[]llm.Message, emit func(Event)) error {
	prov := s.Reg.Provider(w.Provider)
	hist := append(append([]llm.Message{}, *msgs...), llm.Message{Role: llm.RoleUser, Text: writerNote})
	emit(Event{Kind: EvNotice, Text: "Writing the reply with " + w.ID + "."})
	emit(Event{Kind: EvModelCall})
	resp, err := prov.Stream(ctx, llm.Request{
		Model: w.Model, System: spec.system, Messages: hist,
		Effort: router.EffortFor(w.Tier), SessionKey: s.ID + "/writer",
	}, func(e llm.Event) {
		if e.Kind == llm.EvText {
			emit(Event{Kind: EvText, Text: e.Text})
		}
	})
	if err != nil {
		return err
	}
	s.record(*w, w.Tier, resp.Usage)
	emit(Event{Kind: EvUsage})
	resp.Message.Model = w.ID
	resp.Message.ToolCalls = nil
	(*msgs)[len(*msgs)-1] = resp.Message
	return nil
}
