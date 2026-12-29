package tui

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
)

// lastAnswer is the text of the latest assistant message.
func (m *Model) lastAnswer() string {
	for i := len(m.s.Messages) - 1; i >= 0; i-- {
		msg := m.s.Messages[i]
		if msg.Role == llm.RoleAssistant && strings.TrimSpace(msg.Text) != "" {
			return strings.TrimSpace(msg.Text)
		}
	}
	return ""
}

// copyText puts text on the clipboard: a native tool if there is one,
// otherwise the OSC 52 escape sequence (works over SSH in most terminals).
func copyText(text string) (string, error) {
	for _, c := range [][]string{{"pbcopy"}, {"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}} {
		if _, err := exec.LookPath(c[0]); err != nil {
			continue
		}
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return c[0], nil
		}
	}
	fmt.Fprintf(os.Stderr, "\x1b]52;c;%s\x07", base64.StdEncoding.EncodeToString([]byte(text)))
	return "terminal clipboard", nil
}

// export writes the conversation as markdown.
func (m *Model) export(path string) (string, error) {
	if path == "" {
		path = fmt.Sprintf("cairn-%s.md", m.s.ID)
	}
	path = m.s.Env.Abs(path)
	var b strings.Builder
	title := m.s.Title
	if title == "" {
		title = "cairn session " + m.s.ID
	}
	b.WriteString("# " + title + "\n\n")
	for _, msg := range m.s.Messages {
		switch msg.Role {
		case llm.RoleUser:
			if msg.Text != "" {
				b.WriteString("## You\n\n" + msg.Text + "\n\n")
			}
			for _, r := range msg.ToolResults {
				b.WriteString("<details><summary>tool result</summary>\n\n```\n" + clipString(r.Content, 4000) + "\n```\n</details>\n\n")
			}
		case llm.RoleAssistant:
			head := "## cairn"
			if msg.Model != "" {
				head += " (" + msg.Model + ")"
			}
			b.WriteString(head + "\n\n")
			if msg.Text != "" {
				b.WriteString(msg.Text + "\n\n")
			}
			for _, c := range msg.ToolCalls {
				b.WriteString("- `" + c.Name + "` " + clipString(string(c.Input), 300) + "\n")
			}
			if len(msg.ToolCalls) > 0 {
				b.WriteString("\n")
			}
		}
	}
	return path, os.WriteFile(path, []byte(b.String()), 0o644)
}

type command struct {
	name, args, desc string
}

var commands = []command{
	{"help", "", "Show commands and keys"},
	{"model", "[auto|fast|balanced|strong|provider/model]", "Show or pin the model (auto = smart routing)"},
	{"models", "", "List every available model by tier"},
	{"router", "", "Show how tasks are routed to models"},
	{"mode", "[ask|auto-edit|plan|yolo]", "Permission mode"},
	{"agents", "", "List agents"},
	{"agent", "new <description> | <name> <task>", "Create an agent, or run one directly"},
	{"cost", "", "Usage and savings by model"},
	{"compact", "", "Summarize the conversation to free context"},
	{"clear", "", "Start a fresh conversation"},
	{"init", "", "Write an AGENTS.md for this project"},
	{"undo", "", "Revert the last file change cairn made"},
	{"rewind", "", "Go back to before an earlier message (esc esc)"},
	{"resume", "", "Pick a saved session to continue"},
	{"parallel", "[2-4|model,model] <task>", "Try a task several ways in git worktrees, keep the best"},
	{"budget", "[dollars|off]", "Cap this session's spend"},
	{"image", "<path>", "Attach an image (or ctrl+v, or drag a file in)"},
	{"mcp", "", "MCP servers and their tools"},
	{"trust", "", "Allow this project's hooks and MCP servers"},
	{"changes", "", "Files changed this session"},
	{"copy", "", "Copy the last answer to the clipboard"},
	{"export", "[file]", "Save the conversation as markdown"},
	{"panel", "", "Toggle the side panel (ctrl+t)"},
	{"mouse", "", "Toggle mouse scrolling vs. native text selection"},
	{"integrate", "[claude|codex|gemini|cursor|opencode]", "Give other AI agents cairn's tools (MCP)"},
	{"premium", "[on|off]", "Let the hardest tasks use usage-billed models (Fable)"},
	{"writer", "[model|off]", "Use a second model to write final replies; switch /model any time, even mid-task"},
	{"doctor", "", "Show detected providers"},
	{"refresh", "", "Re-discover models from providers"},
	{"exit", "", "Quit"},
}

