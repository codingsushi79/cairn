package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/util"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/llm"
	"github.com/codingsushi79/cairn/internal/tools"
)

// md renders model output. goldmark escapes raw HTML and drops dangerous
// link targets unless told otherwise, which keeps model output from running
// script in the app.
var md = goldmark.New(
	goldmark.WithExtensions(
		extension.GFM,
		highlighting.NewHighlighting(
			highlighting.WithFormatOptions(html.WithClasses(true)),
			highlighting.WithWrapperRenderer(codeWrapper),
		),
	),
)

// codeWrapper puts each code block in a box the page gives a header with
// the language and a copy button.
func codeWrapper(w util.BufWriter, c highlighting.CodeBlockContext, entering bool) {
	if entering {
		lang, _ := c.Language()
		_, _ = w.WriteString(`<div class="code" data-lang="` + stdhtml.EscapeString(string(lang)) + `">`)
		if !c.Highlighted() {
			_, _ = w.WriteString("<pre><code>")
		}
		return
	}
	if !c.Highlighted() {
		_, _ = w.WriteString("</code></pre>")
	}
	_, _ = w.WriteString("</div>\n")
}

func renderMarkdown(src string) string {
	var b bytes.Buffer
	if err := md.Convert([]byte(src), &b); err != nil {
		return "<pre>" + htmlEscape(src) + "</pre>"
	}
	return b.String()
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

var (
	chromaOnce sync.Once
	chromaOut  string
)

// chromaCSS is the code highlighting stylesheet: GitHub colours for light,
// GitHub dark under html.dark.
func chromaCSS() string {
	chromaOnce.Do(func() {
		f := html.New(html.WithClasses(true))
		var light, dark bytes.Buffer
		_ = f.WriteCSS(&light, styles.Get("github"))
		_ = f.WriteCSS(&dark, styles.Get("github-dark"))
		// Scope each theme so light colours never leak into tokens the dark
		// theme leaves unstyled.
		scope := func(css, root string) string {
			css = strings.ReplaceAll(css, " .chroma", " "+root+" .chroma")
			return strings.ReplaceAll(css, "*/ .bg", "*/ "+root+" .bg")
		}
		chromaOut = scope(light.String(), ":root:not(.dark)") + "\n" + scope(dark.String(), ":root.dark")
	})
	return chromaOut
}

// ---------- history ----------

var contextRE = regexp.MustCompile(`(?s)<(shell|file|directory|hooks|note|parallel)[^>]*>.*?</(shell|file|directory|hooks|note|parallel)>\s*`)

// stripContext hides attached file and shell blocks when showing a prompt.
func stripContext(s string) string { return strings.TrimSpace(contextRE.ReplaceAllString(s, "")) }

// historyItems rebuilds the conversation view for a saved chat.
func historyItems(s *agent.Session) []map[string]any {
	tiers := map[string]string{}
	for _, m := range s.Reg.Models() {
		tiers[m.ID] = m.Tier.String()
	}
	cps := map[int]int{}
	for i, cp := range s.Checkpoints {
		cps[cp.Msgs] = i
	}
	var out []map[string]any
	calls := map[string]map[string]any{}
	routed := false
	for i, msg := range s.Messages {
		switch msg.Role {
		case llm.RoleUser:
			for _, r := range msg.ToolResults {
				if t := calls[r.CallID]; t != nil {
					t["display"] = summaryOf(r.Content)
					t["out"] = clipOutput(r.Content)
					t["err"] = r.IsError
				}
			}
			if msg.Text == "" && len(msg.Images) == 0 {
				continue
			}
			text := stripContext(msg.Text)
			if text == "" && len(msg.Images) == 0 {
				continue
			}
			item := map[string]any{"t": "user", "text": text, "images": len(msg.Images)}
			if cp, ok := cps[i]; ok {
				item["cp"] = cp
			}
			out = append(out, item)
			routed = false
		case llm.RoleAssistant:
			if !routed && msg.Model != "" {
				out = append(out, map[string]any{"t": "route", "model": msg.Model, "tier": tiers[msg.Model]})
				routed = true
			}
			if strings.TrimSpace(msg.Text) != "" {
				out = append(out, map[string]any{"t": "text", "html": renderMarkdown(msg.Text)})
			}
			for _, c := range msg.ToolCalls {
				t := map[string]any{"t": "tool", "id": c.ID, "label": toolLabel(c.Name, c.Input), "done": true}
				calls[c.ID] = t
				out = append(out, t)
			}
		}
	}
	return out
}

var builtinTools = tools.Builtin()

// toolLabel gives a saved tool call the same Tool(arg) label it had live.
func toolLabel(name string, input json.RawMessage) string {
	if t, ok := builtinTools[name]; ok && t.Label != nil {
		return t.Label(input)
	}
	var m map[string]any
	_ = json.Unmarshal(input, &m)
	for _, k := range []string{"path", "file_path", "command", "pattern", "url", "query", "description", "agent"} {
		if v, ok := m[k].(string); ok && v != "" {
			return fmt.Sprintf("%s(%s)", toolTitle(name), clipText(firstLineOf(v, 80), 80))
		}
	}
	return toolTitle(name)
}

func toolTitle(name string) string {
	parts := strings.Split(name, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "")
}

// summaryOf gives a saved tool result a short summary: the text itself
// when it is one line, otherwise its line count.
func summaryOf(s string) string {
	s = strings.TrimSpace(s)
	if n := strings.Count(s, "\n") + 1; n > 1 {
		return fmt.Sprintf("%d lines", n)
	}
	return clipText(s, 60)
}

// clipOutput keeps the start of a tool's output for the expandable view.
func clipOutput(s string) string {
	const maxLines, maxBytes = 80, 8000
	s = strings.TrimRight(s, "\n")
	cut := false
	if len(s) > maxBytes {
		s = strings.ToValidUTF8(s[:maxBytes], "")
		cut = true
	}
	if lines := strings.SplitN(s, "\n", maxLines+1); len(lines) > maxLines {
		s = strings.Join(lines[:maxLines], "\n")
		cut = true
	}
	if cut {
		s += "\n…"
	}
	return s
}

func firstLineOf(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return clipText(s, n)
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// ---------- prompt expansion ----------

var mentionRE = regexp.MustCompile(`(^|\s)@([\w./~-]+[\w/])`)

var imageExt = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

// expandMentions attaches @file and @directory contents to the prompt, and
// @image files as images, the same way the CLI does.
func expandMentions(s *agent.Session, text string) string {
	var attach []string
	for _, mm := range mentionRE.FindAllStringSubmatch(text, -1) {
		p := mm[2]
		abs := s.Env.Abs(p)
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
			if img, err := agent.AttachImage(abs); err == nil {
				s.PendingImages = append(s.PendingImages, img)
			}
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

// listFiles returns project files for @ completion: git's list when the
// folder is a repository, otherwise a walk that skips the usual heavy
// folders.
func listFiles(dir string, max int) []string {
	out := []string{}
	cmd := exec.Command("git", "ls-files", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	if b, err := cmd.Output(); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if l != "" {
				out = append(out, l)
				if len(out) >= max {
					break
				}
			}
		}
		return out
	}
	skip := map[string]bool{".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true, ".venv": true, "__pycache__": true, "target": true}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && (skip[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, rel)
		if len(out) >= max {
			return filepath.SkipAll
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// ---------- small helpers ----------

func gitBranch(dir string) string {
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = dir
	b, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func tildePath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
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
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("Jan 2")
}

// loadShellEnv copies PATH and any unset variables (API keys, for example)
// from the user's login shell. Apps opened from the Finder or a launcher
// don't inherit them, and without them cairn can't find CLIs or keys.
func loadShellEnv() {
	if os.Getenv("CAIRN_NO_SHELL_ENV") != "" {
		return
	}
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/zsh"
		if _, err := os.Stat(sh); err != nil {
			sh = "/bin/sh"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	const mark = "__CAIRN_ENV_START__"
	cmd := exec.CommandContext(ctx, sh, "-ilc", "printf '\\n"+mark+"\\n'; env -0")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return
	}
	for k, v := range parseShellEnv(out, mark) {
		if k == "PATH" || os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
}

// parseShellEnv reads `env -0` output that follows mark.
func parseShellEnv(out []byte, mark string) map[string]string {
	i := bytes.Index(out, []byte(mark+"\n"))
	if i < 0 {
		return nil
	}
	skip := map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true, "TERM": true, "TERM_PROGRAM": true, "TERM_SESSION_ID": true, "PS1": true}
	env := map[string]string{}
	for _, kv := range bytes.Split(out[i+len(mark)+1:], []byte{0}) {
		k, v, ok := strings.Cut(string(kv), "=")
		if !ok || k == "" || skip[k] || strings.ContainsAny(k, " \n") {
			continue
		}
		env[strings.TrimSpace(k)] = v
	}
	return env
}
