package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRenderMarkdownEscapesHTML(t *testing.T) {
	out := renderMarkdown("hi <script>alert(1)</script> <img src=x onerror=alert(1)>\n\n[x](javascript:alert(1))\n\n```go\nfmt.Println(\"<b>\")\n```")
	for _, bad := range []string{"<script", "<img", "onerror", `href="javascript:`} {
		if strings.Contains(out, bad) {
			t.Errorf("rendered output contains %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, `class="chroma"`) {
		t.Errorf("code block not highlighted:\n%s", out)
	}
	if !strings.Contains(out, "&lt;b&gt;") {
		t.Errorf("code not escaped:\n%s", out)
	}
}

func TestChromaCSSScopedPerTheme(t *testing.T) {
	css := chromaCSS()
	for _, line := range strings.Split(css, "\n") {
		if strings.Contains(line, ".chroma") && !strings.Contains(line, ":root:not(.dark) .chroma") && !strings.Contains(line, ":root.dark .chroma") {
			t.Fatalf("unscoped rule: %s", line)
		}
	}
}

func TestParseShellEnv(t *testing.T) {
	out := []byte("motd noise\nmore=noise\n__M__\nPATH=/opt/bin:/usr/bin\x00ANTHROPIC_API_KEY=sk-test\x00SHLVL=2\x00MULTI=a\nb\x00")
	env := parseShellEnv(out, "__M__")
	if env["PATH"] != "/opt/bin:/usr/bin" || env["ANTHROPIC_API_KEY"] != "sk-test" || env["MULTI"] != "a\nb" {
		t.Fatalf("env = %v", env)
	}
	if _, ok := env["SHLVL"]; ok {
		t.Fatal("SHLVL should be skipped")
	}
	if _, ok := env["more"]; ok {
		t.Fatal("text before the marker should be ignored")
	}
	if parseShellEnv([]byte("no marker"), "__M__") != nil {
		t.Fatal("expected nil without marker")
	}
}

func TestToolLabel(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"read_file", `{"path":"main.go"}`, "Read(main.go)"},
		{"bash", `{"command":"go test ./..."}`, "Bash(go test ./...)"},
		{"spawn_thing", `{"command":"go test\nmore"}`, "SpawnThing(go test)"},
		{"spawn_thing", `{}`, "SpawnThing"},
	}
	for _, c := range cases {
		if got := toolLabel(c.name, json.RawMessage(c.in)); got != c.want {
			t.Errorf("toolLabel(%s, %s) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestStripContext(t *testing.T) {
	in := "fix it\n\n<file path=\"a.go\">\npackage a\n</file>\n<shell command=\"ls\">\nx\n</shell>"
	if got := stripContext(in); got != "fix it" {
		t.Fatalf("got %q", got)
	}
}

func TestClipOutput(t *testing.T) {
	long := strings.Repeat("line\n", 200)
	got := clipOutput(long)
	if n := strings.Count(got, "\n"); n != 80 || !strings.HasSuffix(got, "…") {
		t.Fatalf("clipped to %d newlines, suffix %q", n, got[len(got)-4:])
	}
	if clipOutput("ok\n") != "ok" {
		t.Fatal("short output changed")
	}
}

func TestCodeBlocksWrappedAndEscaped(t *testing.T) {
	out := renderMarkdown("```go\nx := 1\n```\n\n```\" onclick=\"x\n<script>alert(1)</script>\n```\n")
	if !strings.Contains(out, `<div class="code" data-lang="go">`) {
		t.Errorf("no wrapper with language: %s", out)
	}
	if strings.Contains(out, "<script>") || strings.Contains(out, `" onclick="`) {
		t.Errorf("unescaped output: %s", out)
	}
}

func TestSummaryOf(t *testing.T) {
	if got := summaryOf("built\n"); got != "built" {
		t.Errorf("one line: %q", got)
	}
	if got := summaryOf("a\nb\nc"); got != "3 lines" {
		t.Errorf("three lines: %q", got)
	}
}