type suggestion struct {
	label, desc, fill string
	run               bool // enter runs it immediately
}

func sortedTiers() []config.Tier {
	return []config.Tier{config.TierFast, config.TierBalanced, config.TierStrong, config.TierMax}
}

func (m *Model) updateSuggestions() {
	v := m.input.Value()
	prev := len(m.sugs)
	m.sugs = nil
	if !strings.HasPrefix(v, "/") || strings.Contains(v, "\n") {
		return
	}
	name, arg, hasArg := strings.Cut(v[1:], " ")
	if !hasArg {
		for _, c := range commands {
			if strings.HasPrefix(c.name, name) {
				m.sugs = append(m.sugs, suggestion{label: "/" + c.name, desc: c.desc, fill: "/" + c.name + map[bool]string{true: " ", false: ""}[c.args != "" && !strings.HasPrefix(c.args, "[")], run: c.args == "" || strings.HasPrefix(c.args, "[")})
			}
		}
	} else {
		var opts []suggestion
		switch name {
		case "model":
			opts = append(opts, suggestion{label: "auto", desc: "smart routing per task"})
			for _, t := range sortedTiers() {
				if mi, ok := m.s.Router.ForTier(t); ok && (t != config.TierMax || mi.Tier == config.TierMax) {
					opts = append(opts, suggestion{label: t.String(), desc: "tier → " + mi.ID})
				}
			}
			for _, mi := range m.s.Reg.Models() {
				opts = append(opts, suggestion{label: mi.ID, desc: mi.Tier.String() + priceTag(mi)})
			}
		case "mode":
			for _, md := range []string{"ask", "auto-edit", "plan", "yolo"} {
				opts = append(opts, suggestion{label: md})
			}
		case "agent":
			opts = append(opts, suggestion{label: "new", desc: "create an agent from a description"})
			for _, d := range m.s.Defs {
				opts = append(opts, suggestion{label: d.Name, desc: truncate(d.Description, 50)})
			}
		}
		for _, o := range opts {
			if strings.HasPrefix(o.label, arg) && o.label != arg {
				o.fill = "/" + name + " " + o.label
				o.run = name != "agent"
				if name == "agent" {
					o.fill += " "
				}
				m.sugs = append(m.sugs, o)
			}
		}
	}
	if len(m.sugs) > 8 {
		m.sugs = m.sugs[:8]
	}
	if len(m.sugs) != prev || m.sugSel >= len(m.sugs) {
		m.sugSel = 0
	}
}

func priceTag(mi config.ModelInfo) string {
	switch {
	case mi.Agentic:
		return " · external agent"
	case mi.Local:
		return " · local, free"
	case mi.Priced():
		return fmt.Sprintf(" · $%g/$%g per M", mi.In, mi.Out)
	}
	return ""
}

