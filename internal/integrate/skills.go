package integrate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const skillBody = `# cairn

cairn routes work to the cheapest model that can do it well and exposes that
as MCP tools. Use it to save usage and time.

## Tools

- **spawn_agent**: run a sub-agent on a right-sized model. Use agent
  "explore" for broad read-only codebase searches, "general" for
  self-contained changes, "reviewer" for independent reviews.
- **ask_model**: one-shot prompt to a model tier (fast, balanced, strong).
  Use tier "fast" for bulk text work: summarizing logs or files, drafts,
  classification, extraction.
- **route**: show which model cairn would pick for a task and why.

## When to delegate

- Searching many files or answering "where is X handled" questions: explore.
- A change that is clearly scoped and can be verified by tests: general.
- A second opinion on a diff before finishing: reviewer.
- Summarizing long output you do not need to read yourself: ask_model, fast.

Calls are independent, so run several in parallel. Delegated agents may edit
files but cannot run state-changing commands unless CAIRN_MCP_MODE=yolo.
Keep the hard reasoning and the final answer for yourself.
`

const skillDesc = "Delegate searches, bulk text work, self-contained changes and reviews to cheaper models through cairn's MCP tools"

// skillMD is a SKILL.md with frontmatter, the format Claude Code, Codex and
// opencode all read.
func skillMD() string {
	return "---\nname: cairn\ndescription: " + skillDesc + "\n---\n\n" + skillBody
}

const (
	blockStart = "<!-- cairn:start -->"
	blockEnd   = "<!-- cairn:end -->"
)

// writeFile writes b to path unless it already has exactly that content.
func writeFile(path string, b []byte) error {
	if old, err := os.ReadFile(path); err == nil && string(old) == string(b) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// editBlock inserts, replaces or (with body == "") removes the cairn block in
// a shared markdown file such as GEMINI.md, leaving the rest alone.
func editBlock(path, body string) error {
	b, _ := os.ReadFile(path)
	s := string(b)
	if i := strings.Index(s, blockStart); i >= 0 {
		if j := strings.Index(s[i:], blockEnd); j >= 0 {
			s = strings.TrimRight(s[:i], "\n") + "\n" + strings.TrimLeft(s[i+j+len(blockEnd):], "\n")
			s = strings.TrimLeft(s, "\n")
		}
	}
	if body != "" {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		if s != "" {
			s += "\n"
		}
		s += blockStart + "\n" + body + blockEnd + "\n"
	}
	if s == string(b) {
		return nil
	}
	if body == "" && strings.TrimSpace(s) == "" {
		return os.Remove(path)
	}
	if len(b) > 0 {
		os.WriteFile(path+".bak", b, 0o600)
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	return os.WriteFile(path, []byte(s), 0o644)
}

// skillTargets maps each agent to how it takes a skill.
func installSkill(name string) (string, error) {
	switch name {
	case "claude":
		p := home(".claude", "skills", "cairn", "SKILL.md")
		return p, writeFile(p, []byte(skillMD()))
	case "codex":
		p := home(".codex", "skills", "cairn", "SKILL.md")
		return p, writeFile(p, []byte(skillMD()))
	case "opencode":
		p := home(".config", "opencode", "skill", "cairn", "SKILL.md")
		return p, writeFile(p, []byte(skillMD()))
	case "gemini":
		p := home(".gemini", "GEMINI.md")
		return p, editBlock(p, skillBody)
	case "cursor":
		p := home(".cursor", "rules", "cairn.mdc")
		return p, writeFile(p, []byte("---\ndescription: "+skillDesc+"\nalwaysApply: false\n---\n\n"+skillBody))
	}
	return "", fmt.Errorf("no skill format for %s", name)
}

func removeSkill(name string) (string, error) {
	rm := func(p string) (string, error) {
		if err := os.RemoveAll(p); err != nil {
			return p, err
		}
		return p, nil
	}
	switch name {
	case "claude":
		return rm(home(".claude", "skills", "cairn"))
	case "codex":
		return rm(home(".codex", "skills", "cairn"))
	case "opencode":
		return rm(home(".config", "opencode", "skill", "cairn"))
	case "gemini":
		p := home(".gemini", "GEMINI.md")
		return p, editBlock(p, "")
	case "cursor":
		return rm(home(".cursor", "rules", "cairn.mdc"))
	}
	return "", nil
}

// InstallSkill writes cairn's skill for this agent.
func (t Target) InstallSkill() (string, error) { return installSkill(t.Name) }

// RemoveSkill removes it again.
func (t Target) RemoveSkill() (string, error) { return removeSkill(t.Name) }

// SkillInstalled reports whether the skill is in place.
func (t Target) SkillInstalled() bool {
	var p string
	switch t.Name {
	case "claude":
		p = home(".claude", "skills", "cairn", "SKILL.md")
	case "codex":
		p = home(".codex", "skills", "cairn", "SKILL.md")
	case "opencode":
		p = home(".config", "opencode", "skill", "cairn", "SKILL.md")
	case "cursor":
		p = home(".cursor", "rules", "cairn.mdc")
	case "gemini":
		b, _ := os.ReadFile(home(".gemini", "GEMINI.md"))
		return strings.Contains(string(b), blockStart)
	}
	_, err := os.Stat(p)
	return err == nil
}

// Result is the outcome for one agent.
type Result struct {
	Agent string
	Tools string // path or note; empty when skipped
	Skill string
	Err   error
}

// Setup registers cairn's MCP server and skill with every agent that is
// installed. It is idempotent and safe to run on every install and update.
func Setup(cairn string) []Result {
	var out []Result
	for _, t := range Targets() {
		if !t.Detected() {
			continue
		}
		r := Result{Agent: t.Name}
		var errs []string
		if where, err := t.Add(cairn); err != nil {
			errs = append(errs, err.Error())
		} else {
			r.Tools = where
		}
		if where, err := t.InstallSkill(); err != nil {
			errs = append(errs, err.Error())
		} else {
			r.Skill = where
		}
		if len(errs) > 0 {
			r.Err = fmt.Errorf("%s", strings.Join(errs, "; "))
		}
		out = append(out, r)
	}
	return out
}
