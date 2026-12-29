// Package tui is cairn's interactive terminal interface. By default it takes
// the whole screen: a scrollable transcript above an input area pinned to the
// bottom, with a side panel on wide terminals. With Inline set it instead
// prints finished output to normal terminal scrollback and redraws only the
// live region.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/router"
	"github.com/codingsushi79/cairn/internal/tools"
)

// Version is set at build time: -ldflags "-X github.com/codingsushi79/cairn/internal/tui.Version=0.2.0"
var Version = "0.4.0-dev"

type activeTool struct {
	id, label, agent string
	start            time.Time
	model            string
	sub              []string
	parallel         bool
}

type eventsMsg []agent.Event
type shellDoneMsg struct{ cmd, out string }
type asyncDoneMsg struct {
	text string
	err  error
}
type tickMsg struct{}

// SubmitMsg submits a prompt as if typed (used for `cairn "prompt"`).
type SubmitMsg string

type Model struct {
	s       *agent.Session
	width   int
	height  int
	input   textarea.Model
	spin    spinner.Model
	events  chan agent.Event
	md      *glamour.TermRenderer
	mdWidth int

	running   bool
	busyLabel string // for non-turn background work
	cancel    context.CancelFunc
	turnStart time.Time
	dec       *router.Decision

	live        strings.Builder
	textStarted bool
	thinking    string
	thinkingOn  bool

	active []*activeTool
	todos  []tools.Todo

	perm         *agent.PermRequest
	permSel      int
	permFeedback bool

	queue   []string
	history []string
	histIdx int
	draft   string

	sugs   []suggestion
	sugSel int

	lastCtrlC time.Time
	hint      string
	out       []string
	resumed   bool

	// full-screen state
	fullscreen bool
	blocks     []string // finished transcript output
	wrapped    []string // blocks wrapped to wrapW
	wrapW      int
	follow     bool // stick to the bottom
	top        int  // first visible line when not following
	total      int  // transcript+live lines at last render
	bodyH      int
	side       *bool // nil = automatic by width
	mouse      bool

	pick      *picker
	permQueue []*agent.PermRequest
	cpBlocks  []int // transcript length at each checkpoint, for /rewind
	lastEsc   time.Time

	// ExitSummary is printed by main after the program ends.
	ExitSummary string
}

// Options configure the interface.
type Options struct {
	Inline  bool // print to scrollback instead of taking the screen
	NoMouse bool
}

func New(s *agent.Session, resumed bool, opt Options) *Model {
	ta := textarea.New()
	ta.Placeholder = "Ask anything · / commands · @file to attach · ! shell"
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.CharLimit = 0
	ta.SetHeight(1)
	ta.MaxHeight = 12
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Placeholder = sFaint
	ta.BlurredStyle = ta.FocusedStyle
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("alt+enter", "ctrl+j"))
	ta.Focus()

	sp := spinner.New()
	sp.Spinner = spinner.Spinner{Frames: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}, FPS: time.Second / 12}
	sp.Style = sAccent

	m := &Model{s: s, input: ta, spin: sp, events: make(chan agent.Event, 4096), width: 100, resumed: resumed,
		fullscreen: !opt.Inline, follow: true, mouse: !opt.Inline && !opt.NoMouse}
	m.history = loadHistory()
	m.histIdx = len(m.history)
	s.Env.OnTodos = func(t []tools.Todo) { m.events <- agent.Event{Kind: agent.EvTodos, Todos: t} }
	s.OnHook = func(event, cmd, failure string) {
		m.events <- agent.Event{Kind: agent.EvHook, Label: event + ": " + cmd, Text: failure}
	}
	return m
}

func (m *Model) Init() tea.Cmd {
	banner := m.banner()
	if note := m.untrustedNote(); note != "" {
		banner += "\n" + note + "\n"
	}
	cmds := []tea.Cmd{textarea.Blink, m.spin.Tick, m.waitEvents()}
	if len(m.s.Cfg.ActiveMCP(m.s.Cwd)) > 0 {
		m.busyLabel = "connecting MCP servers"
		cmds = append(cmds, m.connectMCP())
	}
	if m.fullscreen {
		m.appendBlock(banner)
		return tea.Batch(cmds...)
	}
	return tea.Batch(append(cmds, tea.Println(banner))...)
}

func (m *Model) waitEvents() tea.Cmd {
	ch := m.events
	return func() tea.Msg {
		e := <-ch
		batch := eventsMsg{e}
		for len(batch) < 512 {
			select {
			case e2 := <-ch:
				batch = append(batch, e2)
			default:
				return batch
			}
		}
		return batch
	}
}

func (m *Model) emit(e agent.Event) { m.events <- e }

// print queues lines for scrollback; flushed once per Update in order.
func (m *Model) print(s string) { m.out = append(m.out, s) }

