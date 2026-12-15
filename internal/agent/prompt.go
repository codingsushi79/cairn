package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const basePrompt = `You are cairn, an expert software engineering agent working in the user's terminal. You help with coding tasks: writing features, fixing bugs, refactoring, explaining code, running commands.

# How to work
- Understand before changing: search (grep/glob) and read the relevant code first. Read several files in parallel when you need them.
- Follow the project's existing conventions, libraries and style. Never assume a library is available; check the manifest (package.json, go.mod, etc.).
- Make the smallest change that fully solves the problem. Do not add unrequested features, comments explaining the obvious, or speculative abstractions.
- Prefer edit_file over rewriting whole files. old_string must match exactly; include enough context to be unique.
- After changes, verify: build, run the relevant tests or the program. Fix what you broke. If you cannot verify, say so.
- For multi-step work (3+ steps) keep a todo list with todo_write and update it as you go.
- Delegate with the task tool when it saves effort: use "explore" for broad codebase searches (cheap and fast, keeps your context small), and launch several independent tasks in one message to run them in parallel.
- Call multiple independent tools in a single response; they run concurrently.
- Never commit, push, or do destructive operations (rm -rf, force push, dropping data) unless the user asked. Never expose secrets.

# Communication
- Be concise and direct. Use GitHub-flavored markdown; it is rendered in the terminal.
- Refer to code as path:line.
- Don't narrate every tool call. Before a batch of tool calls, a short sentence about what you're doing is enough.
- When done, give a brief summary of what changed and how it was verified. No filler.`

// projectDocs finds instruction files from the cwd up to the repo root.
func projectDocs(cwd string) string {
	names := []string{"AGENTS.md", "CAIRN.md", "CLAUDE.md", ".cursorrules", "GEMINI.md"}
	var parts []string
	seen := map[string]bool{}
	home, _ := os.UserHomeDir()
	if home != "" {
		for _, n := range []string{filepath.Join(home, ".config", "cairn", "AGENTS.md")} {
			if b, err := os.ReadFile(n); err == nil {
				parts = append(parts, fmt.Sprintf("<instructions source=%q>\n%s\n</instructions>", n, strings.TrimSpace(string(b))))
			}
		}
	}
	dir := cwd
	for i := 0; i < 8; i++ {
		for _, n := range names {
			p := filepath.Join(dir, n)
			if b, err := os.ReadFile(p); err == nil && !seen[n] {
				seen[n] = true // the closest file of each name wins
				s := string(b)
				if len(s) > 40_000 {
					s = s[:40_000] + "\n…[truncated]"
				}
				parts = append(parts, fmt.Sprintf("<instructions source=%q>\n%s\n</instructions>", p, strings.TrimSpace(s)))
			}
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || dir == home {
			break
		}
		dir = parent
	}
	return strings.Join(parts, "\n\n")
}

func isGitRepo(cwd string) bool {
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = cwd
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// SystemPrompt builds the main agent's system prompt. It is kept stable
// across a session (date only, no times) so provider prompt caches hit.
func SystemPrompt(cwd string, defs []Def, extra string) string {
	var b strings.Builder
	b.WriteString(basePrompt)
	fmt.Fprintf(&b, "\n\n# Environment\n- Working directory: %s\n- Platform: %s/%s\n- Git repository: %v\n- Date: %s\n",
		cwd, runtime.GOOS, runtime.GOARCH, isGitRepo(cwd), time.Now().Format("2006-01-02"))
	if docs := projectDocs(cwd); docs != "" {
		b.WriteString("\n# Project instructions\nFollow these instructions from the user's project files. They override the defaults above.\n")
		b.WriteString(docs)
		b.WriteString("\n")
	}
	if extra != "" {
		b.WriteString("\n" + extra + "\n")
	}
	return b.String()
}

// SubagentPrompt builds a subagent's system prompt.
func SubagentPrompt(d Def, cwd string) string {
	return fmt.Sprintf("%s\n\n# Environment\n- Working directory: %s\n- Platform: %s/%s\n- Date: %s\n\nYou were started by another agent. Your final message is returned to it verbatim, so make it a complete, self-contained answer. Be efficient: use parallel tool calls and avoid unnecessary reads.",
		d.Prompt, cwd, runtime.GOOS, runtime.GOARCH, time.Now().Format("2006-01-02"))
}

const planModeNote = `# Plan mode is ON
You may only read and search; edits and commands are disabled. Investigate, then present a concrete step-by-step implementation plan (files, changes, verification) for the user to approve.`
