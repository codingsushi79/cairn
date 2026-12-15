package tui

import (
	"os"
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	"github.com/codingsushi79/cairn/internal/config"
)

var (
	cAccent  = lipgloss.Color("#C9D96B") // lichen
	cAccent2 = lipgloss.Color("#7DD3FC")
	cBg      = lipgloss.Color("#15191C") // granite
	cStone   = lipgloss.Color("#767C80")
	cGreen   = lipgloss.Color("#7EE787")
	cRed     = lipgloss.Color("#FF7B72")
	cYellow  = lipgloss.Color("#E3B341")
	cDim     = lipgloss.Color("#7D8590")
	cFaint   = lipgloss.Color("#484F58")
	cBlue    = lipgloss.Color("#79C0FF")

	sAccent = lipgloss.NewStyle().Foreground(cAccent)
	sBold   = lipgloss.NewStyle().Bold(true)
	sDim    = lipgloss.NewStyle().Foreground(cDim)
	sFaint  = lipgloss.NewStyle().Foreground(cFaint)
	sGreen  = lipgloss.NewStyle().Foreground(cGreen)
	sRed    = lipgloss.NewStyle().Foreground(cRed)
	sYellow = lipgloss.NewStyle().Foreground(cYellow)
	sBlue   = lipgloss.NewStyle().Foreground(cBlue)
	sItalic = lipgloss.NewStyle().Foreground(cDim).Italic(true)

	sDiffAdd = lipgloss.NewStyle().Foreground(lipgloss.Color("#AFF5B4")).Background(lipgloss.Color("#0F2D1A"))
	sDiffDel = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFDCD7")).Background(lipgloss.Color("#3A1418"))
)

func tierStyle(t config.Tier) lipgloss.Style {
	switch t {
	case config.TierFast:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("#56D4DD"))
	case config.TierStrong:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("#D2A8FF"))
	}
	return sBlue
}

// gradient colors each rune between two colors.
func gradient(s string, from, to [3]int) string {
	r := []rune(s)
	var b strings.Builder
	for i, ch := range r {
		f := 0.0
		if len(r) > 1 {
			f = float64(i) / float64(len(r)-1)
		}
		c := [3]int{}
		for k := 0; k < 3; k++ {
			c[k] = from[k] + int(float64(to[k]-from[k])*f)
		}
		col := lipgloss.Color("#" + hex2(c[0]) + hex2(c[1]) + hex2(c[2]))
		b.WriteString(lipgloss.NewStyle().Foreground(col).Bold(true).Render(string(ch)))
	}
	return b.String()
}

func hex2(v int) string {
	const h = "0123456789ABCDEF"
	v = max(0, min(255, v))
	return string([]byte{h[v>>4], h[v&15]})
}

func newMarkdown(width int) *glamour.TermRenderer {
	var cfg ansi.StyleConfig
	if strings.EqualFold(os.Getenv("CAIRN_THEME"), "light") {
		cfg = styles.LightStyleConfig
	} else {
		cfg = styles.DarkStyleConfig
	}
	zero := uint(0)
	cfg.Document.Margin = &zero
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""
	cfg.CodeBlock.Margin = &zero
	r, err := glamour.NewTermRenderer(glamour.WithStyles(cfg), glamour.WithWordWrap(max(20, width)))
	if err != nil {
		return nil
	}
	return r
}