func (m *Model) flushOut() tea.Cmd {
	if len(m.out) == 0 {
		return nil
	}
	s := strings.Join(m.out, "\n")
	m.out = nil
	if m.fullscreen {
		m.appendBlock(s)
		return nil
	}
	return tea.Println(s)
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resize()
	case tea.MouseMsg:
		m.handleMouse(msg)
		return m, nil
	case tea.KeyMsg:
		if cmd, handled := m.handleKey(msg); handled {
			return m, tea.Batch(m.flushOut(), cmd)
		}
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)
		m.afterInput()
	case eventsMsg:
		for _, e := range msg {
			if c := m.handleEvent(e); c != nil {
				cmds = append(cmds, c)
			}
		}
		// Print before reading more events so scrollback stays in order.
		return m, tea.Batch(tea.Sequence(m.flushOut(), m.waitEvents()), tea.Batch(cmds...))
	case parallelDoneMsg:
		return m, tea.Batch(m.finishParallel(msg), m.flushOut())
	case mcpDoneMsg:
		if r := m.mcpReport(msg.errs); r != "" {
			m.print(r)
		}
		m.busyLabel = ""
	case SubmitMsg:
		m.addHistory(string(msg))
		return m, tea.Batch(m.submit(string(msg)), m.flushOut())
	case shellDoneMsg:
		out := strings.TrimRight(msg.out, "\n")
		m.print(sFaint.Render("  │  ") + indentTail(clipLines(out, 30), "     "))
		m.s.Pending += fmt.Sprintf("<shell command=%q>\n%s\n</shell>\n", msg.cmd, clipString(out, 20000))
		m.busyLabel = ""
	case asyncDoneMsg:
		m.busyLabel = ""
		if msg.err != nil {
			m.print(sRed.Render("  error: " + msg.err.Error()))
		} else if msg.text != "" {
			m.print(msg.text)
		}
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		cmds = append(cmds, cmd)
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)
	}
	cmds = append([]tea.Cmd{m.flushOut()}, cmds...)
	return m, tea.Sequence(cmds[0], tea.Batch(cmds[1:]...))
}

// resize fits the input and markdown renderer to the transcript width.
func (m *Model) resize() {
	m.input.SetWidth(max(10, m.width-4))
	w := m.width
	if m.fullscreen {
		w = m.mainWidth()
	}
	if m.mdWidth != w {
		m.md = newMarkdown(w - 4)
		m.mdWidth = w
	}
}

func (m *Model) afterInput() {
	lines := strings.Count(m.input.Value(), "\n") + 1
	m.input.SetHeight(min(max(1, lines), 12))
	m.updateSuggestions()
}

func (m *Model) handleKey(k tea.KeyMsg) (tea.Cmd, bool) {
	if m.handleScrollKey(k.String()) {
		return nil, true
	}
	if m.pick != nil {
		return m.handlePickKey(k), true
	}
	if m.perm != nil && !m.permFeedback {
		return m.handlePermKey(k), true
	}
	if k.Paste {
		if p := m.pastedImagePath(string(k.Runes)); p != "" {
			m.attachImage(p)
			return nil, true
		}
	}
	switch k.String() {
	case "ctrl+v":
		if m.pasteImage() {
			return nil, true
		}
		return nil, false
	case "backspace":
		if m.input.Value() == "" && len(m.s.PendingImages) > 0 {
			m.s.PendingImages = m.s.PendingImages[:len(m.s.PendingImages)-1]
			return nil, true
		}
	case "ctrl+t":
		on := !m.sideOn()
		m.side = &on
		m.resize()
		return nil, true
	case "ctrl+c":
		if m.permFeedback {
			m.permFeedback = false
			m.replyPerm(agent.PermDeny, "")
			m.input.Reset()
			return nil, true
		}
		if m.running {
			m.interrupt()
			return nil, true
		}
		if m.input.Value() != "" {
			m.input.Reset()
			m.afterInput()
			return nil, true
		}
		if time.Since(m.lastCtrlC) < 1500*time.Millisecond {
			return m.quit(), true
		}
		m.lastCtrlC = time.Now()
		m.hint = "Press Ctrl+C again to exit"
		return tea.Tick(1500*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} }), true
	case "ctrl+d":
		if m.input.Value() == "" {
			return m.quit(), true
		}
	case "esc":
		if len(m.sugs) > 0 {
			m.sugs = nil
			return nil, true
		}
		if m.running {
			m.interrupt()
			return nil, true
		}
		m.follow = true
		// Esc twice on an empty prompt: rewind.
		if m.input.Value() == "" && time.Since(m.lastEsc) < 700*time.Millisecond {
			m.lastEsc = time.Time{}
			return m.openRewind(), true
		}
		m.lastEsc = time.Now()
		return nil, true
	case "shift+tab":
		modes := []string{"ask", "auto-edit", "plan"}
		next := "ask"
		for i, md := range modes {
			if md == m.s.Mode {
				next = modes[(i+1)%len(modes)]
			}
		}
		m.s.Mode = next
		return nil, true
	case "ctrl+l":
		m.follow = true
		return tea.ClearScreen, true
	case "tab":
		if len(m.sugs) > 0 {
			m.input.SetValue(m.sugs[m.sugSel].fill)
			m.input.CursorEnd()
			m.afterInput()
			return nil, true
		}
		return nil, true
	case "up":
		if len(m.sugs) > 0 {
			m.sugSel = (m.sugSel - 1 + len(m.sugs)) % len(m.sugs)
			return nil, true
		}
		if m.input.Line() == 0 && m.histIdx > 0 {
			if m.histIdx == len(m.history) {
				m.draft = m.input.Value()
			}
			m.histIdx--
			m.input.SetValue(m.history[m.histIdx])
			m.afterInput()
			return nil, true
		}
	case "down":
		if len(m.sugs) > 0 {
			m.sugSel = (m.sugSel + 1) % len(m.sugs)
			return nil, true
		}
		if m.input.Line() == m.input.LineCount()-1 && m.histIdx < len(m.history) {
			m.histIdx++
			if m.histIdx == len(m.history) {
				m.input.SetValue(m.draft)
			} else {
				m.input.SetValue(m.history[m.histIdx])
			}
			m.afterInput()
			return nil, true
		}
	case "enter":
		val := m.input.Value()
		if len(m.sugs) > 0 && strings.TrimSpace(val) != strings.TrimSpace(m.sugs[m.sugSel].fill) {
			sel := m.sugs[m.sugSel]
			m.input.SetValue(sel.fill)
			m.input.CursorEnd()
			m.afterInput()
			if !sel.run {
				return nil, true
			}
			val = sel.fill
		}
		// Trailing backslash continues the line.
		if strings.HasSuffix(val, "\\") {
			m.input.SetValue(strings.TrimSuffix(val, "\\") + "\n")
			m.afterInput()
			return nil, true
		}
		text := strings.TrimSpace(val)
		m.input.Reset()
		m.afterInput()
		if m.permFeedback {
			m.permFeedback = false
			m.replyPerm(agent.PermDeny, text)
			return nil, true
		}
		if text == "" {
			return nil, true
		}
		m.addHistory(text)
		m.follow = true
		return m.submit(text), true
	}
	return nil, false
}

