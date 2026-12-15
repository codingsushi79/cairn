package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/codingsushi79/cairn/internal/llm"
)

func llmSpec(name, desc string, schema map[string]any) llm.ToolSpec {
	return llm.ToolSpec{Name: name, Description: desc, Schema: schema}
}

const maxOutput = 30_000

// clip keeps the head and tail of long output.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head := s[:limit*2/3]
	tail := s[len(s)-limit/3:]
	return head + fmt.Sprintf("\n\n… [%d bytes omitted] …\n\n", len(s)-len(head)-len(tail)) + tail
}

func bashTool() Tool {
	return Tool{
		Spec: llmSpec("bash",
			"Run a shell command in the working directory (bash -c). Use for builds, tests, git, package managers. Each call starts a fresh shell, so use absolute paths or `cd dir && cmd`. Output is truncated past 30k characters. Default timeout 2 minutes (max 10). Do not use for reading/searching files when read_file/grep/glob fit. Never run interactive commands.",
			obj(map[string]any{
				"command":     str("The command to run"),
				"description": str("5-10 word description of what it does"),
				"timeout_ms":  num("Timeout in milliseconds (optional, max 600000)"),
			}, "command")),
		Kind:  KindExec,
		Label: func(in json.RawMessage) string { return "Bash(" + short(field(in, "command"), 70) + ")" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct {
				Command   string `json:"command"`
				TimeoutMS int    `json:"timeout_ms"`
			}
			json.Unmarshal(in, &a)
			to := 2 * time.Minute
			if a.TimeoutMS > 0 {
				to = min(time.Duration(a.TimeoutMS)*time.Millisecond, 10*time.Minute)
			}
			cctx, cancel := context.WithTimeout(ctx, to)
			defer cancel()
			cmd := exec.CommandContext(cctx, "bash", "-c", a.Command)
			cmd.Dir = env.Cwd
			cmd.Env = append(os.Environ(), "CAIRN=1", "GIT_PAGER=cat", "PAGER=cat", "TERM=dumb", "NO_COLOR=1")
			cmd.Stdin = nil
			cmd.WaitDelay = 2 * time.Second
			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf
			start := time.Now()
			err := cmd.Run()
			out := clip(strings.TrimRight(buf.String(), "\n"), maxOutput)
			dur := time.Since(start)
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				if cctx.Err() == context.DeadlineExceeded {
					return Result{Content: out + fmt.Sprintf("\n[timed out after %s]", to), Display: "timed out", IsError: true}
				}
				return errResult("%v", err)
			}
			if cctx.Err() == context.DeadlineExceeded {
				return Result{Content: out + fmt.Sprintf("\n[timed out after %s]", to), Display: "timed out", IsError: true}
			}
			lines := 0
			if out != "" {
				lines = strings.Count(out, "\n") + 1
			}
			plural := "s"
			if lines == 1 {
				plural = ""
			}
			content := out
			if content == "" {
				content = "(no output)"
			}
			if code != 0 {
				content += fmt.Sprintf("\n[exit code %d]", code)
				return Result{Content: content, Display: fmt.Sprintf("exit %d · %d line%s · %s", code, lines, plural, fmtDur(dur)), IsError: true}
			}
			return Result{Content: content, Display: fmt.Sprintf("%d line%s · %s", lines, plural, fmtDur(dur))}
		},
	}
}

var skipDirs = map[string]bool{
	".git": true, "node_modules": true, ".hg": true, ".svn": true, "vendor": true, "dist": true,
	"build": true, ".next": true, "target": true, "__pycache__": true, ".venv": true, "venv": true,
	".cache": true, ".idea": true, ".turbo": true, "coverage": true,
}

