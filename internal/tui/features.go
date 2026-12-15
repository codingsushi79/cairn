package tui

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
)

// ---------- picker ----------

type pickItem struct {
	label, desc string
}

// picker is a list chooser shown in place of the input box.
type picker struct {
	title    string
	items    []pickItem
	sel      int
	onPick   func(i int) tea.Cmd
	onCancel func() tea.Cmd
}

func (m *Model) openPicker(p *picker) { m.pick = p }

func (m *Model) handlePickKey(k tea.KeyMsg) tea.Cmd {
	p := m.pick
	switch k.String() {
	case "up", "k", "shift+tab":
		p.sel = (p.sel - 1 + len(p.items)) % len(p.items)
	case "down", "j", "tab":
		p.sel = (p.sel + 1) % len(p.items)
	case "enter":
		m.pick = nil
		return p.onPick(p.sel)
	case "esc", "ctrl+c", "q":
		m.pick = nil
		if p.onCancel != nil {
			return p.onCancel()
		}
	default:
		if n, err := strconv.Atoi(k.String()); err == nil && n >= 1 && n <= len(p.items) {
			m.pick = nil
			return p.onPick(n - 1)
		}
	}
	return nil
}

func (m *Model) renderPicker(w int) string {
	p := m.pick
	maxRows := 10
	if m.height > 0 {
		maxRows = max(3, min(14, m.height/2-4))
	}
	start := 0
	if p.sel >= maxRows {
		start = p.sel - maxRows + 1
	}
	var b strings.Builder
	b.WriteString(sAccent.Bold(true).Render(p.title) + "\n\n")
	labelW := 0
	for _, it := range p.items {
		labelW = max(labelW, lipgloss.Width(it.label))
	}
	labelW = min(labelW+2, w/2)
	for i := start; i < len(p.items) && i < start+maxRows; i++ {
		it := p.items[i]
		num := fmt.Sprintf("%d. ", i+1)
		label := lipgloss.NewStyle().Width(labelW).Render(ansi.Truncate(it.label, labelW-1, "…"))
		desc := ansi.Truncate(it.desc, max(4, w-labelW-14), "…")
		if i == p.sel {
			b.WriteString(sAccent.Render("› "+num+label) + sDim.Render(desc) + "\n")
		} else {
			b.WriteString(sDim.Render("  "+num) + label + sFaint.Render(desc) + "\n")
		}
	}
	if len(p.items) > maxRows {
		b.WriteString(sFaint.Render(fmt.Sprintf("  %d of %d", p.sel+1, len(p.items))) + "\n")
	}
	b.WriteString("\n" + sFaint.Render("↑↓ choose · enter select · esc cancel"))
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(0, 1).Width(w-2).Render(b.String()) + "\n"
}

// ---------- rewind ----------

func (m *Model) openRewind() tea.Cmd {
	cps := m.s.Checkpoints
	if len(cps) == 0 {
		m.print(sDim.Render("  ⎿  Nothing to rewind yet."))
		return nil
	}
	var items []pickItem
	var idx []int
	for i := len(cps) - 1; i >= 0; i-- {
		cp := cps[i]
		items = append(items, pickItem{label: firstLineOf(cp.Prompt, 60), desc: cp.Time.Format("15:04")})
		idx = append(idx, i)
	}
	m.openPicker(&picker{
		title: "Rewind to before which message?",
		items: items,
		onPick: func(i int) tea.Cmd {
			cpIndex := idx[i]
			cp := m.s.Checkpoints[cpIndex]
			opts := []pickItem{
				{"Conversation and files", "undo cairn's file changes since then too"},
				{"Conversation only", "keep the files as they are"},
			}
			if cp.Undo < 0 {
				opts = opts[1:]
			}
			m.openPicker(&picker{
				title: "Rewind what?",
				items: opts,
				onPick: func(j int) tea.Cmd {
					files := cp.Undo >= 0 && j == 0
					m.doRewind(cpIndex, files)
					return nil
				},
			})
			return nil
		},
	})
	return nil
}