func (m *Model) handlePermKey(k tea.KeyMsg) tea.Cmd {
	switch k.String() {
	case "up", "k", "shift+tab":
		m.permSel = (m.permSel + 2) % 3
	case "down", "j", "tab":
		m.permSel = (m.permSel + 1) % 3
	case "1", "y":
		m.replyPerm(agent.PermAllow, "")
	case "2", "a":
		m.replyPerm(agent.PermAllowAlways, "")
	case "3", "n":
		m.permSel = 2
		m.permFeedback = true
		m.input.Placeholder = "Tell cairn what to do instead (enter to send, empty to just deny)"
	case "esc", "ctrl+c":
		// Deny and stop the whole turn; option 3 denies but continues.
		m.replyPerm(agent.PermDeny, "")
		m.interrupt()
	case "enter":
		switch m.permSel {
		case 0:
			m.replyPerm(agent.PermAllow, "")
		case 1:
			m.replyPerm(agent.PermAllowAlways, "")
		default:
			m.permFeedback = true
			m.input.Placeholder = "Tell cairn what to do instead (enter to send, empty to just deny)"
		}
	}
	return nil
}

func (m *Model) replyPerm(d agent.PermDecision, feedback string) {
	if m.perm == nil {
		return
	}
	m.perm.Reply <- agent.PermReply{Decision: d, Feedback: feedback}
	m.perm = nil
	m.permSel = 0
	m.input.Placeholder = "Ask anything · / commands · @file to attach · ! shell"
	// Parallel agents can ask at the same time: show the next request.
	if len(m.permQueue) > 0 {
		m.perm, m.permQueue = m.permQueue[0], m.permQueue[1:]
	}
}

func (m *Model) interrupt() {
	if m.cancel != nil {
		m.cancel()
	}
	for _, p := range m.permQueue {
		p.Reply <- agent.PermReply{Decision: agent.PermDeny}
	}
	m.permQueue = nil
	if m.perm != nil {
		m.replyPerm(agent.PermDeny, "")
	}
	m.queue = nil
}

func (m *Model) quit() tea.Cmd {
	if m.cancel != nil {
		m.cancel()
	}
	_ = m.s.Save()
	cost, base, u := m.s.Totals()
	summary := ""
	if u.InputTokens+u.OutputTokens > 0 {
		summary = sDim.Render(fmt.Sprintf("  session %s · %s tokens · %s", m.s.ID, fmtTokens(u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheWriteTokens), fmtCost(cost)))
		if base > cost && cost > 0 {
			summary += sGreen.Render(fmt.Sprintf(" · saved %s vs all-strong", fmtCost(base-cost)))
		}
		summary += "\n" + sDim.Render("  resume with: cairn -c")
	}
	if summary != "" && !m.fullscreen {
		return tea.Sequence(tea.Println(summary), tea.Quit)
	}
	m.ExitSummary = summary
	return tea.Quit
}

func (m *Model) addHistory(t string) {
	if len(m.history) == 0 || m.history[len(m.history)-1] != t {
		m.history = append(m.history, t)
		appendHistory(t)
	}
	m.histIdx = len(m.history)
	m.draft = ""
}

