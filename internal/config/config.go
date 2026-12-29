// Package config loads settings, detects available AI backends and keeps
// the model catalog.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/codingsushi79/cairn/internal/llm"
)

type ProviderConfig struct {
	Type      string            `json:"type"` // "anthropic" | "openai"
	BaseURL   string            `json:"base_url,omitempty"`
	APIKey    string            `json:"api_key,omitempty"`
	APIKeyEnv string            `json:"api_key_env,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Local     bool              `json:"local,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
}

type RoutingConfig struct {
	// Explicit model per tier, e.g. "anthropic/claude-haiku-5-5". Empty = auto.
	Fast     string `json:"fast,omitempty"`
	Balanced string `json:"balanced,omitempty"`
	Strong   string `json:"strong,omitempty"`
	// Max is the usage-billed premium model (default claude-fable-5-2).
	Max string `json:"max,omitempty"`
	// Premium lets the router use usage-billed models for the hardest work.
	// Off by default because these bill against cloud credits.
	Premium bool `json:"premium,omitempty"`
	// Provider preference order when several can serve a tier.
	Prefer []string `json:"prefer,omitempty"`
	// Use local models (Ollama, LM Studio) for the fast tier when present.
	LocalFirst bool `json:"local_first,omitempty"`
	// Compact the conversation when a request's input passes this many tokens.
	CompactAt int64 `json:"compact_at,omitempty"`
}

type Config struct {
	Providers      map[string]ProviderConfig `json:"providers,omitempty"`
	Models         []ModelInfo               `json:"models,omitempty"`
	CLIs           []llm.CLISpec             `json:"clis,omitempty"`
	Routing        RoutingConfig             `json:"routing"`
	PermissionMode string                    `json:"permission_mode,omitempty"`
	// Default model ("auto", a tier name, or provider/model).
	Model string `json:"model,omitempty"`
	// MCP servers whose tools cairn's agents can use.
	MCPServers map[string]MCPServer `json:"mcp_servers,omitempty"`
	// Hooks run shell commands after edits or turns.
	Hooks  []Hook       `json:"hooks,omitempty"`
	Budget BudgetConfig `json:"budget,omitempty"`

	// From the project directory (.cairn/config.json, .mcp.json): only used
	// once the user trusts the project.
	ProjectMCP   map[string]MCPServer `json:"-"`
	ProjectHooks []Hook               `json:"-"`
}

// MCPServer is a stdio (Command) or HTTP (URL) MCP server.
type MCPServer struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Trusted servers' tools run without asking.
	Trusted  bool `json:"trusted,omitempty"`
	Disabled bool `json:"disabled,omitempty"`
}

// Hook runs Run (via sh -c) on an event:
//   - "after_edit": after a file is written or edited; {file} is its path.
//     Match is an optional glob on the file name (e.g. "*.go").
//   - "after_turn": when the agent finishes a turn that changed files.
//
// A non-zero exit is reported to the model so it can fix the problem.
type Hook struct {
	On    string `json:"on"`
	Match string `json:"match,omitempty"`
	Run   string `json:"run"`
	// Timeout in seconds (default 60).
	Timeout int `json:"timeout,omitempty"`
}

// BudgetConfig caps spending in US dollars (0 = no cap).
type BudgetConfig struct {
	Session float64 `json:"session,omitempty"`
	Daily   float64 `json:"daily,omitempty"`
}

func ConfigDir() string {
	if d := os.Getenv("CAIRN_CONFIG_DIR"); d != "" {
		return d
	}
	if d, err := os.UserConfigDir(); err == nil && os.Getenv("XDG_CONFIG_HOME") == "" {
		// Prefer ~/.config on macOS too, as most CLIs do.
		home, _ := os.UserHomeDir()
		if home != "" {
			return filepath.Join(home, ".config", "cairn")
		}
		return filepath.Join(d, "cairn")
	}
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "cairn")
}

func DataDir() string {
	if d := os.Getenv("CAIRN_DATA_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "cairn")
}

func CacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "cairn")
	}
	return filepath.Join(DataDir(), "cache")
}

// Load merges ~/.config/cairn/config.json with ./.cairn/config.json.
func Load(cwd string) (*Config, error) {
	cfg := &Config{Providers: map[string]ProviderConfig{}, MCPServers: map[string]MCPServer{}, ProjectMCP: map[string]MCPServer{}}
	for i, p := range []string{filepath.Join(ConfigDir(), "config.json"), filepath.Join(cwd, ".cairn", "config.json")} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var c Config
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, &os.PathError{Op: "parse", Path: p, Err: err}
		}
		if i == 1 {
			// Project files can't run commands until trusted.
			for k, v := range c.MCPServers {
				cfg.ProjectMCP[k] = v
			}
			cfg.ProjectHooks = append(cfg.ProjectHooks, c.Hooks...)
			c.MCPServers, c.Hooks = nil, nil
		}
		merge(cfg, &c)
	}
	// Claude Code-style project MCP file.
	if b, err := os.ReadFile(filepath.Join(cwd, ".mcp.json")); err == nil {
		var f struct {
			MCPServers map[string]MCPServer `json:"mcpServers"`
		}
		if json.Unmarshal(b, &f) == nil {
			for k, v := range f.MCPServers {
				if _, dup := cfg.ProjectMCP[k]; !dup {
					cfg.ProjectMCP[k] = v
				}
			}
		}
	}
	if cfg.Routing.CompactAt == 0 {
		cfg.Routing.CompactAt = 140_000
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = "ask"
	}
	return cfg, nil
}

