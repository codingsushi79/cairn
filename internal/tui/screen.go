package tui

// Full-screen layout: a header row, the transcript (scrollable, with live
// output at its tail), an optional side panel, and the input area pinned to
// the bottom.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/tools"
)

const sideW = 34

// appendBlock adds finished output to the transcript.
func (m *Model) appendBlock(s string) {
	m.blocks = append(m.blocks, s)
	if m.wrapW > 0 {
		m.wrapped = append(m.wrapped, wrapLines(s, m.wrapW)...)
	}
}

func wrapLines(s string, w int) []string {
	return strings.Split(ansi.Hardwrap(s, w, true), "\n")
}

// transcript returns the wrapped transcript lines for width w, rebuilding
// the cache when the width changes.
func (m *Model) transcript(w int) []string {
	if w != m.wrapW {
		m.wrapW = w
		m.wrapped = m.wrapped[:0]
		for _, b := range m.blocks {
			m.wrapped = append(m.wrapped, wrapLines(b, w)...)
		}
	}
	return m.wrapped
}

func (m *Model) sideOn() bool {
	if m.side != nil {
		return *m.side && m.width >= 90
	}
	return m.width >= 130
}

func (m *Model) mainWidth() int {
	if m.sideOn() {
		return m.width - sideW - 1
	}
	return m.width
}

// scrollBy moves the view n lines (negative = up).
func (m *Model) scrollBy(n int) {
	maxTop := max(0, m.total-m.bodyH)
	top := m.top
	if m.follow {
		top = maxTop
	}
	top += n
	if top >= maxTop {
		m.follow, m.top = true, 0
		return
	}
	m.follow, m.top = false, max(0, top)
}

func (m *Model) handleScrollKey(k string) bool {
	if !m.fullscreen {
		return false
	}
	page := max(1, m.bodyH-2)
	switch k {
	case "pgup", "ctrl+b":
		m.scrollBy(-page)
	case "pgdown", "ctrl+f":
		m.scrollBy(page)
	case "shift+up", "ctrl+y":
		m.scrollBy(-3)
	case "shift+down", "ctrl+e":
		m.scrollBy(3)
	case "ctrl+home":
		m.follow, m.top = false, 0
	case "ctrl+end":
		m.follow = true
	default:
		return false
	}
	return true
}

func (m *Model) handleMouse(msg tea.MouseMsg) {
	if msg.Action != tea.MouseActionPress {
		return
	}
	switch msg.Button {
	case tea.MouseButtonWheelUp:
		m.scrollBy(-3)
	case tea.MouseButtonWheelDown:
		m.scrollBy(3)
	}
}

func (m *Model) fullView() string {
	if m.width < 20 || m.height < 8 {
		return "window too small"
	}
	w := m.mainWidth()
	bottom := m.bottomSection(m.width)
	bh := lipgloss.Height(bottom)
	m.bodyH = max(1, m.height-1-bh)

	lines := append([]string{}, m.transcript(w)...)
	if live := m.liveSection(w); live != "" {
		lines = append(lines, "")
		lines = append(lines, strings.Split(strings.TrimRight(live, "\n"), "\n")...)
	}
	m.total = len(lines)
	start := max(0, m.total-m.bodyH)
	if !m.follow {
		start = min(m.top, start)
	}
	end := min(m.total, start+m.bodyH)
	view := make([]string, 0, m.bodyH)
	for _, l := range lines[start:end] {
		view = append(view, ansi.Truncate(l, w, ""))
	}
	if below := m.total - end; below > 0 && len(view) > 0 {
		view[len(view)-1] = m.scrollHint(below, w)
	}
	for len(view) < m.bodyH {
		view = append(view, "")
	}
	body := strings.Join(view, "\n")
	if m.sideOn() {
		sep := sFaint.Render(strings.TrimRight(strings.Repeat("│\n", m.bodyH), "\n"))
		body = lipgloss.JoinHorizontal(lipgloss.Top, lipgloss.NewStyle().Width(w).Height(m.bodyH).Render(body), sep, m.sidePanel(m.bodyH))
	}
	return m.header() + "\n" + body + "\n" + bottom
}

func (m *Model) scrollHint(below, w int) string {
	s := fmt.Sprintf(" ↓ %d more lines · pgdn or scroll · ctrl+end to follow ", below)
	pad := max(0, (w-lipgloss.Width(s))/2)
	return strings.Repeat(" ", pad) + lipgloss.NewStyle().Foreground(cBg).Background(cAccent).Render(s)
}

func (m *Model) header() string {
	logo := gradient("◆ cairn", [3]int{0xC9, 0xD9, 0x6B}, [3]int{0x7D, 0xD3, 0xFC})
	left := " " + logo + " " + sFaint.Render(shortPath(m.s.Cwd))
	if b := gitBranch(m.s.Cwd); b != "" {
		left += sDim.Render("  ⎇ " + b)
	}
	title := m.s.Title
	if title == "" {
		title = "new session"
	}
	right := sFaint.Render(ansi.Truncate(title, max(10, m.width/3), "…"))
	if !m.follow {
		right = sYellow.Render("scrolled ↑ ") + right
	}
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right) - 1
	if gap < 1 {
		return ansi.Truncate(left, m.width, "")
	}
	return left + strings.Repeat(" ", gap) + right
}