func (m *Model) runCommand(line string) tea.Cmd {
	name, arg, _ := strings.Cut(strings.TrimPrefix(line, "/"), " ")
	arg = strings.TrimSpace(arg)
	m.print("\n" + sAccent.Render("› ") + sDim.Render(line))
	switch name {
	case "help", "?":
		m.print(m.helpText())
	case "exit", "quit", "q":
		return m.quit()
	case "clear", "new", "reset":
		if m.running {
			m.interrupt()
		}
		_ = m.s.Save()
		m.s = m.freshSession()
		m.cpBlocks = nil
		m.todos = nil
		m.dec = nil
		if m.fullscreen {
			m.blocks, m.wrapW = nil, 0
			m.follow = true
		}
		m.print(sDim.Render("  Started a new conversation (usage totals kept)."))
		return nil
	case "rewind":
		return m.openRewind()
	case "resume", "sessions":
		return m.openResume()
	case "parallel", "race":
		return m.startParallel(arg)
	case "premium":
		return m.premiumCmd(arg)
	case "writer":
		return m.writerCmd(arg)
	case "budget":
		switch arg {
		case "":
		case "off", "none", "0":
			m.s.Budget = 0
		default:
			v, err := strconv.ParseFloat(strings.TrimPrefix(arg, "$"), 64)
			if err != nil || v <= 0 {
				m.print(sRed.Render("  Usage: /budget 2.50  (dollars), or /budget off"))
				return nil
			}
			m.s.Budget = v
		}
		m.print(sFaint.Render("  │  ") + m.budgetLine() + sFaint.Render("\n     Past 80% of a cap, hard tasks use the balanced tier; at 100% cairn stops. Daily cap: budget.daily in config."))
		return nil
	case "image", "img":
		if arg == "" {
			m.print(sDim.Render("  Usage: /image <path>. You can also press ctrl+v with an image copied, or drag an image file into the terminal."))
			return nil
		}
		if m.attachImage(m.s.Env.Abs(strings.Trim(arg, `'"`))) {
			m.print(sDim.Render(fmt.Sprintf("  Attached. It goes with your next message (%d image(s) waiting).", len(m.s.PendingImages))))
		} else {
			m.print(sRed.Render("  " + m.hint))
			m.hint = ""
		}
		return nil
	case "mcp":
		var b strings.Builder
		if len(m.s.MCP) == 0 {
			b.WriteString(sDim.Render("  No MCP servers connected.") + "\n")
			b.WriteString(sFaint.Render(`     Add one in ~/.config/cairn/config.json:  "mcp_servers": {"github": {"command": "github-mcp-server", "args": ["stdio"]}}`) + "\n")
			b.WriteString(sFaint.Render("     Project servers in .mcp.json or .cairn/config.json need /trust first."))
		}
		for _, c := range m.s.MCP {
			kind := "stdio"
			if c.Cfg.URL != "" {
				kind = "http"
			}
			b.WriteString(sBold.Render("  "+c.Name) + sFaint.Render(fmt.Sprintf("  %s · %d tools", kind, len(c.Tools))) + "\n")
			for _, t := range c.Tools {
				b.WriteString(sDim.Render("    "+t.Name) + sFaint.Render("  "+truncate(t.Description, 70)) + "\n")
			}
		}
		m.print(strings.TrimRight(b.String(), "\n"))
		if note := m.untrustedNote(); note != "" {
			m.print(note)
		}
		return nil
	case "trust":
		if err := config.Trust(m.s.Cwd); err != nil {
			m.print(sRed.Render("  " + err.Error()))
			return nil
		}
		m.print(sGreen.Render("  Trusted ") + shortPath(m.s.Cwd) + sDim.Render(fmt.Sprintf(" · %d hook(s), %d MCP server(s) enabled", len(m.s.Cfg.ProjectHooks), len(m.s.Cfg.ProjectMCP))))
		// Connect servers not already running.
		running := map[string]bool{}
		for _, c := range m.s.MCP {
			running[c.Name] = true
		}
		if len(m.s.Cfg.ProjectMCP) > 0 {
			s := m.s
			m.busyLabel = "connecting MCP servers"
			return func() tea.Msg {
				pending := map[string]config.MCPServer{}
				for k, v := range s.Cfg.ProjectMCP {
					if !running[k] && !v.Disabled {
						pending[k] = v
					}
				}
				return mcpDoneMsg{errs: s.ConnectServers(pending)}
			}
		}
		return nil
	case "undo":
		p, err := m.s.Env.Undo()
		if err != nil {
			m.print(sDim.Render("  " + err.Error()))
		} else {
			m.print(sGreen.Render("  Reverted ") + p + sFaint.Render(fmt.Sprintf(" · %d more undoable", m.s.Env.UndoDepth())))
			m.s.Pending += "<note>The user reverted cairn's last change to " + p + " with /undo.</note>\n"
		}
		return nil
	case "changes", "diff":
		ch := m.s.Env.Changes()
		if len(ch) == 0 {
			m.print(sDim.Render("  No files changed yet."))
			return nil
		}
		var lines []string
		for _, c := range ch {
			lines = append(lines, fmt.Sprintf("     %s %s  %s", sGreen.Render(fmt.Sprintf("+%-4d", c.Add)), sRed.Render(fmt.Sprintf("-%-4d", c.Del)), c.Path))
		}
		m.print(sFaint.Render("  │  ") + fmt.Sprintf("%d files changed", len(ch)) + "\n" + strings.Join(lines, "\n"))
		return nil
	case "copy":
		text := m.lastAnswer()
		if text == "" {
			m.print(sDim.Render("  Nothing to copy yet."))
			return nil
		}
		how, err := copyText(text)
		if err != nil {
			m.print(sRed.Render("  " + err.Error()))
		} else {
			m.print(sGreen.Render("  Copied ") + sDim.Render(fmt.Sprintf("%d characters (%s)", len(text), how)))
		}
		return nil
	case "export":
		p, err := m.export(arg)
		if err != nil {
			m.print(sRed.Render("  " + err.Error()))
		} else {
			m.print(sGreen.Render("  Saved ") + p)
		}
		return nil
	case "panel", "sidebar":
		on := !m.sideOn()
		m.side = &on
		m.resize()
		return nil
	case "mouse":
		if !m.fullscreen {
			m.print(sDim.Render("  Mouse scrolling is only used in full-screen mode."))
			return nil
		}
		m.mouse = !m.mouse
		if m.mouse {
			m.print(sDim.Render("  Mouse wheel scrolls the conversation. /mouse again to select text."))
			return tea.EnableMouseCellMotion
		}
		m.print(sDim.Render("  Mouse released: drag to select text. Scroll with pgup/pgdn or shift+up/down."))
		return tea.DisableMouse
	case "integrate":
		self, err := os.Executable()
		if err != nil {
			m.print(sRed.Render("  " + err.Error()))
			return nil
		}
		args := []string{"integrate"}
		if arg != "" {
			args = append(args, strings.Fields(arg)...)
		}
		m.busyLabel = "installing cairn tools"
		return func() tea.Msg {
			out, err := exec.Command(self, args...).CombinedOutput()
			return asyncDoneMsg{text: indentTail("  "+strings.TrimRight(string(out), "\n"), ""), err: err}
		}
	case "model":
		if arg == "" {
			cur := "auto-routing"
			if m.s.Pin != "" {
				cur = m.s.Pin
			}
			m.print(sDim.Render("  model: ") + cur + sDim.Render("   (/model auto | fast | balanced | strong | provider/model)"))
			m.print(m.routerText())
			return nil
		}
		if arg == "auto" {
			m.s.SetPin("")
			m.dec = nil
			m.print(sFaint.Render("  │  ") + "Auto-routing on: each task gets the cheapest model that can do it well.")
			return nil
		}
		if t, ok := config.ParseTier(arg); ok {
			if t == config.TierMax && !m.s.Cfg.Routing.Premium {
				m.print(sYellow.Render("  The max tier uses usage-billed models. Turn them on first with /premium on, or pin one by name (see /models)."))
				return nil
			}
			if mi, ok := m.s.Router.ForTier(t); ok {
				m.s.SetPin(t.String())
				m.print(sFaint.Render("  │  ") + fmt.Sprintf("Pinned to the %s tier (%s).", t, mi.ID))
				return nil
			}
		}
		if mi, ok := m.s.Reg.Find(arg); ok {
			m.s.SetPin(mi.ID)
			m.print(sFaint.Render("  │  ") + "Pinned to " + mi.ID + priceTag(mi))
			return nil
		}
		m.print(sRed.Render("  Unknown model " + arg + " (see /models)"))
	case "models":
		m.print(m.modelsText())
	case "router", "routing":
		m.print(m.routerText() + "\n\n" + m.learnedTable())
	case "mode":
		switch arg {
		case "ask", "auto-edit", "plan", "yolo":
			m.s.Mode = arg
			m.print(sDim.Render("  Mode: ") + arg)
		case "":
			m.print(sDim.Render("  Mode: ") + m.s.Mode + sDim.Render("  (ask | auto-edit | plan | yolo)"))
		default:
			m.print(sRed.Render("  Unknown mode " + arg))
		}
	case "agents":
		errs := m.s.ReloadDefs()
		m.print(m.agentsText())
		for _, e := range errs {
			m.print(sYellow.Render("  " + e.Error()))
		}
	case "agent":
		return m.agentCommand(arg)
	case "cost", "usage", "stats":
		m.print(m.costText() + "\n" + sDim.Render("  budget: ") + m.budgetLine())
	case "compact":
		if m.running {
			m.print(sYellow.Render("  Busy; try again when the current task finishes."))
			return nil
		}
		m.busyLabel = "Compacting conversation with the fast model…"
		s := m.s
		return func() tea.Msg {
			n := len(s.Messages)
			if err := s.Compact(context.Background()); err != nil {
				return asyncDoneMsg{err: err}
			}
			return asyncDoneMsg{text: sDim.Render(fmt.Sprintf("  Compacted %d messages into a summary.", n))}
		}
	case "init":
		return m.startTurn("/init", initPrompt)
	case "doctor":
		m.print(m.doctorText())
	case "refresh":
		m.busyLabel = "Discovering models…"
		reg := m.s.Reg
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			reg.Refresh(ctx)
			return asyncDoneMsg{text: sDim.Render(fmt.Sprintf("  %d models available.", len(reg.Models())))}
		}
	default:
		m.print(sRed.Render("  Unknown command /" + name + " (try /help)"))
	}
	return nil
}

