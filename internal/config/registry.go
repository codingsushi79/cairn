package config

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/llm"
)

// knownAPI is a built-in hosted provider detected by environment variable.
type knownAPI struct {
	Name    string
	Type    string
	BaseURL string
	Envs    []string
}

var knownAPIs = []knownAPI{
	{"anthropic", "anthropic", "", []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}},
	{"openai", "openai", "https://api.openai.com/v1", []string{"OPENAI_API_KEY"}},
	{"gemini", "openai", "https://generativelanguage.googleapis.com/v1beta/openai", []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
	{"openrouter", "openai", "https://openrouter.ai/api/v1", []string{"OPENROUTER_API_KEY"}},
	{"groq", "openai", "https://api.groq.com/openai/v1", []string{"GROQ_API_KEY"}},
	{"deepseek", "openai", "https://api.deepseek.com/v1", []string{"DEEPSEEK_API_KEY"}},
	{"xai", "openai", "https://api.x.ai/v1", []string{"XAI_API_KEY"}},
	{"mistral", "openai", "https://api.mistral.ai/v1", []string{"MISTRAL_API_KEY"}},
	{"together", "openai", "https://api.together.xyz/v1", []string{"TOGETHER_API_KEY"}},
	{"cerebras", "openai", "https://api.cerebras.ai/v1", []string{"CEREBRAS_API_KEY"}},
}

// cliTiers maps CLI model aliases to tiers, so routing works even when an
// installed CLI is the only backend.
var cliTiers = map[string][]ModelInfo{
	"claude-cli": {{Model: "haiku", Tier: TierFast}, {Model: "sonnet", Tier: TierBalanced}, {Model: "opus", Tier: TierStrong}},
}

// Providers whose model lists are too large to route over automatically;
// only catalog or configured models from them are used for routing.
var hugeCatalogs = map[string]bool{"openrouter": true, "together": true}

type ProviderStatus struct {
	Name   string
	Kind   string // api | local | cli
	Detail string
	OK     bool
}

// Registry holds live providers and the model list.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]llm.Provider
	models    []ModelInfo
	Status    []ProviderStatus
	cfg       *Config
	discover  map[string]*llm.OpenAICompat
}

func (r *Registry) Provider(name string) llm.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.providers[name]
}

func (r *Registry) Models() []ModelInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ModelInfo(nil), r.models...)
}

// HasPremium reports whether a usage-billed model (billed to cloud credits)
// is available, whether or not routing to it is switched on.
func (r *Registry) HasPremium() bool {
	for _, m := range r.Models() {
		if m.Premium {
			return true
		}
	}
	return false
}

func (r *Registry) Find(id string) (ModelInfo, bool) {
	for _, m := range r.Models() {
		if m.ID == id || m.Model == id {
			return m, true
		}
	}
	// Allow any model of a known provider ("ollama/foo:latest").
	if p, model, ok := strings.Cut(id, "/"); ok && r.Provider(p) != nil {
		return ModelInfo{ID: id, Provider: p, Model: model, Tier: GuessTier(model, 0), Source: "config"}, true
	}
	return ModelInfo{}, false
}

func anthropicSignedIn() bool {
	home, _ := os.UserHomeDir()
	if home == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(home, ".config", "anthropic"))
	return err == nil
}

