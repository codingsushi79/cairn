package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxReadLines = 2000

func readFile() Tool {
	return Tool{
		Spec: llmSpec("read_file",
			"Read a text file. Returns lines prefixed with line numbers (`N→`). Reads up to 2000 lines; use offset/limit for larger files. Read files before editing them. Prefer reading several relevant files in parallel.",
			obj(map[string]any{
				"path":   str("File path (absolute or relative to the working directory)"),
				"offset": num("1-based line to start at (optional)"),
				"limit":  num("Max lines to return (optional)"),
			}, "path")),
		Kind: KindRead, Concurrent: true,
		Label: func(in json.RawMessage) string { return "Read(" + field(in, "path") + ")" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			json.Unmarshal(in, &a)
			p := env.Abs(a.Path)
			st, err := os.Stat(p)
			if err != nil {
				return errResult("cannot read %s: %v", a.Path, err)
			}
			if st.IsDir() {
				return errResult("%s is a directory; use ls", a.Path)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return errResult("cannot read %s: %v", a.Path, err)
			}
			if !utf8.Valid(data[:min(len(data), 8000)]) || bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
				return errResult("%s looks like a binary file (%d bytes)", a.Path, len(data))
			}
			env.markRead(p)
			lines := strings.Split(string(data), "\n")
			if len(lines) > 0 && lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			start := max(a.Offset, 1)
			limit := a.Limit
			if limit <= 0 {
				limit = maxReadLines
			}
			end := min(len(lines), start-1+limit)
			var b strings.Builder
			for i := start - 1; i < end; i++ {
				l := lines[i]
				if len(l) > 2000 {
					l = l[:2000] + "… [line truncated]"
				}
				fmt.Fprintf(&b, "%6d→%s\n", i+1, l)
			}
			if end < len(lines) {
				fmt.Fprintf(&b, "… %d more lines (use offset=%d to continue)\n", len(lines)-end, end+1)
			}
			if len(lines) == 0 {
				b.WriteString("(empty file)")
			}
			return Result{Content: b.String(), Display: fmt.Sprintf("%d lines", end-start+1)}
		},
	}
}

func writeFile() Tool {
	return Tool{
		Spec: llmSpec("write_file",
			"Create a new file or completely overwrite one. Prefer edit_file for changes to existing files. Parent directories are created.",
			obj(map[string]any{
				"path":    str("File path"),
				"content": str("Full file content"),
			}, "path", "content")),
		Kind:  KindEdit,
		Label: func(in json.RawMessage) string { return "Write(" + field(in, "path") + ")" },
		Preview: func(env *Env, in json.RawMessage) string {
			var a struct{ Path, Content string }
			json.Unmarshal(in, &a)
			old, _ := os.ReadFile(env.Abs(a.Path))
			return Diff(string(old), a.Content, 2)
		},
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct{ Path, Content string }
			json.Unmarshal(in, &a)
			p := env.Abs(a.Path)
			old, existed := "", false
			if b, err := os.ReadFile(p); err == nil {
				old, existed = string(b), true
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return errResult("%v", err)
			}
			env.snapshot(p)
			if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
				return errResult("%v", err)
			}
			env.markRead(p)
			env.noteChange(p, Diff(old, a.Content, 0))
			n := strings.Count(a.Content, "\n") + 1
			verb := "Created"
			if existed {
				verb = "Overwrote"
			}
			return Result{
				Content: fmt.Sprintf("%s %s (%d lines)", verb, env.Rel(p), n),
				Display: fmt.Sprintf("%s · %d lines", strings.ToLower(verb), n),
				Diff:    Diff(old, a.Content, 3),
			}
		},
	}
}