// globToRegexp converts a ** glob to a regexp over slash paths.
func globToRegexp(g string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				if i+2 < len(g) && g[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			b.WriteString("(?:")
		case '}':
			b.WriteString(")")
		case ',':
			b.WriteString("|")
		case '.', '+', '(', ')', '|', '^', '$', '[', ']', '\\':
			b.WriteString("\\" + string(c))
		default:
			b.WriteByte(c)
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func globTool() Tool {
	return Tool{
		Spec: llmSpec("glob",
			"Find files by glob pattern (supports **, *, ?, {a,b}), e.g. `**/*.go` or `src/**/test_*.py`. Returns paths sorted by modification time (newest first). Skips .git, node_modules and build dirs.",
			obj(map[string]any{
				"pattern": str("Glob pattern"),
				"path":    str("Directory to search (default: working directory)"),
			}, "pattern")),
		Kind: KindRead, Concurrent: true,
		Label: func(in json.RawMessage) string { return "Glob(" + field(in, "pattern") + ")" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct{ Pattern, Path string }
			json.Unmarshal(in, &a)
			root := env.Abs(a.Path)
			pat := a.Pattern
			if !strings.Contains(pat, "/") {
				pat = "**/" + pat
			}
			re, err := globToRegexp(pat)
			if err != nil {
				return errResult("bad pattern: %v", err)
			}
			type hit struct {
				p string
				t time.Time
			}
			var hits []hit
			filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil || ctx.Err() != nil {
					return nil
				}
				if d.IsDir() {
					if p != root && skipDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				rel, _ := filepath.Rel(root, p)
				if re.MatchString(filepath.ToSlash(rel)) {
					info, _ := d.Info()
					var t time.Time
					if info != nil {
						t = info.ModTime()
					}
					hits = append(hits, hit{p, t})
				}
				return nil
			})
			sort.Slice(hits, func(i, j int) bool { return hits[i].t.After(hits[j].t) })
			var b strings.Builder
			for i, h := range hits {
				if i >= 300 {
					fmt.Fprintf(&b, "… %d more\n", len(hits)-300)
					break
				}
				b.WriteString(env.Rel(h.p) + "\n")
			}
			if len(hits) == 0 {
				return Result{Content: "No files found", Display: "0 files"}
			}
			return Result{Content: b.String(), Display: fmt.Sprintf("%d files", len(hits))}
		},
	}
}

func grepTool() Tool {
	return Tool{
		Spec: llmSpec("grep",
			"Search file contents with a regular expression (ripgrep syntax). Returns matching lines as path:line:text, or just file paths with files_only. Use `include` to filter files by glob (e.g. `*.ts`).",
			obj(map[string]any{
				"pattern":     str("Regular expression"),
				"path":        str("File or directory (default: working directory)"),
				"include":     str("Glob filter for file names, e.g. *.go"),
				"ignore_case": boolean("Case-insensitive search"),
				"files_only":  boolean("Return only matching file paths"),
			}, "pattern")),
		Kind: KindRead, Concurrent: true,
		Label: func(in json.RawMessage) string { return "Grep(" + short(field(in, "pattern"), 50) + ")" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct {
				Pattern    string `json:"pattern"`
				Path       string `json:"path"`
				Include    string `json:"include"`
				IgnoreCase bool   `json:"ignore_case"`
				FilesOnly  bool   `json:"files_only"`
			}
			json.Unmarshal(in, &a)
			root := env.Abs(a.Path)
			var out string
			if rg, err := exec.LookPath("rg"); err == nil {
				args := []string{"--no-heading", "--line-number", "--color=never", "--max-columns=300", "--max-columns-preview"}
				if a.IgnoreCase {
					args = append(args, "-i")
				}
				if a.FilesOnly {
					args = append(args, "-l")
				}
				if a.Include != "" {
					args = append(args, "-g", a.Include)
				}
				args = append(args, "-e", a.Pattern, root)
				cmd := exec.CommandContext(ctx, rg, args...)
				b, _ := cmd.Output()
				out = string(b)
			} else {
				var err error
				out, err = goGrep(ctx, root, a.Pattern, a.Include, a.IgnoreCase, a.FilesOnly)
				if err != nil {
					return errResult("%v", err)
				}
			}
			out = strings.ReplaceAll(out, root+string(os.PathSeparator), "")
			if a.Path != "" {
				// keep paths relative to cwd
				if rel := env.Rel(root); rel != "." && rel != root {
					var lines []string
					for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
						if l != "" {
							lines = append(lines, filepath.Join(rel, l))
						}
					}
					out = strings.Join(lines, "\n")
				}
			}
			out = strings.TrimRight(out, "\n")
			if out == "" {
				return Result{Content: "No matches", Display: "0 matches"}
			}
			n := strings.Count(out, "\n") + 1
			unit := "matches"
			if a.FilesOnly {
				unit = "files"
			}
			return Result{Content: clip(out, 20_000), Display: fmt.Sprintf("%d %s", n, unit)}
		},
	}
}