func probe(url string) bool {
	c := http.Client{Timeout: 300 * time.Millisecond}
	resp, err := c.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

// Detect builds the registry from env vars, local servers, installed CLIs
// and config. It is fast: network discovery happens in Refresh.
func Detect(cfg *Config) *Registry {
	r := &Registry{providers: map[string]llm.Provider{}, cfg: cfg, discover: map[string]*llm.OpenAICompat{}}

	for _, k := range knownAPIs {
		if pc, ok := cfg.Providers[k.Name]; ok && pc.Disabled {
			continue
		}
		key, env := "", ""
		for _, e := range k.Envs {
			if v := os.Getenv(e); v != "" {
				key, env = v, e
				break
			}
		}
		if k.Name == "anthropic" {
			if key == "" && !anthropicSignedIn() {
				continue
			}
			detail := "via " + env
			if env == "" {
				detail = "via ant auth login"
			}
			// The SDK resolves the key/token/profile itself.
			r.providers[k.Name] = llm.NewAnthropic("", os.Getenv("ANTHROPIC_BASE_URL"))
			r.Status = append(r.Status, ProviderStatus{k.Name, "api", detail, true})
			continue
		}
		if key == "" {
			continue
		}
		p := llm.NewOpenAICompat(k.Name, k.BaseURL, key, nil)
		r.providers[k.Name] = p
		r.discover[k.Name] = p
		r.Status = append(r.Status, ProviderStatus{k.Name, "api", "via " + env, true})
	}

	// Local servers, probed in parallel with a short timeout.
	type local struct{ name, base, probeURL string }
	ollamaHost := os.Getenv("OLLAMA_HOST")
	if ollamaHost == "" {
		ollamaHost = "http://localhost:11434"
	} else if !strings.HasPrefix(ollamaHost, "http") {
		ollamaHost = "http://" + ollamaHost
	}
	locals := []local{
		{"ollama", ollamaHost + "/v1", ollamaHost + "/api/version"},
		{"lmstudio", "http://localhost:1234/v1", "http://localhost:1234/v1/models"},
	}
	up := make([]bool, len(locals))
	var wg sync.WaitGroup
	for i, l := range locals {
		if pc, ok := cfg.Providers[l.name]; ok && pc.Disabled {
			continue
		}
		wg.Add(1)
		go func(i int, u string) { defer wg.Done(); up[i] = probe(u) }(i, l.probeURL)
	}
	wg.Wait()
	for i, l := range locals {
		if !up[i] {
			continue
		}
		p := llm.NewOpenAICompat(l.name, l.base, "", nil)
		r.providers[l.name] = p
		r.discover[l.name] = p
		r.Status = append(r.Status, ProviderStatus{l.name, "local", strings.TrimSuffix(l.base, "/v1"), true})
	}

	// Custom providers from config.
	for name, pc := range cfg.Providers {
		if pc.Disabled || r.providers[name] != nil || pc.BaseURL == "" && pc.Type != "anthropic" {
			continue
		}
		key := pc.APIKey
		if pc.APIKeyEnv != "" {
			key = os.Getenv(pc.APIKeyEnv)
		}
		if pc.Type == "anthropic" {
			r.providers[name] = llm.NewAnthropic(key, pc.BaseURL)
		} else {
			p := llm.NewOpenAICompat(name, pc.BaseURL, key, pc.Headers)
			r.providers[name] = p
			r.discover[name] = p
		}
		kind := "api"
		if pc.Local {
			kind = "local"
		}
		r.Status = append(r.Status, ProviderStatus{name, kind, pc.BaseURL, true})
	}

	// Installed AI CLIs (never from inside a CLI that cairn started).
	specs := append(append([]llm.CLISpec{}, llm.KnownCLIs...), cfg.CLIs...)
	if llm.Depth() > 0 {
		specs = nil
	}
	for _, s := range specs {
		if pc, ok := cfg.Providers[s.Name]; ok && pc.Disabled {
			continue
		}
		path, err := exec.LookPath(s.Bin)
		if err != nil {
			continue
		}
		r.providers[s.Name] = llm.NewCLIAgent(s)
		r.Status = append(r.Status, ProviderStatus{s.Name, "cli", path, true})
	}

	r.rebuild(r.loadCache())
	return r
}

type discoveryCache struct {
	At     time.Time                    `json:"at"`
	Models map[string][]discoveredModel `json:"models"`
}

type discoveredModel struct {
	ID      string  `json:"id"`
	ParamsB float64 `json:"params_b,omitempty"`
}

func cachePath() string { return filepath.Join(CacheDir(), "models.json") }

func (r *Registry) loadCache() map[string][]discoveredModel {
	b, err := os.ReadFile(cachePath())
	if err != nil {
		return nil
	}
	var c discoveryCache
	if json.Unmarshal(b, &c) != nil {
		return nil
	}
	return c.Models
}

func CacheExists() bool {
	_, err := os.Stat(cachePath())
	return err == nil
}

// CacheFresh reports whether discovery ran recently.
func CacheFresh() bool {
	st, err := os.Stat(cachePath())
	return err == nil && time.Since(st.ModTime()) < 12*time.Hour
}

// Refresh queries each OpenAI-compatible provider's model list (and Ollama
// parameter sizes) and rebuilds the model table. Safe to run in background.
func (r *Registry) Refresh(ctx context.Context) error {
	found := map[string][]discoveredModel{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, p := range r.discover {
		wg.Add(1)
		go func(name string, p *llm.OpenAICompat) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			ids, err := p.ListModels(cctx)
			if err != nil {
				return
			}
			sizes := map[string]float64{}
			if name == "ollama" {
				sizes = ollamaSizes(cctx)
			}
			var list []discoveredModel
			for _, id := range ids {
				list = append(list, discoveredModel{ID: id, ParamsB: sizes[id]})
			}
			mu.Lock()
			found[name] = list
			mu.Unlock()
		}(name, p)
	}
	wg.Wait()
	// Cache even partial results so an unreachable provider can't slow
	// every startup; a background refresh retries later.
	if len(r.discover) > 0 {
		_ = os.MkdirAll(CacheDir(), 0o755)
		b, _ := json.Marshal(discoveryCache{At: time.Now(), Models: found})
		_ = os.WriteFile(cachePath(), b, 0o644)
	}
	r.rebuild(found)
	return nil
}

func ollamaSizes(ctx context.Context) map[string]float64 {
	host := os.Getenv("OLLAMA_HOST")
	if host == "" {
		host = "http://localhost:11434"
	} else if !strings.HasPrefix(host, "http") {
		host = "http://" + host
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", host+"/api/tags", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var tags struct {
		Models []struct {
			Name    string `json:"name"`
			Details struct {
				ParameterSize string `json:"parameter_size"`
			} `json:"details"`
		} `json:"models"`
	}
	if json.NewDecoder(resp.Body).Decode(&tags) != nil {
		return nil
	}
	out := map[string]float64{}
	for _, m := range tags.Models {
		var f float64
		fmt.Sscanf(strings.TrimSuffix(strings.ToUpper(m.Details.ParameterSize), "B"), "%g", &f)
		if strings.HasSuffix(strings.ToUpper(m.Details.ParameterSize), "M") {
			f = 0.5
		}
		out[m.Name] = f
	}
	return out
}

// rebuild recomputes the model table from catalog, discovery and config.
func (r *Registry) rebuild(found map[string][]discoveredModel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var models []ModelInfo
	seen := map[string]bool{}
	add := func(m ModelInfo) {
		m.ID = m.Provider + "/" + m.Model
		if seen[m.ID] || r.providers[m.Provider] == nil {
			return
		}
		seen[m.ID] = true
		models = append(models, m)
	}
	isLocal := func(p string) bool {
		if p == "ollama" || p == "lmstudio" {
			return true
		}
		return r.cfg.Providers[p].Local
	}

	// Configured models first: they override everything.
	for _, m := range r.cfg.Models {
		m.Source = "config"
		m.Local = m.Local || isLocal(m.Provider)
		add(m)
	}
	for _, m := range builtinCatalog {
		list, discovered := found[m.Provider]
		if discovered && !containsModel(list, m.Model) {
			continue // account doesn't have it (or name retired)
		}
		m.Source = "catalog"
		add(m)
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, prov := range names {
		for _, d := range found[prov] {
			if !IsChatModel(d.ID) {
				continue
			}
			add(ModelInfo{Provider: prov, Model: d.ID, Tier: GuessTier(d.ID, d.ParamsB), Local: isLocal(prov), Source: "discovered"})
		}
	}
	for name, p := range r.providers {
		if !p.Agentic() {
			continue
		}
		if tiers, ok := cliTiers[name]; ok {
			for _, m := range tiers {
				m.Provider, m.Agentic, m.Source = name, true, "cli"
				add(m)
			}
			continue
		}
		add(ModelInfo{Provider: name, Model: "default", Tier: TierStrong, Agentic: true, Source: "cli"})
	}
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].Provider != models[j].Provider {
			return models[i].Provider < models[j].Provider
		}
		return models[i].Tier < models[j].Tier
	})
	r.models = models
}

func containsModel(list []discoveredModel, id string) bool {
	for _, d := range list {
		if d.ID == id {
			return true
		}
	}
	return false
}

// Routable reports whether auto-routing may pick this model.
func (m ModelInfo) Routable() bool {
	if m.Agentic {
		return false // external agents are opt-in (pin or agent definition)
	}
	if m.Source == "discovered" && hugeCatalogs[m.Provider] {
		return false
	}
	return true
}