const initPrompt = `Analyze this codebase and create (or improve, if it exists) an AGENTS.md file at the repository root for future coding agents. Include: a one-paragraph overview; how to build, test, lint and run (exact commands, including running a single test); the high-level architecture and where key things live; and project-specific conventions or gotchas that aren't obvious from the code. Keep it concise (under ~80 lines). Don't list every file and don't include generic advice. Use the explore agent for broad searches.`

func (m *Model) agentCommand(arg string) tea.Cmd {
	sub, rest, _ := strings.Cut(arg, " ")
	rest = strings.TrimSpace(rest)
	if sub == "" {
		m.print(m.agentsText())
		return nil
	}
	if sub == "new" || sub == "create" {
		if rest == "" {
			m.print(sYellow.Render("  Usage: /agent new <what the agent should do>"))
			return nil
		}
		mi, ok := m.s.Router.ForTier(config.TierBalanced)
		if !ok {
			m.print(sRed.Render("  No model available"))
			return nil
		}
		m.busyLabel = "Designing agent with " + mi.Model + "…"
		s := m.s
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			path, err := agent.GenerateDef(ctx, s.Reg.Provider(mi.Provider), mi.Model, s.Cwd, rest)
			if err != nil {
				return asyncDoneMsg{err: err}
			}
			s.ReloadDefs()
			var d agent.Def
			for _, x := range s.Defs {
				if x.Path == path {
					d = x
				}
			}
			tier := "balanced"
			if d.Tier != nil {
				tier = d.Tier.String()
			}
			tl := "all tools"
			if len(d.Tools) > 0 {
				tl = strings.Join(d.Tools, ", ")
			}
			text := sGreen.Render("  Created agent ") + sBold.Render(d.Name) + sDim.Render(" → "+path) +
				"\n     " + sDim.Render(d.Description) +
				"\n     " + sFaint.Render("tier: "+tier+" · tools: "+tl+" · edit the file to tweak it") +
				"\n     " + sFaint.Render("cairn delegates to it automatically, or run it with /agent "+d.Name+" <task>")
			return asyncDoneMsg{text: text}
		}
	}
	// Run a named agent directly.
	found := false
	for _, d := range m.s.Defs {
		if d.Name == sub {
			found = true
		}
	}
	if !found {
		m.print(sRed.Render("  No agent named " + sub + " (see /agents)"))
		return nil
	}
	if rest == "" {
		m.print(sYellow.Render("  Usage: /agent " + sub + " <task>"))
		return nil
	}
	if m.running {
		m.print(sYellow.Render("  Busy; try again when the current task finishes."))
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.turnStart = time.Now()
	m.textStarted = false
	s := m.s
	callID := fmt.Sprintf("direct-%d", time.Now().UnixNano())
	label := fmt.Sprintf("%s(%s)", strings.ToUpper(sub[:1])+sub[1:], truncate(rest, 40))
	go func() {
		m.emit(agent.Event{Kind: agent.EvToolStart, ToolID: callID, Label: label})
		res := s.RunSubagent(ctx, sub, rest, callID, m.emit)
		m.emit(agent.Event{Kind: agent.EvToolEnd, ToolID: callID, Label: label, Result: res})
		if !res.IsError {
			m.emit(agent.Event{Kind: agent.EvText, Text: res.Content + "\n"})
			s.Pending += fmt.Sprintf("<agent_run agent=%q task=%q>\n%s\n</agent_run>\n", sub, rest, clipString(res.Content, 20000))
		}
		var err error
		if ctx.Err() != nil {
			err = context.Canceled
		}
		m.emit(agent.Event{Kind: agent.EvTurnEnd, Err: err})
	}()
	return m.spin.Tick
}

