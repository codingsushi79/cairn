package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
	"github.com/codingsushi79/cairn/internal/tools"
)

// Def defines an agent: a system prompt, a tool set and a model choice.
type Def struct {
	Name        string
	Description string
	Prompt      string
	Tools       []string // canonical tool names; empty = all
	Tier        *config.Tier
	Model       string // explicit provider/model (overrides Tier)
	Path        string // source file, empty for built-ins
}

var readOnlyTools = []string{"read_file", "glob", "grep", "ls"}

func tierPtr(t config.Tier) *config.Tier { return &t }

// Builtins are always available as subagents.
func Builtins() []Def {
	return []Def{
		{
			Name:        "explore",
			Description: "Fast, cheap read-only agent for searching the codebase: finding files, locating definitions and usages, answering \"where/how is X done\". Give it a specific question; it returns a concise answer with file paths and line numbers.",
			Tools:       readOnlyTools,
			Tier:        tierPtr(config.TierFast),
			Prompt: `You are a fast code search agent. Answer the question using read_file, glob, grep and ls. Search broadly first (grep/glob), then read only what you need. Run independent searches in parallel.
Finish with a concise answer: the relevant file paths with line numbers and a short explanation. Do not modify anything.`,
		},
		{
			Name:        "general",
			Description: "Capable general-purpose agent for self-contained multi-step tasks (research plus edits, implementing a well-specified piece of work). Has all tools.",
			Tier:        tierPtr(config.TierBalanced),
			Prompt:      `You are a capable software engineering agent completing a delegated task. Work autonomously, verify your work (build/tests) when possible, and finish with a brief report of what you did and anything left undone.`,
		},
		{
			Name:        "reviewer",
			Description: "Strong reviewer that inspects code or a diff for bugs, regressions, security issues and missing edge cases. Read-only plus bash for running tests or git diff.",
			Tools:       append(append([]string{}, readOnlyTools...), "bash"),
			Tier:        tierPtr(config.TierStrong),
			Prompt: `You are a meticulous code reviewer. Find real bugs: incorrect logic, unhandled errors, edge cases, races, security problems, API misuse. Verify claims by reading the code (and running tests when useful). Do not modify files.
Report findings ranked by severity, each with file:line, what is wrong, and a concrete failure scenario. Skip style nits. If you find nothing significant, say so.`,
		},
	}
}

var frontRE = regexp.MustCompile(`(?s)^---\s*\n(.*?)\n---\s*\n?(.*)$`)

// ParseDef parses a markdown agent file with YAML-ish frontmatter:
//
//	---
//	name: reviewer
//	description: Reviews diffs for bugs
//	tools: read_file, grep, bash      (optional; Claude Code names work too)
//	tier: strong                      (fast | balanced | strong, or haiku/sonnet/opus)
//	model: anthropic/claude-opus-5-5  (optional, overrides tier)
//	---
//	System prompt...
func ParseDef(src, path string) (Def, error) {
	m := frontRE.FindStringSubmatch(src)
	if m == nil {
		return Def{}, fmt.Errorf("%s: missing --- frontmatter", path)
	}
	d := Def{Prompt: strings.TrimSpace(m[2]), Path: path}
	for _, line := range strings.Split(m[1], "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "name":
			d.Name = v
		case "description":
			d.Description = v
		case "tools":
			v = strings.Trim(v, "[]")
			for _, t := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' }) {
				d.Tools = append(d.Tools, tools.Canonical(strings.Trim(t, `"'`)))
			}
		case "tier", "model":
			if t, ok := config.ParseTier(v); ok {
				d.Tier = &t
			} else if v != "" && v != "inherit" && k == "model" {
				d.Model = v
			}
		}
	}
	if d.Name == "" {
		d.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return d, nil
}

// AgentDirs lists where agent files are loaded from, lowest priority first.
func AgentDirs(cwd string) []string {
	home, _ := os.UserHomeDir()
	return []string{
		filepath.Join(home, ".claude", "agents"),
		filepath.Join(config.ConfigDir(), "agents"),
		filepath.Join(cwd, ".claude", "agents"),
		filepath.Join(cwd, ".cairn", "agents"),
	}
}

// LoadDefs returns built-in plus file-defined agents (later dirs override).
func LoadDefs(cwd string) ([]Def, []error) {
	byName := map[string]Def{}
	for _, d := range Builtins() {
		byName[d.Name] = d
	}
	var errs []error
	for _, dir := range AgentDirs(cwd) {
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			d, err := ParseDef(string(b), f)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			byName[d.Name] = d
		}
	}
	var out []Def
	for _, d := range byName {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}

var slugRE = regexp.MustCompile(`[^a-z0-9-]+`)

// GenerateDef asks a model to write a new agent definition from a plain
// description, saves it to .cairn/agents/<name>.md and returns the path.
func GenerateDef(ctx context.Context, p llm.Provider, model, cwd, description string) (string, error) {
	sys := `You write agent definition files for a coding CLI. Output ONLY the file, no code fences, in exactly this format:
---
name: <short-kebab-case-name>
description: <one sentence: what it does and WHEN the main agent should delegate to it>
tools: <comma-separated subset of: read_file, write_file, edit_file, bash, glob, grep, ls, web_fetch, todo_write; omit the line for all tools>
tier: <fast | balanced | strong>
---
<system prompt: 8-25 lines. Role, how to approach the work step by step, what to verify, and the exact shape of the final report it returns to the caller.>

Tier guide: fast = lookups/search/simple transforms (cheapest); balanced = typical coding; strong = hard reasoning, architecture, review, debugging.
Give the agent the fewest tools it needs. Read-only agents must not get write_file/edit_file/bash.`
	resp, err := p.Stream(ctx, llm.Request{
		Model:    model,
		System:   sys,
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Create an agent: " + description}},
		Effort:   llm.EffortMedium,
	}, func(llm.Event) {})
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(resp.Message.Text)
	text = strings.TrimPrefix(text, "```markdown")
	text = strings.TrimPrefix(text, "```md")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(strings.TrimSpace(text), "```")
	text = strings.TrimSpace(text) + "\n"
	d, err := ParseDef(text, "generated")
	if err != nil {
		return "", fmt.Errorf("model returned an invalid agent file: %w", err)
	}
	name := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(d.Name), "-"), "-")
	if name == "" {
		name = "custom-agent"
	}
	dir := filepath.Join(cwd, ".cairn", "agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name+".md")
	if _, err := os.Stat(path); err == nil {
		path = filepath.Join(dir, fmt.Sprintf("%s-%d.md", name, os.Getpid()%1000))
	}
	return path, os.WriteFile(path, []byte(text), 0o644)
}