func shortPath(p string) string {
	if home, _ := os.UserHomeDir(); home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

func gitBranch(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		b, err := os.ReadFile(filepath.Join(d, ".git", "HEAD"))
		if err == nil {
			s := strings.TrimSpace(string(b))
			if r, ok := strings.CutPrefix(s, "ref: refs/heads/"); ok {
				return r
			}
			if len(s) > 7 {
				return s[:7]
			}
			return s
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

// sidePanel shows session state: routing, spend, running agents, todos
// and changed files.
func (m *Model) sidePanel(h int) string {
	iw := sideW - 2
	var b strings.Builder
	section := func(title string) {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(sDim.Bold(true).Render(strings.ToUpper(title)) + "\n")
	}
	row := func(l, r string) {
		gap := iw - lipgloss.Width(l) - lipgloss.Width(r)
		if gap < 1 {
			b.WriteString(ansi.Truncate(l+" "+r, iw, "…") + "\n")
			return
		}
		b.WriteString(l + strings.Repeat(" ", gap) + r + "\n")
	}

	section("Routing")
	if m.s.Pin != "" {
		b.WriteString(sYellow.Render(ansi.Truncate("pinned "+m.s.Pin, iw, "…")) + "\n")
	}
	tbl := m.s.Router.Table()
	for _, t := range sortedTiers() {
		if mi, ok := tbl[t]; ok {
			name := mi.Model
			if m.dec != nil && m.dec.Model.ID == mi.ID {
				name = "▸ " + name
			}
			row(tierStyle(t).Render(t.String()), sDim.Render(ansi.Truncate(name, iw-12, "…")))
		}
	}

	cost, base, u := m.s.Totals()
	section("Usage")
	row(sDim.Render("tokens"), fmtTokens(u.InputTokens+u.OutputTokens+u.CacheReadTokens+u.CacheWriteTokens))
	row(sDim.Render("cost"), fmtCost(cost))
	if base > cost*1.05 && cost > 0 {
		row(sDim.Render("all-strong would be"), fmtCost(base))
		row(sDim.Render("saved"), sGreen.Render(fmt.Sprintf("%.0f%%", (base-cost)/base*100)))
	}
	stats := m.s.StatsList()
	sort.Slice(stats, func(i, j int) bool { return stats[i].Cost > stats[j].Cost })
	for i, st := range stats {
		if i == 4 {
			break
		}
		row(sFaint.Render("  "+ansi.Truncate(st.Model, iw-12, "…")), sFaint.Render(fmtCost(st.Cost)))
	}

	if len(m.active) > 0 {
		section("Running")
		for _, t := range m.active {
			b.WriteString(m.spin.View() + " " + ansi.Truncate(t.label, iw-2, "…") + "\n")
			if t.model != "" {
				b.WriteString(sFaint.Render("  "+ansi.Truncate(t.model, iw-2, "…")) + "\n")
			}
		}
	}

	if len(m.todos) > 0 {
		done := 0
		for _, t := range m.todos {
			if t.Status == "completed" {
				done++
			}
		}
		section(fmt.Sprintf("Todos %d/%d", done, len(m.todos)))
		for _, t := range m.todos {
			b.WriteString(ansi.Truncate(todoLine(t), iw, "…") + "\n")
		}
	}

	if ch := m.s.Env.Changes(); len(ch) > 0 {
		section(fmt.Sprintf("Changed · %d", len(ch)))
		for i, c := range ch {
			if i == 8 {
				b.WriteString(sFaint.Render(fmt.Sprintf("  +%d more", len(ch)-8)) + "\n")
				break
			}
			stat := sGreen.Render(fmt.Sprintf("+%d", c.Add)) + " " + sRed.Render(fmt.Sprintf("-%d", c.Del))
			row(ansi.Truncate(c.Path, iw-lipgloss.Width(stat)-1, "…"), stat)
		}
		b.WriteString(sFaint.Render("/undo reverts the last edit") + "\n")
	}

	section("Keys")
	for _, k := range [][2]string{{"ctrl+t", "panel"}, {"pgup/pgdn", "scroll"}, {"shift+tab", "mode"}, {"esc", "stop"}} {
		row(sFaint.Render(k[0]), sFaint.Render(k[1]))
	}

	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) > h {
		lines = lines[:h]
	}
	return lipgloss.NewStyle().Width(sideW).Height(h).PaddingLeft(1).Render(strings.Join(lines, "\n"))
}

func todoLine(t tools.Todo) string {
	switch t.Status {
	case "completed":
		return sGreen.Render("☒ ") + sFaint.Strikethrough(true).Render(t.Content)
	case "in_progress":
		return sAccent.Render("◼ ") + sBold.Render(t.Content)
	}
	return sDim.Render("☐ " + t.Content)
}

var _ = config.TierFast