func (m *Model) helpText() string {
	var b strings.Builder
	b.WriteString(sBold.Render("  Commands") + "\n")
	for _, c := range commands {
		b.WriteString("    " + sAccent.Render(lipgloss.NewStyle().Width(10).Render("/"+c.name)) + sFaint.Render(lipgloss.NewStyle().Width(36).Render(c.args)) + sDim.Render(c.desc) + "\n")
	}
	b.WriteString("\n" + sBold.Render("  Keys") + "\n")
	keys := [][2]string{
		{"enter", "send (queues if busy)"}, {"alt+enter / ctrl+j / \\", "newline"}, {"esc", "interrupt"},
		{"shift+tab", "cycle ask → accept edits → plan"}, {"↑ / ↓", "history"}, {"tab", "complete command"},
		{"esc esc", "rewind to an earlier message"}, {"ctrl+v", "paste an image"},
		{"pgup / pgdn · wheel", "scroll the conversation"}, {"shift+up / down", "scroll 3 lines"}, {"ctrl+end", "jump to latest"},
		{"ctrl+t", "side panel"}, {"ctrl+l", "redraw"}, {"ctrl+c ×2", "quit"},
	}
	for _, k := range keys {
		b.WriteString("    " + sAccent.Render(lipgloss.NewStyle().Width(26).Render(k[0])) + sDim.Render(k[1]) + "\n")
	}
	b.WriteString("\n" + sBold.Render("  Input") + "\n")
	b.WriteString(sDim.Render("    @path attaches a file or directory · !cmd runs a shell command and shares its output") + "\n")
	b.WriteString(sDim.Render("    Agents live in .cairn/agents/*.md (also reads .claude/agents). Project notes: AGENTS.md / CLAUDE.md"))
	return b.String()
}