// submit handles a line of input.
func (m *Model) submit(text string) tea.Cmd {
	switch {
	case strings.HasPrefix(text, "/"):
		return m.runCommand(text)
	case strings.HasPrefix(text, "!"):
		cmdline := strings.TrimSpace(text[1:])
		m.print(sYellow.Render("! ") + cmdline)
		m.busyLabel = "running " + cmdline
		cwd := m.s.Cwd
		return func() tea.Msg {
			c := exec.Command("bash", "-c", cmdline)
			c.Dir = cwd
			b, err := c.CombinedOutput()
			out := string(b)
			if err != nil {
				out += "\n[" + err.Error() + "]"
			}
			return shellDoneMsg{cmd: cmdline, out: out}
		}
	}
	if m.running {
		m.queue = append(m.queue, text)
		return nil
	}
	return m.startTurn(text, text)
}

var mentionRE = regexp.MustCompile(`(^|\s)@([\w./~-]+[\w/])`)

// expandMentions attaches @file contents to the prompt.
func (m *Model) expandMentions(text string) string {
	var attach []string
	for _, mm := range mentionRE.FindAllStringSubmatch(text, -1) {
		p := mm[2]
		abs := m.s.Env.Abs(p)
		st, err := os.Stat(abs)
		if err != nil {
			continue
		}
		if st.IsDir() {
			ents, _ := os.ReadDir(abs)
			var names []string
			for _, e := range ents {
				n := e.Name()
				if e.IsDir() {
					n += "/"
				}
				names = append(names, n)
			}
			attach = append(attach, fmt.Sprintf("<directory path=%q>\n%s\n</directory>", p, strings.Join(names, "\n")))
			continue
		}
		if imageExt[strings.ToLower(filepath.Ext(abs))] {
			m.attachImage(abs)
			continue
		}
		if st.Size() > 256*1024 {
			continue
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		attach = append(attach, fmt.Sprintf("<file path=%q>\n%s\n</file>", p, string(b)))
	}
	if len(attach) == 0 {
		return text
	}
	return text + "\n\n" + strings.Join(attach, "\n\n")
}

func (m *Model) startTurn(display, prompt string) tea.Cmd {
	if m.fullscreen {
		for _, o := range m.out {
			m.appendBlock(o)
		}
		m.out = nil
	}
	m.cpBlocks = append(m.cpBlocks, len(m.blocks))
	if n := len(m.s.PendingImages); n > 0 {
		display += sFaint.Render(fmt.Sprintf("  [%d image(s)]", n))
	}
	m.print("\n" + m.renderUser(display))
	prompt = m.expandMentions(prompt)
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.running = true
	m.turnStart = time.Now()
	m.textStarted = false
	m.thinking, m.thinkingOn = "", false
	m.dec = nil
	go m.s.RunTurn(ctx, prompt, m.emit)
	return m.spin.Tick
}

func (m *Model) renderUser(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		prefix := "  "
		if i == 0 {
			prefix = sAccent.Bold(true).Render("› ")
		}
		lines[i] = prefix + l
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color("#E6EDF3")).Render(strings.Join(lines, "\n"))
}

// --- event handling ---