func editFile() Tool {
	return Tool{
		Spec: llmSpec("edit_file",
			"Replace exact text in a file. old_string must match the file exactly (including indentation) and be unique unless replace_all is true; include enough surrounding lines to make it unique. To make several changes to one file, call this several times. Use an empty old_string to create a new file.",
			obj(map[string]any{
				"path":        str("File path"),
				"old_string":  str("Exact text to replace"),
				"new_string":  str("Replacement text"),
				"replace_all": boolean("Replace every occurrence (default false)"),
			}, "path", "old_string", "new_string")),
		Kind:  KindEdit,
		Label: func(in json.RawMessage) string { return "Edit(" + field(in, "path") + ")" },
		Preview: func(env *Env, in json.RawMessage) string {
			var a struct {
				Path       string `json:"path"`
				Old        string `json:"old_string"`
				New        string `json:"new_string"`
				ReplaceAll bool   `json:"replace_all"`
			}
			json.Unmarshal(in, &a)
			src, err := os.ReadFile(env.Abs(a.Path))
			if err != nil || a.Old == "" || !strings.Contains(string(src), a.Old) {
				return Diff(a.Old, a.New, 0)
			}
			out := strings.Replace(string(src), a.Old, a.New, 1)
			if a.ReplaceAll {
				out = strings.ReplaceAll(string(src), a.Old, a.New)
			}
			return Diff(string(src), out, 2)
		},
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct {
				Path       string `json:"path"`
				Old        string `json:"old_string"`
				New        string `json:"new_string"`
				ReplaceAll bool   `json:"replace_all"`
			}
			json.Unmarshal(in, &a)
			p := env.Abs(a.Path)
			data, err := os.ReadFile(p)
			if err != nil {
				if os.IsNotExist(err) && a.Old == "" {
					os.MkdirAll(filepath.Dir(p), 0o755)
					env.snapshot(p)
					if err := os.WriteFile(p, []byte(a.New), 0o644); err != nil {
						return errResult("%v", err)
					}
					env.noteChange(p, Diff("", a.New, 0))
					return Result{Content: "Created " + env.Rel(p), Display: "created", Diff: Diff("", a.New, 3)}
				}
				return errResult("cannot read %s: %v", a.Path, err)
			}
			src := string(data)
			if a.Old == a.New {
				return errResult("old_string and new_string are identical")
			}
			if a.Old == "" {
				return errResult("old_string is empty but %s exists; use write_file to overwrite", a.Path)
			}
			n := strings.Count(src, a.Old)
			if n == 0 {
				// Common model slip: CRLF files or trailing whitespace.
				if strings.Contains(src, "\r\n") && strings.Contains(src, strings.ReplaceAll(a.Old, "\n", "\r\n")) {
					a.Old = strings.ReplaceAll(a.Old, "\n", "\r\n")
					a.New = strings.ReplaceAll(a.New, "\n", "\r\n")
					n = strings.Count(src, a.Old)
				}
			}
			if n == 0 {
				hint := ""
				if !env.wasRead(p) {
					hint = " Read the file first to see its exact contents."
				}
				return errResult("old_string not found in %s.%s", a.Path, hint)
			}
			if n > 1 && !a.ReplaceAll {
				return errResult("old_string occurs %d times in %s; add surrounding context to make it unique, or set replace_all", n, a.Path)
			}
			var out string
			if a.ReplaceAll {
				out = strings.ReplaceAll(src, a.Old, a.New)
			} else {
				out = strings.Replace(src, a.Old, a.New, 1)
			}
			env.snapshot(p)
			if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
				return errResult("%v", err)
			}
			env.markRead(p)
			d := Diff(src, out, 3)
			env.noteChange(p, Diff(src, out, 0))
			add, del := diffStat(d)
			return Result{
				Content: fmt.Sprintf("Edited %s (%d replacement(s))", env.Rel(p), replaced(n, a.ReplaceAll)),
				Display: fmt.Sprintf("+%d -%d", add, del),
				Diff:    d,
			}
		},
	}
}

func replaced(n int, all bool) int {
	if all {
		return n
	}
	return 1
}

func diffStat(d string) (add, del int) {
	for _, l := range strings.Split(d, "\n") {
		if strings.HasPrefix(l, "+") {
			add++
		} else if strings.HasPrefix(l, "-") {
			del++
		}
	}
	return
}

// Diff produces a compact line diff with context, good enough for display.
func Diff(a, b string, ctxLines int) string {
	if strings.HasSuffix(a, "\n") && strings.HasSuffix(b, "\n") {
		a, b = a[:len(a)-1], b[:len(b)-1]
	} else if a == "" {
		b = strings.TrimSuffix(b, "\n")
	}
	al := strings.Split(a, "\n")
	bl := strings.Split(b, "\n")
	if a == "" {
		al = nil
	}
	// Trim common prefix/suffix, then LCS on the middle (bounded).
	pre := 0
	for pre < len(al) && pre < len(bl) && al[pre] == bl[pre] {
		pre++
	}
	suf := 0
	for suf < len(al)-pre && suf < len(bl)-pre && al[len(al)-1-suf] == bl[len(bl)-1-suf] {
		suf++
	}
	am, bm := al[pre:len(al)-suf], bl[pre:len(bl)-suf]
	var ops []string
	if len(am)*len(bm) > 4_000_000 {
		for _, l := range am {
			ops = append(ops, "-"+l)
		}
		for _, l := range bm {
			ops = append(ops, "+"+l)
		}
	} else {
		ops = lcsDiff(am, bm)
	}
	var out []string
	for i := max(0, pre-ctxLines); i < pre; i++ {
		out = append(out, " "+al[i])
	}
	out = append(out, ops...)
	for i := len(al) - suf; i < min(len(al), len(al)-suf+ctxLines); i++ {
		out = append(out, " "+al[i])
	}
	if pre-ctxLines > 0 {
		out = append([]string{fmt.Sprintf("@@ line %d @@", pre-ctxLines+1)}, out...)
	}
	return strings.Join(out, "\n")
}

func lcsDiff(a, b []string) []string {
	n, m := len(a), len(b)
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var out []string
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, " "+a[i])
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, "-"+a[i])
			i++
		default:
			out = append(out, "+"+b[j])
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, "-"+a[i])
	}
	for ; j < m; j++ {
		out = append(out, "+"+b[j])
	}
	return out
}