func goGrep(ctx context.Context, root, pattern, include string, icase, filesOnly bool) (string, error) {
	if icase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	var inc *regexp.Regexp
	if include != "" {
		inc, _ = globToRegexp(include)
	}
	var b strings.Builder
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil || b.Len() > 200_000 {
			return nil
		}
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if inc != nil && !inc.MatchString(d.Name()) {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		head := make([]byte, 512)
		n, _ := f.Read(head)
		if bytes.IndexByte(head[:n], 0) >= 0 {
			return nil
		}
		f.Seek(0, io.SeekStart)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		ln := 0
		for sc.Scan() {
			ln++
			if re.MatchString(sc.Text()) {
				if filesOnly {
					b.WriteString(p + "\n")
					break
				}
				fmt.Fprintf(&b, "%s:%d:%s\n", p, ln, short(sc.Text(), 300))
			}
		}
		return nil
	})
	return b.String(), nil
}

func lsTool() Tool {
	return Tool{
		Spec: llmSpec("ls", "List a directory's entries (directories end with /).",
			obj(map[string]any{"path": str("Directory (default: working directory)")})),
		Kind: KindRead, Concurrent: true,
		Label: func(in json.RawMessage) string {
			p := field(in, "path")
			if p == "" {
				p = "."
			}
			return "List(" + p + ")"
		},
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			p := env.Abs(field(in, "path"))
			ents, err := os.ReadDir(p)
			if err != nil {
				return errResult("%v", err)
			}
			var b strings.Builder
			for _, e := range ents {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				b.WriteString(name + "\n")
			}
			return Result{Content: b.String(), Display: fmt.Sprintf("%d entries", len(ents))}
		},
	}
}

var (
	tagRE    = regexp.MustCompile(`(?s)<(script|style|noscript|svg)[^>]*>.*?</(script|style|noscript|svg)>|<[^>]+>`)
	spacesRE = regexp.MustCompile(`[ \t]+`)
	blankRE  = regexp.MustCompile(`\n\s*\n+`)
)