func (m *Model) handleEvent(e agent.Event) tea.Cmd {
	switch e.Kind {
	case agent.EvTurnStart:
		m.dec = e.Decision
		d := e.Decision
		line := "  " + tierStyle(d.Tier).Render(d.Tier.String()) + sDim.Render(" · "+d.Model.ID)
		if d.Reason != "" {
			line += sFaint.Render(" · " + d.Reason)
		}
		m.print(line)
	case agent.EvModelCall:
		if e.Agent == "" {
			m.thinking = ""
		}
	case agent.EvThinking:
		if e.Agent == "" {
			m.thinkingOn = true
			m.thinking += e.Text
			if len(m.thinking) > 400 {
				m.thinking = m.thinking[len(m.thinking)-400:]
			}
		}
	case agent.EvText:
		if e.Agent == "" {
			m.thinkingOn = false
			m.live.WriteString(e.Text)
			m.flushLive(false)
		}
	case agent.EvExternal:
		if e.Agent == "" {
			m.flushLive(true)
			line := "  " + sBold.Render(e.Label)
			if e.Text != "" {
				line += sDim.Render("  " + e.Text)
			}
			m.print(line)
			m.textStarted = false
		}
	case agent.EvToolStart:
		if e.Agent == "" {
			m.flushLive(true)
			m.textStarted = false
			m.thinkingOn = false
			m.active = append(m.active, &activeTool{id: e.ToolID, label: e.Label, start: time.Now()})
		}
	case agent.EvSubagent:
		for _, t := range m.active {
			if t.id == e.ParentID && t.parallel {
				t.sub = append(t.sub, e.Text)
				if len(t.sub) > 6 {
					t.sub = t.sub[len(t.sub)-6:]
				}
				continue
			}
			if t.id == e.ParentID {
				if t.model == "" && len(t.sub) == 0 && strings.Contains(e.Text, "/") && !strings.Contains(e.Text, "(") {
					t.model = e.Text
				} else {
					t.sub = append(t.sub, e.Text)
					if len(t.sub) > 3 {
						t.sub = t.sub[len(t.sub)-3:]
					}
				}
			}
		}
	case agent.EvToolEnd:
		if e.Agent == "" {
			var at *activeTool
			for i, t := range m.active {
				if t.id == e.ToolID {
					at = t
					m.active = append(m.active[:i], m.active[i+1:]...)
					break
				}
			}
			m.print(m.renderTool(e, at))
		}
	case agent.EvHook:
		if e.Text != "" {
			m.print(sYellow.Render("  hook failed ") + sDim.Render(e.Label) + "\n" + sFaint.Render(indentTail("     "+clipLines(e.Text, 8), "     ")))
		} else {
			m.print(sFaint.Render("  hook ok: " + e.Label))
		}
	case agent.EvTodos:
		m.todos = e.Todos
	case agent.EvPermission:
		m.flushLive(true)
		if m.perm != nil {
			m.permQueue = append(m.permQueue, e.Perm)
		} else {
			m.perm = e.Perm
			m.permSel = 0
		}
	case agent.EvNotice:
		prefix := ""
		if e.Agent != "" {
			prefix = e.Agent + ": "
		}
		m.print(sYellow.Render("  " + prefix + e.Text))
	case agent.EvTurnEnd:
		m.flushLive(true)
		m.running = false
		m.active = nil
		m.thinkingOn = false
		if m.perm != nil {
			m.perm = nil
		}
		if e.Err != nil {
			if errors.Is(e.Err, context.Canceled) {
				m.print(sYellow.Render("  Interrupted") + sDim.Render(" · what should cairn do instead?"))
			} else {
				m.print(sRed.Render("  error: " + e.Err.Error()))
			}
		}
		if t := e.Turn; t != nil && t.Usage.InputTokens+t.Usage.OutputTokens+t.Usage.CacheReadTokens > 0 {
			parts := []string{fmtDuration(t.Duration)}
			parts = append(parts, fmtTokens(t.Usage.InputTokens+t.Usage.CacheReadTokens+t.Usage.CacheWriteTokens)+" in", fmtTokens(t.Usage.OutputTokens)+" out")
			if t.Usage.CacheReadTokens > 0 {
				total := t.Usage.InputTokens + t.Usage.CacheReadTokens + t.Usage.CacheWriteTokens
				parts = append(parts, fmt.Sprintf("%d%% cached", t.Usage.CacheReadTokens*100/max(1, total)))
			}
			if t.Cost > 0 {
				parts = append(parts, fmtCost(t.Cost))
			}
			m.print(sFaint.Render("  " + strings.Join(parts, " · ")))
		}
		m.cancel = nil
		if len(m.queue) > 0 {
			next := m.queue[0]
			m.queue = m.queue[1:]
			return m.startTurn(next, next)
		}
	}
	return nil
}

var fenceRE = regexp.MustCompile("(?m)^\\s*(```|~~~)")

// flushLive moves completed markdown paragraphs from the live buffer to
// scrollback. Unless all is set, it only cuts at blank lines outside code
// fences so rendering stays correct.
func (m *Model) flushLive(all bool) {
	s := m.live.String()
	if s == "" {
		return
	}
	cut := len(s)
	if !all {
		cut = -1
		inFence := false
		pos := 0
		for _, line := range strings.SplitAfter(s, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				inFence = !inFence
			}
			pos += len(line)
			if !inFence && trimmed == "" && strings.HasSuffix(line, "\n") && pos < len(s) {
				cut = pos
			}
		}
		if cut <= 0 {
			return
		}
	}
	chunk, rest := s[:cut], s[cut:]
	m.live.Reset()
	m.live.WriteString(rest)
	if strings.TrimSpace(chunk) == "" {
		return
	}
	m.print(m.renderMarkdown(chunk))
}