func (m *Model) doRewind(i int, files bool) {
	if m.running {
		m.interrupt()
	}
	prompt := m.s.Checkpoints[i].Prompt
	reverted, err := m.s.Rewind(i, files)
	if err != nil {
		m.print(sRed.Render("  ⎿  " + err.Error()))
		return
	}
	if m.fullscreen && i < len(m.cpBlocks) {
		m.blocks, m.wrapW = m.blocks[:m.cpBlocks[i]], 0
		m.cpBlocks = m.cpBlocks[:i]
		m.follow = true
	}
	msg := "Rewound the conversation"
	if len(reverted) > 0 {
		msg += fmt.Sprintf(" and %d file(s): %s", len(reverted), strings.Join(reverted, ", "))
	}
	m.print(sGreen.Render("  ⎿  " + msg))
	m.input.SetValue(prompt)
	m.input.CursorEnd()
	m.afterInput()
}

func firstLineOf(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	return truncate(s, n)
}

// ---------- resume ----------

func (m *Model) openResume() tea.Cmd {
	list := agent.ListSessions(m.s.Cwd)
	scope := "this directory"
	if len(list) == 0 {
		list = agent.ListSessions("")
		scope = "all directories"
	}
	var items []pickItem
	var chosen []agent.SessionInfo
	for _, si := range list {
		if si.ID == m.s.ID {
			continue
		}
		title := si.Title
		if title == "" {
			title = si.ID
		}
		desc := fmt.Sprintf("%s · %d messages", ago(si.Updated), si.Messages)
		if scope != "this directory" {
			desc += " · " + shortPath(si.Cwd)
		}
		items = append(items, pickItem{label: title, desc: desc})
		chosen = append(chosen, si)
		if len(items) == 50 {
			break
		}
	}
	if len(items) == 0 {
		m.print(sDim.Render("  ⎿  No saved sessions yet."))
		return nil
	}
	m.openPicker(&picker{
		title: "Resume a session (" + scope + ")",
		items: items,
		onPick: func(i int) tea.Cmd {
			si := chosen[i]
			if m.running {
				m.interrupt()
			}
			_ = m.s.Save()
			fresh := m.freshSession()
			if si.Cwd != m.s.Cwd {
				m.print(sYellow.Render("  ⎿  That session was in " + shortPath(si.Cwd) + "; it continues here in " + shortPath(m.s.Cwd)))
			}
			if err := fresh.LoadFile(si.Path); err != nil {
				m.print(sRed.Render("  ⎿  " + err.Error()))
				return nil
			}
			m.s = fresh
			m.todos, m.dec = nil, nil
			if m.fullscreen {
				m.blocks, m.wrapW, m.cpBlocks = nil, 0, nil
				m.appendBlock(m.banner())
			}
			m.replayHistory()
			return nil
		},
	})
	return nil
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return t.Format("Jan 2")
}

// freshSession makes a new session sharing this one's settings, tools,
// MCP connections and file history.
func (m *Model) freshSession() *agent.Session {
	fresh := agent.NewSession(m.s.Cwd, m.s.Cfg, m.s.Reg)
	fresh.Mode, fresh.Pin, fresh.Stats, fresh.Budget = m.s.Mode, m.s.Pin, m.s.Stats, m.s.Budget
	fresh.Env = m.s.Env
	fresh.Env.Todos = nil
	fresh.MCP = m.s.MCP
	fresh.OnHook = m.s.OnHook
	return fresh
}

// replayHistory prints a resumed conversation.
func (m *Model) replayHistory() {
	m.textStarted = false
	for _, msg := range m.s.Messages {
		switch {
		case msg.Role == llm.RoleUser && msg.Text != "":
			m.print("\n" + m.renderUser(stripContext(msg.Text)))
			m.textStarted = false
		case msg.Role == llm.RoleAssistant:
			for _, c := range msg.ToolCalls {
				m.print(sDim.Render("⏺ " + c.Name))
			}
			if strings.TrimSpace(msg.Text) != "" {
				m.print(m.renderMarkdown(msg.Text))
			}
		}
	}
	m.print(sDim.Render(fmt.Sprintf("\n  ⎿  Resumed %q (%d messages)", m.s.Title, len(m.s.Messages))))
}