func fetchTool() Tool {
	return Tool{
		Spec: llmSpec("web_fetch", "Fetch a URL over HTTP(S) and return its text content (HTML tags stripped). Use for documentation and references.",
			obj(map[string]any{"url": str("The URL to fetch")}, "url")),
		Kind: KindNetwork, Concurrent: true,
		Label: func(in json.RawMessage) string { return "Fetch(" + short(field(in, "url"), 60) + ")" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			u := field(in, "url")
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
				return errResult("url must start with http:// or https://")
			}
			req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
			if err != nil {
				return errResult("%v", err)
			}
			req.Header.Set("User-Agent", "cairn-cli")
			c := http.Client{Timeout: 30 * time.Second}
			resp, err := c.Do(req)
			if err != nil {
				return errResult("%v", err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
			text := string(b)
			if strings.Contains(resp.Header.Get("Content-Type"), "html") {
				text = tagRE.ReplaceAllString(text, " ")
				text = strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'").Replace(text)
				text = spacesRE.ReplaceAllString(text, " ")
				text = blankRE.ReplaceAllString(text, "\n\n")
			}
			text = clip(strings.TrimSpace(text), 50_000)
			res := Result{Content: text, Display: fmt.Sprintf("HTTP %d · %d chars", resp.StatusCode, len(text))}
			if resp.StatusCode >= 400 {
				res.IsError = true
			}
			return res
		},
	}
}

func todoTool() Tool {
	return Tool{
		Spec: llmSpec("todo_write",
			"Create or update the task list for multi-step work (3+ steps). Send the full list every time. Exactly one item should be in_progress while working; mark items completed as soon as they are done.",
			obj(map[string]any{
				"todos": map[string]any{
					"type": "array",
					"items": obj(map[string]any{
						"content": str("Task, imperative form"),
						"status":  map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "completed"}},
					}, "content", "status"),
				},
			}, "todos")),
		Kind: KindMeta, Concurrent: false,
		Label: func(in json.RawMessage) string { return "Todos" },
		Run: func(ctx context.Context, env *Env, in json.RawMessage) Result {
			var a struct {
				Todos []Todo `json:"todos"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return errResult("%v", err)
			}
			env.mu.Lock()
			env.Todos = a.Todos
			cb := env.OnTodos
			env.mu.Unlock()
			if cb != nil {
				cb(a.Todos)
			}
			done := 0
			for _, t := range a.Todos {
				if t.Status == "completed" {
					done++
				}
			}
			return Result{Content: "Todo list updated.", Display: fmt.Sprintf("%d/%d done", done, len(a.Todos))}
		},
	}
}

// safeCommands may run without asking in "ask" mode.
var safeCommands = map[string]bool{
	"ls": true, "pwd": true, "cat": true, "head": true, "tail": true, "wc": true, "echo": true,
	"which": true, "stat": true, "du": true, "df": true, "date": true,
	"uname": true, "rg": true, "grep": true, "find": true, "diff": true,
	"whoami": true, "basename": true, "dirname": true, "realpath": true, "true": true, "type": true,
}

var safeGit = map[string]bool{"status": true, "diff": true, "log": true, "show": true, "branch": true, "remote": true, "rev-parse": true, "ls-files": true, "blame": true}

var splitRE = regexp.MustCompile(`&&|\|\||;|\|`)

// IsSafeCommand reports whether a shell command is read-only enough to run
// without asking: every segment's program is on an allowlist and nothing
// redirects, substitutes or executes.
func IsSafeCommand(cmd string) bool {
	if strings.ContainsAny(cmd, ">`\n") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "<(") {
		return false
	}
	for _, seg := range splitRE.Split(cmd, -1) {
		f := strings.Fields(seg)
		if len(f) == 0 {
			continue
		}
		prog := filepath.Base(f[0])
		switch {
		case prog == "git":
			if len(f) < 2 || !safeGit[f[1]] {
				return false
			}
		case prog == "rg":
			for _, x := range f {
				if strings.HasPrefix(x, "--pre") {
					return false
				}
			}
		case prog == "find":
			for _, x := range f {
				if x == "-exec" || x == "-execdir" || x == "-delete" || x == "-ok" || x == "-fprint" {
					return false
				}
			}
		case prog == "go" || prog == "node" || prog == "python" || prog == "python3" || prog == "cargo" || prog == "npm":
			if len(f) < 2 || (f[1] != "version" && f[1] != "--version" && f[1] != "-v" && f[1] != "-V") {
				return false
			}
		case !safeCommands[prog]:
			return false
		}
	}
	return true
}

// CommandPrefix returns the stable leading words of a command, used for
// "always allow" rules (e.g. "npm test", "go build").
func CommandPrefix(cmd string) string {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return ""
	}
	if len(f) >= 2 && !strings.HasPrefix(f[1], "-") && !strings.ContainsAny(f[1], "/.") {
		return f[0] + " " + f[1]
	}
	return f[0]
}

func fmtDur(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return d.Round(100 * time.Millisecond).String()
}