func (m *Model) renderMarkdown(md string) string {
	out := strings.TrimSpace(md)
	if m.md != nil {
		if r, err := m.md.Render(md); err == nil {
			out = strings.Trim(r, "\n")
		}
	}
	lines := strings.Split(out, "\n")
	// drop leading blank lines glamour adds
	for len(lines) > 0 && strings.TrimSpace(stripANSI(lines[0])) == "" {
		lines = lines[1:]
	}
	for i := range lines {
		if i == 0 && !m.textStarted {
			lines[i] = "  " + lines[i]
		} else {
			lines[i] = "  " + lines[i]
		}
	}
	// Each flushed chunk is whole paragraphs; keep a blank line between them.
	if !m.textStarted {
		m.textStarted = true
	}
	return "\n" + strings.Join(lines, "\n")
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

func (m *Model) renderTool(e agent.Event, at *activeTool) string {
	r := e.Result
	nameStyle := sBold
	if r.IsError {
		nameStyle = sRed.Bold(true)
	}
	name, args := e.Label, ""
	if i := strings.Index(e.Label, "("); i > 0 && strings.HasSuffix(e.Label, ")") {
		name, args = e.Label[:i], e.Label[i+1:len(e.Label)-1]
	}
	head := "  " + nameStyle.Render(name)
	if args != "" {
		head += sDim.Render("(") + args + sDim.Render(")")
	}
	if at != nil && at.model != "" {
		head += sFaint.Render("  " + at.model)
	}
	var b strings.Builder
	b.WriteString("\n" + head + "\n")
	res := r.Display
	style := sDim
	if r.IsError {
		style = sRed
	}
	if name == "Todos" && len(m.todos) > 0 {
		b.WriteString(sFaint.Render("  │  ") + renderTodos(m.todos, "     "))
		return b.String()
	}
	b.WriteString(sFaint.Render("  │  ") + style.Render(res))
	if r.Diff != "" && !r.IsError {
		b.WriteString("\n" + renderDiff(r.Diff, 18, m.mdWidth+4))
	}
	if r.IsError && name == "Bash" && r.Content != "" {
		b.WriteString("\n" + sFaint.Render(indentTail(clipLines(lastLines(r.Content, 8), 8), "     ")))
	}
	return b.String()
}

func renderTodos(todos []tools.Todo, indent string) string {
	var lines []string
	for i, t := range todos {
		var l string
		switch t.Status {
		case "completed":
			l = sGreen.Render("[x] ") + sFaint.Strikethrough(true).Render(t.Content)
		case "in_progress":
			l = sAccent.Render("[>] ") + sBold.Render(t.Content)
		default:
			l = sDim.Render("[ ] " + t.Content)
		}
		if i > 0 {
			l = indent + l
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, "\n")
}

func renderDiff(d string, maxLines, width int) string {
	lines := strings.Split(d, "\n")
	var out []string
	shown := 0
	for _, l := range lines {
		if shown >= maxLines {
			out = append(out, sFaint.Render(fmt.Sprintf("     … %d more lines", len(lines)-shown)))
			break
		}
		w := max(20, width-6)
		if len([]rune(l)) > w {
			l = string([]rune(l)[:w-1]) + "…"
		}
		switch {
		case strings.HasPrefix(l, "+"):
			out = append(out, "     "+sDiffAdd.Render(l))
		case strings.HasPrefix(l, "-"):
			out = append(out, "     "+sDiffDel.Render(l))
		case strings.HasPrefix(l, "@@"):
			out = append(out, "     "+sBlue.Render(l))
		default:
			out = append(out, "     "+sFaint.Render(l))
		}
		shown++
	}
	return strings.Join(out, "\n")
}

// --- view ---

func (m *Model) View() string {
	if m.fullscreen {
		return m.fullView()
	}
	w := max(20, m.width)
	return m.liveSection(w) + m.bottomSection(w)
}

// liveSection renders in-progress output: streaming text, running tools and
// the working indicator.
func (m *Model) liveSection(w int) string {
	var b strings.Builder
	if s := m.live.String(); s != "" {
		prefix := "  "
		if !m.textStarted {
			prefix = "  "
		}
		wrapped := lipgloss.NewStyle().Width(w - 2).Render(strings.TrimRight(s, "\n"))
		lines := strings.Split(wrapped, "\n")
		if h := m.height - 8; !m.fullscreen && h > 3 && len(lines) > h {
			lines = lines[len(lines)-h:]
			prefix = "  "
		}
		for i, l := range lines {
			if i == 0 {
				b.WriteString(prefix + l + "\n")
			} else {
				b.WriteString("  " + l + "\n")
			}
		}
	}

	for _, t := range m.active {
		el := time.Since(t.start)
		line := m.spin.View() + " " + sBold.Render(t.label)
		if el > 2*time.Second {
			line += sFaint.Render("  " + fmtDuration(el))
		}
		if t.model != "" {
			line += sFaint.Render("  " + t.model)
		}
		b.WriteString(line + "\n")
		for _, s := range t.sub {
			b.WriteString(sFaint.Render("  │  "+truncate(s, w-8)) + "\n")
		}
	}

	if m.running && m.perm == nil {
		label := "Working"
		if m.thinkingOn {
			label = "Thinking"
		}
		status := m.spin.View() + " " + sAccent.Render(label+"…")
		extra := []string{fmtDuration(time.Since(m.turnStart))}
		if m.dec != nil {
			extra = append(extra, m.dec.Model.Model)
		}
		extra = append(extra, "esc to interrupt")
		status += sFaint.Render(" (" + strings.Join(extra, " · ") + ")")
		if m.thinkingOn && m.thinking != "" {
			t := strings.TrimSpace(m.thinking)
			if i := strings.LastIndex(t, "\n"); i >= 0 {
				t = t[i+1:]
			}
			status += "\n  " + sItalic.Render(truncate(t, w-6))
		}
		if len(m.todos) > 0 && hasOpenTodos(m.todos) && !(m.fullscreen && m.sideOn()) {
			status += "\n  " + sFaint.Render("│  ") + renderTodos(m.todos, "     ")
		}
		b.WriteString(status + "\n")
	} else if m.busyLabel != "" {
		b.WriteString(m.spin.View() + " " + sAccent.Render(truncate(m.busyLabel, w-4)) + "\n")
	}
	return b.String()
}

// bottomSection renders what stays pinned below the transcript: queued
// prompts, suggestions (above the box), the input or permission box, and
// the status bar.
func (m *Model) bottomSection(w int) string {
	var b strings.Builder
	if len(m.queue) > 0 {
		for _, q := range m.queue {
			b.WriteString(sFaint.Render("  queued: "+truncate(q, w-16)) + "\n")
		}
	}
	if len(m.sugs) > 0 && (m.perm == nil || m.permFeedback) {
		b.WriteString(m.suggestionBox(w) + "\n")
	}

	b.WriteString(m.imageChips(w))
	if m.pick != nil {
		b.WriteString(m.renderPicker(w))
	} else if m.perm != nil && !m.permFeedback {
		b.WriteString(m.renderPerm(w))
	} else {
		border := cFaint
		if m.permFeedback {
			border = cYellow
		} else if m.input.Value() != "" || len(m.sugs) > 0 {
			border = cStone
		}
		box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(border).Width(w - 2)
		prompt := sAccent.Render("› ")
		if m.permFeedback {
			prompt = sYellow.Render("› ")
		}
		in := m.input.View()
		inLines := strings.Split(in, "\n")
		for i := range inLines {
			if i == 0 {
				inLines[i] = prompt + inLines[i]
			} else {
				inLines[i] = "  " + inLines[i]
			}
		}
		b.WriteString(box.Render(strings.Join(inLines, "\n")) + "\n")
	}
	b.WriteString(m.statusBar(w))
	return b.String()
}

// suggestionBox is the command / completion popup shown above the input.
func (m *Model) suggestionBox(w int) string {
	labelW := 12
	for _, s := range m.sugs {
		labelW = max(labelW, lipgloss.Width(s.label)+2)
	}
	labelW = min(labelW, w/2)
	var lines []string
	for i, s := range m.sugs {
		label := lipgloss.NewStyle().Width(labelW).Render(ansi.Truncate(s.label, labelW-1, "…"))
		desc := ansi.Truncate(s.desc, max(4, w-labelW-10), "…")
		if i == m.sugSel {
			lines = append(lines, sAccent.Bold(true).Render("> "+label)+sDim.Render(desc))
		} else {
			lines = append(lines, "  "+sDim.Render(label)+sFaint.Render(desc))
		}
	}
	lines = append(lines, sFaint.Render("  up/down select · tab complete · enter run · esc close"))
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cStone).Padding(0, 1).Width(w - 2).Render(strings.Join(lines, "\n"))
}

func hasOpenTodos(t []tools.Todo) bool {
	for _, x := range t {
		if x.Status != "completed" {
			return true
		}
	}
	return false
}

func (m *Model) renderPerm(w int) string {
	p := m.perm
	title := "Run command?"
	switch p.Kind {
	case tools.KindEdit:
		title = "Edit file?"
	case tools.KindNetwork:
		title = "Fetch URL?"
	}
	if p.Agent != "" {
		title += sDim.Render("  (agent: " + p.Agent + ")")
	}
	if n := len(m.permQueue); n > 0 {
		title += sFaint.Render(fmt.Sprintf("  · %d more waiting", n))
	}
	always := "Yes, and don't ask again this session"
	switch p.Kind {
	case tools.KindExec:
		if p.Prefix != "" {
			always = fmt.Sprintf("Yes, and don't ask again for `%s` commands", p.Prefix)
		}
	case tools.KindEdit:
		always = "Yes, allow all edits this session"
	case tools.KindNetwork:
		always = "Yes, allow all fetches this session"
	}
	opts := []string{"Yes", always, "No, and tell cairn what to do differently"}
	var b strings.Builder
	b.WriteString(sYellow.Bold(true).Render(title) + "\n\n")
	detail := p.Detail
	if detail == "" {
		detail = p.Label
	}
	b.WriteString("  " + lipgloss.NewStyle().Foreground(lipgloss.Color("#E6EDF3")).Width(w-8).Render(clipLines(detail, 12)) + "\n\n")
	if p.Preview != "" {
		maxLines := 14
		if m.height > 0 {
			maxLines = max(4, min(30, m.height-16))
		}
		b.WriteString(strings.ReplaceAll(renderDiff(p.Preview, maxLines, w-6), "\n     ", "\n  ")[3:] + "\n\n")
	}
	for i, o := range opts {
		if i == m.permSel {
			b.WriteString(sAccent.Render(fmt.Sprintf("› %d. %s", i+1, o)) + "\n")
		} else {
			b.WriteString(sDim.Render(fmt.Sprintf("  %d. %s", i+1, o)) + "\n")
		}
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cYellow).Padding(0, 1).Width(w - 2)
	return box.Render(strings.TrimRight(b.String(), "\n")) + "\n"
}

func (m *Model) statusBar(w int) string {
	var left string
	switch m.s.Mode {
	case "auto-edit":
		left = sGreen.Render("accept edits")
	case "plan":
		left = sBlue.Render("plan mode")
	case "yolo":
		left = sRed.Render("allow all")
	default:
		left = sDim.Render("ask before edits")
	}
	left += sFaint.Render(" (shift+tab)")
	if m.hint != "" {
		left = sYellow.Render(m.hint)
		if time.Since(m.lastCtrlC) > 1500*time.Millisecond {
			m.hint = ""
		}
	}

	var parts []string
	if pin := m.s.LivePin(); pin != "" {
		parts = append(parts, sYellow.Render("pinned: "+pin))
	} else if m.dec != nil {
		parts = append(parts, tierStyle(m.dec.Tier).Render(m.dec.Model.Model))
	} else {
		parts = append(parts, sDim.Render("auto-routing"))
	}
	if w := m.s.LiveWriter(); w != "" {
		parts = append(parts, sDim.Render("writer: "+w))
	}
	cost, base, u := m.s.Totals()
	if tok := u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens; tok > 0 {
		parts = append(parts, sDim.Render(fmtTokens(tok)+" tok"))
	}
	if cost > 0 {
		parts = append(parts, sDim.Render(fmtCost(cost)))
	}
	if base > cost*1.05 && cost > 0 {
		parts = append(parts, sGreen.Render(fmt.Sprintf("saved %.0f%%", (base-cost)/base*100)))
	}
	if b := m.s.Budget; b > 0 {
		st := sDim
		if cost >= 0.8*b {
			st = sYellow
		}
		parts = append(parts, st.Render(fmt.Sprintf("cap %.0f%%", cost/b*100)))
	}
	right := strings.Join(parts, sFaint.Render(" · "))
	gap := w - lipgloss.Width(left) - lipgloss.Width(right) - 2
	if gap < 1 {
		return " " + right
	}
	return " " + left + strings.Repeat(" ", gap) + right
}

// banner is the first thing in the transcript. The header already shows the
// name, folder and branch and the side panel shows routing, so the full-screen
// banner only adds what they don't: providers, agents and a hint.
func (m *Model) banner() string {
	var b strings.Builder
	b.WriteString("\n")
	if !m.fullscreen {
		b.WriteString(" " + sAccent.Bold(true).Render("cairn") + sFaint.Render("  v"+Version+"  "+shortPath(m.s.Cwd)) + "\n\n")
	}
	var provs []string
	for _, st := range m.s.Reg.Status {
		provs = append(provs, st.Name+sFaint.Render(" ("+st.Kind+")"))
	}
	if len(provs) == 0 {
		b.WriteString(sDim.Render("   providers ") + sRed.Render("none found") + "\n")
		b.WriteString(sYellow.Render("   Set ANTHROPIC_API_KEY / OPENAI_API_KEY / GEMINI_API_KEY / OPENROUTER_API_KEY,") + "\n")
		b.WriteString(sYellow.Render("   run `ant auth login`, start Ollama, or install an AI CLI (claude, codex, gemini)") + "\n")
	} else {
		b.WriteString(sDim.Render("   providers ") + strings.Join(provs, sFaint.Render(", ")) + "\n")
		if !m.fullscreen {
			b.WriteString(sDim.Render("   routing   ") + m.routingLine() + "\n")
		}
	}
	if n := len(m.s.Defs); n > 0 {
		b.WriteString(sDim.Render("   agents    ") + fmt.Sprintf("%d available", n) + sFaint.Render("  (/agents)") + "\n")
	}
	if m.s.Reg.HasPremium() && !m.s.Cfg.Routing.Premium {
		b.WriteString(sDim.Render("   premium   ") + "usage-billed models available" + sFaint.Render("  (/premium on)") + "\n")
	}
	if m.resumed {
		b.WriteString(sDim.Render("   resumed   ") + fmt.Sprintf("%s (%d messages)", m.s.Title, len(m.s.Messages)) + "\n")
	}
	b.WriteString("\n" + sFaint.Render("   /help for commands · @file to attach · !cmd runs shell · esc interrupts") + "\n")
	return b.String()
}

func (m *Model) routingLine() string {
	if m.s.Pin != "" {
		return sYellow.Render("pinned to " + m.s.Pin)
	}
	tbl := m.s.Router.Table()
	var parts []string
	for _, tier := range sortedTiers() {
		if mi, ok := tbl[tier]; ok {
			parts = append(parts, tierStyle(tier).Render(tier.String()+" "+mi.Model))
		}
	}
	return strings.Join(parts, sFaint.Render("  "))
}

// --- helpers ---

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if n < 2 {
		n = 2
	}
	if lipgloss.Width(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) > n-1 {
		r = r[:n-1]
	}
	return string(r) + "…"
}

func clipLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… (%d more lines)", len(lines)-n)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-n:], "\n")
}

func clipString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func indentTail(s, indent string) string {
	return strings.ReplaceAll(s, "\n", "\n"+indent)
}

func fmtTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%d", n)
}

func fmtCost(c float64) string {
	switch {
	case c == 0:
		return "$0"
	case c < 0.0001:
		return "<$0.0001"
	case c < 0.01:
		return fmt.Sprintf("$%.4f", c)
	case c < 1:
		return fmt.Sprintf("$%.3f", c)
	}
	return fmt.Sprintf("$%.2f", c)
}

func fmtDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func historyPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cairn", "history")
}

func loadHistory() []string {
	b, err := os.ReadFile(historyPath())
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\x00\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > 500 {
		out = out[len(out)-500:]
	}
	return out
}

func appendHistory(s string) {
	p := historyPath()
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(s + "\x00\n")
}