var contextRE = regexp.MustCompile(`(?s)<(shell|file|directory|hooks|note)[^>]*>.*?</(shell|file|directory|hooks|note)>\s*`)

// stripContext hides attached file and shell blocks when replaying.
func stripContext(s string) string { return strings.TrimSpace(contextRE.ReplaceAllString(s, "")) }

// ---------- images ----------

var imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

func (m *Model) attachImage(path string) bool {
	img, err := agent.AttachImage(path)
	if err != nil {
		m.hint = "image: " + err.Error()
		m.lastCtrlC = time.Now()
		return false
	}
	m.s.PendingImages = append(m.s.PendingImages, img)
	return true
}

// pasteImage attaches an image from the clipboard (ctrl+v).
func (m *Model) pasteImage() bool {
	data, err := clipboardImage()
	if err != nil || len(data) == 0 {
		return false
	}
	dir := filepath.Join(config.DataDir(), "images")
	os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, time.Now().Format("20060102-150405.000")+".png")
	if os.WriteFile(p, data, 0o600) != nil {
		return false
	}
	return m.attachImage(p)
}

func clipboardImage() ([]byte, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("osascript", "-e", "the clipboard as «class PNGf»").Output()
		if err != nil {
			return nil, err
		}
		s := strings.TrimSpace(string(out))
		i := strings.Index(s, "PNGf")
		j := strings.LastIndex(s, "»")
		if i < 0 || j < i {
			return nil, fmt.Errorf("no image")
		}
		return hex.DecodeString(s[i+4 : j])
	default:
		if _, err := exec.LookPath("wl-paste"); err == nil {
			return exec.Command("wl-paste", "--type", "image/png").Output()
		}
		return exec.Command("xclip", "-selection", "clipboard", "-t", "image/png", "-o").Output()
	}
}