func (m *Model) routerText() string {
	var b strings.Builder
	b.WriteString(sBold.Render("  Routing") + sDim.Render("  (each task is classified locally, no extra model call)") + "\n")
	tbl := m.s.Router.Table()
	desc := map[config.Tier]string{
		config.TierFast:     "lookups, explanations, small edits, subagent searches, compaction",
		config.TierBalanced: "typical coding: features, fixes, tests",
		config.TierStrong:   "architecture, hard debugging, refactors, reviews, retries after failure",
		config.TierMax:      "the hardest work only, billed to your cloud credits (usage-based)",
	}
	for _, t := range sortedTiers() {
		mi, ok := tbl[t]
		if t == config.TierMax && !ok {
			if !m.s.Reg.HasPremium() {
				continue
			}
			b.WriteString("    " + tierStyle(t).Render(lipgloss.NewStyle().Width(12).Render(t.String())) + sFaint.Render("off. Usage-billed; turn on with /premium on") + "\n")
			continue
		}
		name := sRed.Render("unavailable")
		if ok {
			name = mi.ID + sFaint.Render(priceTag(mi))
		}
		b.WriteString("    " + tierStyle(t).Render(lipgloss.NewStyle().Width(12).Render(t.String())) + name + "\n")
		b.WriteString("    " + strings.Repeat(" ", 12) + sFaint.Render(desc[t]) + "\n")
	}
	b.WriteString(sFaint.Render("    Override per tier in ~/.config/cairn/config.json → routing.fast / balanced / strong"))
	return b.String()
}

