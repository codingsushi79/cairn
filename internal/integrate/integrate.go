// Package integrate registers cairn's MCP server with other AI coding agents.
package integrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Target is one agent cairn can install itself into.
type Target struct {
	Name   string
	Bin    string // CLI that marks it as installed
	Dir    string // or a config dir under $HOME
	Add    func(cairn string) (string, error)
	Remove func() (string, error)
	Check  func() bool
}

func home(p ...string) string {
	h, _ := os.UserHomeDir()
	return filepath.Join(append([]string{h}, p...)...)
}

// Targets lists the supported agents.
func Targets() []Target {
	return []Target{
		{
			Name: "claude", Bin: "claude", Dir: ".claude",
			Add: func(cairn string) (string, error) {
				exec.Command("claude", "mcp", "remove", "-s", "user", "cairn").Run()
				out, err := exec.Command("claude", "mcp", "add", "-s", "user", "cairn", "--", cairn, "mcp").CombinedOutput()
				if err != nil {
					return "", fmt.Errorf("claude mcp add: %v: %s", err, bytes.TrimSpace(out))
				}
				return "Claude Code (user scope, via `claude mcp add`)", nil
			},
			Remove: func() (string, error) {
				out, err := exec.Command("claude", "mcp", "remove", "-s", "user", "cairn").CombinedOutput()
				if err != nil {
					return "", fmt.Errorf("%s", bytes.TrimSpace(out))
				}
				return "Claude Code", nil
			},
			Check: func() bool {
				out, _ := exec.Command("claude", "mcp", "get", "cairn").CombinedOutput()
				return bytes.Contains(out, []byte("mcp"))
			},
		},
		{
			Name: "codex", Bin: "codex", Dir: ".codex",
			Add: func(cairn string) (string, error) {
				p := home(".codex", "config.toml")
				return p, editTOML(p, cairn, false)
			},
			Remove: func() (string, error) {
				p := home(".codex", "config.toml")
				return p, editTOML(p, "", true)
			},
			Check: func() bool {
				b, _ := os.ReadFile(home(".codex", "config.toml"))
				return bytes.Contains(b, []byte("[mcp_servers.cairn]"))
			},
		},
		jsonTarget("gemini", "gemini", ".gemini", home(".gemini", "settings.json"), "mcpServers", func(c string) any {
			return map[string]any{"command": c, "args": []string{"mcp"}}
		}),
		jsonTarget("cursor", "cursor-agent", ".cursor", home(".cursor", "mcp.json"), "mcpServers", func(c string) any {
			return map[string]any{"command": c, "args": []string{"mcp"}}
		}),
		jsonTarget("opencode", "opencode", filepath.Join(".config", "opencode"), home(".config", "opencode", "opencode.json"), "mcp", func(c string) any {
			return map[string]any{"type": "local", "command": []string{c, "mcp"}, "enabled": true}
		}),
	}
}

// Detected reports whether the agent appears to be installed.
func (t Target) Detected() bool {
	if _, err := exec.LookPath(t.Bin); err == nil {
		return true
	}
	if t.Dir != "" {
		if st, err := os.Stat(home(t.Dir)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

func jsonTarget(name, bin, dir, path, key string, entry func(string) any) Target {
	return Target{
		Name: name, Bin: bin, Dir: dir,
		Add:    func(c string) (string, error) { return path, editJSON(path, key, entry(c)) },
		Remove: func() (string, error) { return path, editJSON(path, key, nil) },
		Check: func() bool {
			var m map[string]any
			b, _ := os.ReadFile(path)
			json.Unmarshal(b, &m)
			sub, _ := m[key].(map[string]any)
			_, ok := sub["cairn"]
			return ok
		},
	}
}

// editJSON sets (or with v == nil deletes) obj[key]["cairn"], keeping the
// rest of the file. A backup is written first.
func editJSON(path, key string, v any) error {
	m := map[string]any{}
	b, err := os.ReadFile(path)
	if err == nil && len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("%s is not plain JSON (%v); add cairn by hand", path, err)
		}
		os.WriteFile(path+".bak", b, 0o600)
	} else if v == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	if sub == nil {
		sub = map[string]any{}
	}
	if v == nil {
		delete(sub, "cairn")
	} else {
		sub["cairn"] = v
	}
	m[key] = sub
	out, _ := json.MarshalIndent(m, "", "  ")
	os.MkdirAll(filepath.Dir(path), 0o755)
	return os.WriteFile(path, append(out, '\n'), 0o600)
}

// editTOML adds or removes a [mcp_servers.cairn] table.
func editTOML(path, cairn string, remove bool) error {
	b, _ := os.ReadFile(path)
	s := string(b)
	if len(b) > 0 {
		os.WriteFile(path+".bak", b, 0o600)
	}
	// Drop an existing table (up to the next table header).
	if i := strings.Index(s, "[mcp_servers.cairn]"); i >= 0 {
		end := len(s)
		if j := strings.Index(s[i+1:], "\n["); j >= 0 {
			end = i + 1 + j + 1
		}
		s = strings.TrimRight(s[:i], "\n") + "\n" + s[end:]
		s = strings.TrimLeft(s, "\n")
	}
	if !remove {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		if s != "" {
			s += "\n"
		}
		s += fmt.Sprintf("[mcp_servers.cairn]\ncommand = %q\nargs = [\"mcp\"]\nstartup_timeout_sec = 20\ntool_timeout_sec = 1800\n", cairn)
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	return os.WriteFile(path, []byte(s), 0o600)
}