func merge(dst, src *Config) {
	for k, v := range src.Providers {
		dst.Providers[k] = v
	}
	dst.Models = append(dst.Models, src.Models...)
	dst.CLIs = append(dst.CLIs, src.CLIs...)
	r := src.Routing
	if r.Fast != "" {
		dst.Routing.Fast = r.Fast
	}
	if r.Balanced != "" {
		dst.Routing.Balanced = r.Balanced
	}
	if r.Strong != "" {
		dst.Routing.Strong = r.Strong
	}
	if r.Max != "" {
		dst.Routing.Max = r.Max
	}
	if r.Premium {
		dst.Routing.Premium = true
	}
	if len(r.Prefer) > 0 {
		dst.Routing.Prefer = r.Prefer
	}
	if r.LocalFirst {
		dst.Routing.LocalFirst = true
	}
	if r.CompactAt != 0 {
		dst.Routing.CompactAt = r.CompactAt
	}
	if src.PermissionMode != "" {
		dst.PermissionMode = src.PermissionMode
	}
	for k, v := range src.MCPServers {
		dst.MCPServers[k] = v
	}
	dst.Hooks = append(dst.Hooks, src.Hooks...)
	if src.Budget.Session != 0 {
		dst.Budget.Session = src.Budget.Session
	}
	if src.Budget.Daily != 0 {
		dst.Budget.Daily = src.Budget.Daily
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
}

// WriteDefault creates a commented starter config if none exists.
func WriteDefault() (string, error) {
	p := filepath.Join(ConfigDir(), "config.json")
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	def := Config{
		Model:          "auto",
		PermissionMode: "ask",
		Routing:        RoutingConfig{Prefer: []string{"anthropic", "openai", "gemini", "openrouter", "ollama"}, CompactAt: 140000},
		Providers: map[string]ProviderConfig{
			"my-server": {Type: "openai", BaseURL: "http://localhost:8000/v1", APIKeyEnv: "MY_SERVER_KEY", Local: true, Disabled: true},
		},
	}
	b, _ := json.MarshalIndent(def, "", "  ")
	return p, os.WriteFile(p, b, 0o644)
}

// trustFile lists project directories whose hooks and MCP servers may run.
func trustFile() string { return filepath.Join(DataDir(), "trusted.json") }

// Trusted reports whether the user trusted the project at dir.
func Trusted(dir string) bool {
	var list []string
	b, _ := os.ReadFile(trustFile())
	json.Unmarshal(b, &list)
	for _, d := range list {
		if d == dir {
			return true
		}
	}
	return false
}

// Trust records that the project at dir may run its hooks and MCP servers.
func Trust(dir string) error {
	if Trusted(dir) {
		return nil
	}
	var list []string
	b, _ := os.ReadFile(trustFile())
	json.Unmarshal(b, &list)
	list = append(list, dir)
	out, _ := json.MarshalIndent(list, "", "  ")
	os.MkdirAll(DataDir(), 0o755)
	return os.WriteFile(trustFile(), out, 0o600)
}

// ActiveMCP returns the MCP servers to start for dir.
func (c *Config) ActiveMCP(dir string) map[string]MCPServer {
	out := map[string]MCPServer{}
	if len(c.ProjectMCP) > 0 && Trusted(dir) {
		for k, v := range c.ProjectMCP {
			out[k] = v
		}
	}
	for k, v := range c.MCPServers {
		out[k] = v
	}
	for k, v := range out {
		if v.Disabled {
			delete(out, k)
		}
	}
	return out
}

// ActiveHooks returns the hooks that apply in dir.
func (c *Config) ActiveHooks(dir string) []Hook {
	h := append([]Hook{}, c.Hooks...)
	if len(c.ProjectHooks) > 0 && Trusted(dir) {
		h = append(h, c.ProjectHooks...)
	}
	return h
}

// SetUserRouting persists one routing option in the user config file,
// keeping every other setting as it is.
func SetUserRouting(key string, val any) error {
	path := filepath.Join(ConfigDir(), "config.json")
	doc := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &doc); err != nil {
			return &os.PathError{Op: "parse", Path: path, Err: err}
		}
	}
	routing, _ := doc["routing"].(map[string]any)
	if routing == nil {
		routing = map[string]any{}
	}
	routing[key] = val
	doc["routing"] = routing
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