// pastedImagePath recognises a dragged-in image file path.
func (m *Model) pastedImagePath(text string) string {
	t := strings.TrimSpace(text)
	t = strings.Trim(t, `'"`)
	t = strings.ReplaceAll(t, `\ `, " ")
	if strings.Contains(t, "\n") || !imageExt[strings.ToLower(filepath.Ext(t))] {
		return ""
	}
	p := m.s.Env.Abs(t)
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

func (m *Model) imageChips(w int) string {
	if len(m.s.PendingImages) == 0 {
		return ""
	}
	var parts []string
	for i, img := range m.s.PendingImages {
		parts = append(parts, sAccent.Render(fmt.Sprintf("[image %d]", i+1))+sFaint.Render(" "+filepath.Base(img.Path)))
	}
	line := "  " + strings.Join(parts, "  ") + sFaint.Render("  · backspace on empty input removes")
	return ansi.Truncate(line, w, "…") + "\n"
}

// ---------- parallel attempts ----------

type parallelDoneMsg struct {
	task     string
	attempts []*agent.Attempt
	err      error
}

func parseParallel(arg string) (models []string, task string) {
	f := strings.Fields(arg)
	if len(f) == 0 {
		return nil, ""
	}
	models = []string{"balanced", "strong"}
	byCount := map[int][]string{2: {"balanced", "strong"}, 3: {"fast", "balanced", "strong"}, 4: {"fast", "balanced", "strong", "strong"}}
	switch n, err := strconv.Atoi(f[0]); {
	case err == nil && byCount[n] != nil:
		models = byCount[n]
		f = f[1:]
	case err == nil:
		return nil, ""
	case strings.Contains(f[0], ","):
		models = strings.Split(f[0], ",")
		f = f[1:]
	}
	return models, strings.Join(f, " ")
}

func (m *Model) startParallel(arg string) tea.Cmd {
	models, task := parseParallel(arg)
	if task == "" {
		m.print(sDim.Render("  ⎿  Usage: /parallel [2-4 | model,model,…] <task>   e.g. /parallel fix the flaky login test"))
		return nil
	}
	if m.running {
		m.print(sYellow.Render("  ⎿  Wait for the current turn to finish (or esc)."))
		return nil
	}
	if _, err := agent.RepoRoot(m.s.Cwd); err != nil {
		m.print(sRed.Render("  ⎿  " + err.Error()))
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.turnStart = time.Now()
	m.active = append(m.active, &activeTool{id: "parallel", label: fmt.Sprintf("Parallel(%d attempts: %s)", len(models), strings.Join(models, ", ")), start: time.Now(), parallel: true})
	s, emit := m.s, m.emit
	return tea.Batch(m.spin.Tick, func() tea.Msg {
		attempts, err := s.RunParallel(ctx, task, models, "parallel", emit)
		return parallelDoneMsg{task: task, attempts: attempts, err: err}
	})
}

func (m *Model) finishParallel(msg parallelDoneMsg) tea.Cmd {
	m.running, m.cancel = false, nil
	for i, t := range m.active {
		if t.id == "parallel" {
			m.active = append(m.active[:i], m.active[i+1:]...)
			break
		}
	}
	if msg.err != nil {
		m.print(sRed.Render("  ✗ " + msg.err.Error()))
		return nil
	}
	var items []pickItem
	var usable []*agent.Attempt
	for _, a := range msg.attempts {
		model := a.Used
		if model == "" {
			model = a.Model
		}
		head := fmt.Sprintf("\n%s %s", sAccent.Render(fmt.Sprintf("Attempt %d", a.Index)), sDim.Render(fmt.Sprintf("%s · %s · %s", model, fmtDuration(a.Took), fmtCost(a.Cost))))
		if a.Err != nil {
			m.print(head + "\n" + sRed.Render("  ⎿  "+a.Err.Error()))
			continue
		}
		body := sDim.Render("  ⎿  ") + fmt.Sprintf("%d files ", a.Files) + sGreen.Render(fmt.Sprintf("+%d", a.Add)) + " " + sRed.Render(fmt.Sprintf("-%d", a.Del))
		if stat := strings.TrimSpace(a.Stat); stat != "" {
			body += "\n" + sFaint.Render(indentTail("     "+stat, "     "))
		}
		if r := strings.TrimSpace(a.Report); r != "" {
			body += "\n" + sFaint.Render(indentTail("     "+clipLines(r, 6), "     "))
		}
		m.print(head + "\n" + body)
		if a.Files > 0 {
			items = append(items, pickItem{label: fmt.Sprintf("Attempt %d · %s", a.Index, model), desc: fmt.Sprintf("%d files +%d -%d · %s", a.Files, a.Add, a.Del, fmtCost(a.Cost))})
			usable = append(usable, a)
		}
	}
	cleanup := func(keep string) {
		go m.s.CleanupAttempts(msg.attempts, keep)
	}
	if len(usable) == 0 {
		m.print(sDim.Render("\n  ⎿  No attempt changed any files."))
		cleanup("")
		return nil
	}
	items = append(items, pickItem{label: "Keep none", desc: "discard every attempt"}, pickItem{label: "Keep all as branches", desc: "apply nothing; inspect with git"})
	m.openPicker(&picker{
		title: "Apply which attempt to your working tree?",
		items: items,
		onPick: func(i int) tea.Cmd {
			switch {
			case i < len(usable):
				a := usable[i]
				if err := m.s.ApplyAttempt(a); err != nil {
					m.print(sRed.Render("  ⎿  " + err.Error()))
					cleanup(a.Branch)
					return nil
				}
				m.print(sGreen.Render(fmt.Sprintf("  ⎿  Applied attempt %d", a.Index)) + sDim.Render(" · /undo or /rewind reverts it"))
				m.s.Pending += fmt.Sprintf("<parallel task=%q>\nThe user ran %d attempts in parallel and applied attempt %d (%s). Its report:\n%s\n</parallel>\n", msg.task, len(msg.attempts), a.Index, a.Used, clipString(a.Report, 4000))
				cleanup("")
			case i == len(usable):
				m.print(sDim.Render("  ⎿  Discarded all attempts."))
				cleanup("")
			default:
				var br []string
				for _, a := range msg.attempts {
					br = append(br, a.Branch)
				}
				m.print(sDim.Render("  ⎿  Kept branches: " + strings.Join(br, " ") + " (worktrees in " + shortPath(filepath.Dir(msg.attempts[0].Dir)) + ")"))
			}
			return nil
		},
		onCancel: func() tea.Cmd {
			m.print(sDim.Render("  ⎿  Discarded all attempts."))
			cleanup("")
			return nil
		},
	})
	return nil
}

// ---------- MCP, trust, budget ----------

type mcpDoneMsg struct {
	errs map[string]error
}

func (m *Model) connectMCP() tea.Cmd {
	s := m.s
	return func() tea.Msg { return mcpDoneMsg{errs: s.ConnectMCP()} }
}

func (m *Model) mcpReport(errs map[string]error) string {
	var parts []string
	for _, c := range m.s.MCP {
		parts = append(parts, fmt.Sprintf("%s %s", c.Name, sFaint.Render(fmt.Sprintf("(%d tools)", len(c.Tools)))))
	}
	sort.Strings(parts)
	out := ""
	if len(parts) > 0 {
		out = sDim.Render("  mcp: ") + strings.Join(parts, sFaint.Render(" · "))
	}
	for name, err := range errs {
		if out != "" {
			out += "\n"
		}
		out += sRed.Render(fmt.Sprintf("  mcp: %s failed: %v", name, err))
	}
	return out
}

// untrustedNote mentions project hooks/servers waiting for /trust.
func (m *Model) untrustedNote() string {
	cfg := m.s.Cfg
	if config.Trusted(m.s.Cwd) || (len(cfg.ProjectMCP) == 0 && len(cfg.ProjectHooks) == 0) {
		return ""
	}
	var what []string
	if n := len(cfg.ProjectMCP); n > 0 {
		what = append(what, fmt.Sprintf("%d MCP server(s)", n))
	}
	if n := len(cfg.ProjectHooks); n > 0 {
		what = append(what, fmt.Sprintf("%d hook(s)", n))
	}
	return sYellow.Render("  This project defines "+strings.Join(what, " and ")+" that run commands on your machine.") + "\n" +
		sDim.Render("  Review .cairn/config.json and .mcp.json, then /trust to enable them.")
}

func (m *Model) budgetLine() string {
	cost, _, _ := m.s.Totals()
	var parts []string
	if m.s.Budget > 0 {
		parts = append(parts, fmt.Sprintf("session %s of %s", fmtCost(cost), fmtCost(m.s.Budget)))
	} else {
		parts = append(parts, fmt.Sprintf("session %s (no cap)", fmtCost(cost)))
	}
	day := agent.DailySpend()
	if d := m.s.Cfg.Budget.Daily; d > 0 {
		parts = append(parts, fmt.Sprintf("today %s of %s", fmtCost(day), fmtCost(d)))
	} else {
		parts = append(parts, fmt.Sprintf("today %s", fmtCost(day)))
	}
	return strings.Join(parts, " · ")
}

func (m *Model) learnedTable() string {
	st := agent.LearnedStats(m.s.Cwd)
	if len(st) == 0 {
		return sFaint.Render("  No routing history for this project yet. cairn learns which kinds of task needed a retry.")
	}
	keys := make([]string, 0, len(st))
	for k := range st {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(sBold.Render("  Learned in this project") + sFaint.Render("  (retries / turns; 40%+ moves that kind of task up a tier)") + "\n")
	for _, k := range keys {
		v := st[k]
		tier, reason, _ := strings.Cut(k, "|")
		line := fmt.Sprintf("    %-9s %-34s %d/%d", tier, truncate(reason, 34), v[0], v[1])
		if v[1] >= 4 && float64(v[0])/float64(v[1]) >= 0.4 && tier != "strong" {
			b.WriteString(sYellow.Render(line+"  ↑ escalated") + "\n")
		} else {
			b.WriteString(sDim.Render(line) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// Close stops MCP servers; call after the program exits.
func (m *Model) Close() { m.s.CloseMCP() }