func (m *Model) modelsText() string {
	models := m.s.Reg.Models()
	if len(models) == 0 {
		return sRed.Render("  No models available. Run /doctor.")
	}
	byProv := map[string][]config.ModelInfo{}
	var provs []string
	for _, mi := range models {
		if _, ok := byProv[mi.Provider]; !ok {
			provs = append(provs, mi.Provider)
		}
		byProv[mi.Provider] = append(byProv[mi.Provider], mi)
	}
	sort.Strings(provs)
	var b strings.Builder
	for _, p := range provs {
		list := byProv[p]
		b.WriteString("  " + sBold.Render(p) + sFaint.Render(fmt.Sprintf(" (%d)", len(list))) + "\n")
		shown := 0
		for _, mi := range list {
			if shown >= 12 {
				b.WriteString(sFaint.Render(fmt.Sprintf("    … %d more (use /model %s/<name>)\n", len(list)-shown, p)))
				break
			}
			b.WriteString("    " + tierStyle(mi.Tier).Render(lipgloss.NewStyle().Width(9).Render(mi.Tier.String())) + mi.Model + sFaint.Render(priceTag(mi)) + "\n")
			shown++
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *Model) agentsText() string {
	var b strings.Builder
	b.WriteString(sBold.Render("  Agents") + sDim.Render("  (the main agent delegates via the task tool; /agent new <description> to create)") + "\n")
	for _, d := range m.s.Defs {
		tier := "balanced"
		if d.Tier != nil {
			tier = d.Tier.String()
		}
		if d.Model != "" {
			tier = d.Model
		}
		src := "built-in"
		if d.Path != "" {
			src = d.Path
		}
		b.WriteString("    " + sAccent.Render(lipgloss.NewStyle().Width(16).Render(d.Name)) + sDim.Render(truncate(d.Description, max(30, m.width-40))) + "\n")
		tl := "all tools"
		if len(d.Tools) > 0 {
			tl = strings.Join(d.Tools, ", ")
		}
		b.WriteString("    " + strings.Repeat(" ", 16) + sFaint.Render(tier+" · "+tl+" · "+src) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *Model) costText() string {
	stats := m.s.StatsList()
	if len(stats) == 0 {
		return sDim.Render("  No usage yet.")
	}
	var b strings.Builder
	b.WriteString(sBold.Render("  Usage by model") + "\n")
	for _, st := range stats {
		u := st.Usage
		b.WriteString(fmt.Sprintf("    %s %-40s %4d calls  %8s in  %7s out  %8s cached  %s\n",
			tierStyle(st.Tier).Render(fmt.Sprintf("%-8s", st.Tier)), st.Model, st.Calls,
			fmtTokens(u.InputTokens+u.CacheWriteTokens), fmtTokens(u.OutputTokens), fmtTokens(u.CacheReadTokens), fmtCost(st.Cost)))
	}
	cost, base, _ := m.s.Totals()
	b.WriteString("    " + sBold.Render("total "+fmtCost(cost)))
	if base > cost && cost > 0 {
		b.WriteString(sGreen.Render(fmt.Sprintf("   saved %s (%.0f%%) vs running everything on the strong model", fmtCost(base-cost), (base-cost)/base*100)))
	}
	return b.String()
}

func (m *Model) doctorText() string {
	var b strings.Builder
	b.WriteString(sBold.Render("  Providers") + "\n")
	if len(m.s.Reg.Status) == 0 {
		b.WriteString(sRed.Render("    none detected") + "\n")
	}
	for _, st := range m.s.Reg.Status {
		b.WriteString("    " + lipgloss.NewStyle().Width(14).Render(st.Name) + sFaint.Render(lipgloss.NewStyle().Width(7).Render(st.Kind)) + sDim.Render(st.Detail) + "\n")
	}
	b.WriteString(sDim.Render(`
    API keys:   ANTHROPIC_API_KEY (or ` + "`ant auth login`" + `), OPENAI_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY,
                GROQ_API_KEY, DEEPSEEK_API_KEY, XAI_API_KEY, MISTRAL_API_KEY, TOGETHER_API_KEY, CEREBRAS_API_KEY
    Local:      Ollama (localhost:11434), LM Studio (localhost:1234), or any OpenAI-compatible server in config
    CLIs:       claude, codex, gemini, opencode, cursor-agent, aider on PATH (use /model claude-cli/default)
    Config:     ` + config.ConfigDir() + "/config.json"))
	return b.String()
}

// premiumCmd shows or changes whether routing may use usage-billed models.
func (m *Model) premiumCmd(arg string) tea.Cmd {
	switch strings.ToLower(arg) {
	case "on", "off":
		on := strings.EqualFold(arg, "on")
		if on && !m.s.Reg.HasPremium() {
			m.print(sYellow.Render("  No usage-billed model is available. It needs an Anthropic API key or `ant auth login` with cloud credits."))
			return nil
		}
		m.s.Cfg.Routing.Premium = on
		if err := config.SetUserRouting("premium", on); err != nil {
			m.print(sRed.Render("  Couldn't save the setting: " + err.Error()))
		}
		if on {
			m.print(sDim.Render("  Usage-billed models are on. The hardest tasks (and retries after a strong-tier failure) go to ") + sBold.Render(m.maxModelName()) + sDim.Render(". It bills your cloud credits; /budget still applies."))
		} else {
			m.print(sDim.Render("  Usage-billed models are off. Routing stays on fast, balanced and strong."))
		}
	case "":
		state := "off"
		if m.s.Cfg.Routing.Premium {
			state = "on"
		}
		if !m.s.Reg.HasPremium() {
			m.print(sDim.Render("  No usage-billed model available. It needs an Anthropic API key or `ant auth login` with cloud credits."))
			return nil
		}
		m.print(sDim.Render("  Usage-billed models: ") + sBold.Render(state) + sDim.Render(" ("+m.maxModelName()+"). /premium on or /premium off. Pin one directly with /model max."))
	default:
		m.print(sRed.Render("  Usage: /premium on | off"))
	}
	return nil
}

func (m *Model) maxModelName() string {
	for _, mi := range m.s.Reg.Models() {
		if mi.Premium {
			return mi.Model + priceTag(mi)
		}
	}
	return "premium model"
}

// writerCmd shows or sets the model that writes final replies.
func (m *Model) writerCmd(arg string) tea.Cmd {
	switch strings.ToLower(arg) {
	case "":
		cur := m.s.LiveWriter()
		if cur == "" {
			cur = "off"
		}
		m.print(sDim.Render("  writer: ") + sBold.Render(cur) + sDim.Render("   the routed model does the work, the writer composes the final reply.  /writer fast | balanced | strong | provider/model | off"))
	case "off", "none":
		m.s.SetWriter("")
		m.print(sDim.Render("  Writer off: the working model writes its own replies."))
	default:
		if t, ok := config.ParseTier(arg); ok {
			if t == config.TierMax && !m.s.Cfg.Routing.Premium {
				m.print(sYellow.Render("  The max tier is usage-billed. Turn it on with /premium on first."))
				return nil
			}
			if _, ok := m.s.Router.ForTier(t); !ok {
				m.print(sRed.Render("  No model available for tier " + t.String()))
				return nil
			}
			m.s.SetWriter(t.String())
			m.print(sDim.Render("  Replies will be written by the " + t.String() + " tier. Switch the working model any time with /model, even mid-task."))
			return nil
		}
		mi, ok := m.s.Reg.Find(arg)
		if !ok {
			m.print(sRed.Render("  Unknown model " + arg + " (see /models)"))
			return nil
		}
		m.s.SetWriter(mi.ID)
		m.print(sDim.Render("  Replies will be written by " + mi.ID + priceTag(mi)))
	}
	return nil
}
