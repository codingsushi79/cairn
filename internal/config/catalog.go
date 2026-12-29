package config

import (
	"regexp"
	"strconv"
	"strings"
)

type Tier int

const (
	TierFast Tier = iota
	TierBalanced
	TierStrong
	// TierMax is for usage-billed premium models (for example Claude Fable).
	// It is never picked unless routing.premium is on.
	TierMax
)

func (t Tier) String() string {
	switch t {
	case TierFast:
		return "fast"
	case TierStrong:
		return "strong"
	case TierMax:
		return "max"
	default:
		return "balanced"
	}
}

func ParseTier(s string) (Tier, bool) {
	switch strings.ToLower(s) {
	case "fast", "haiku", "small", "cheap":
		return TierFast, true
	case "balanced", "sonnet", "medium", "default":
		return TierBalanced, true
	case "strong", "opus", "large", "smart", "best":
		return TierStrong, true
	case "max", "fable", "premium", "usage":
		return TierMax, true
	}
	return TierBalanced, false
}

// ModelInfo describes one model. Prices are USD per million tokens; zero
// means unknown (or free, for local models).
type ModelInfo struct {
	ID        string  `json:"id"` // provider/model
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	Tier      Tier    `json:"tier"`
	In        float64 `json:"in,omitempty"`
	Out       float64 `json:"out,omitempty"`
	CacheRead float64 `json:"cache_read,omitempty"`
	Context   int64   `json:"context,omitempty"`
	Local     bool    `json:"local,omitempty"`
	Agentic   bool    `json:"agentic,omitempty"` // external CLI agent
	Premium   bool    `json:"premium,omitempty"` // usage-billed; only routed to when routing.premium is on
	Source    string  `json:"source,omitempty"`  // "catalog" | "discovered" | "config"
}

func (m ModelInfo) Priced() bool { return m.In > 0 || m.Out > 0 }

// Cost of a request in USD.
func (m ModelInfo) Cost(in, out, cacheRead, cacheWrite int64) float64 {
	cr := m.CacheRead
	if cr == 0 {
		cr = m.In * 0.1
	}
	return (float64(in)*m.In + float64(out)*m.Out + float64(cacheRead)*cr + float64(cacheWrite)*m.In*1.25) / 1e6
}

// builtinCatalog lists well-known models with tiers and list prices. For
// OpenAI-compatible providers, discovery (GET /models) filters this list to
// what the account can actually use and adds anything else it finds.
var builtinCatalog = []ModelInfo{
	{Provider: "anthropic", Model: "claude-haiku-5-5", Tier: TierFast, In: 0.10, Out: 0.50, CacheRead: 0.01, Context: 1_000_000},
	{Provider: "anthropic", Model: "claude-sonnet-5-5", Tier: TierBalanced, In: 2, Out: 10, CacheRead: 0.10, Context: 1_000_000},
	{Provider: "anthropic", Model: "claude-opus-5-5", Tier: TierStrong, In: 4, Out: 20, CacheRead: 0.20, Context: 1_000_000},

	{Provider: "anthropic", Model: "claude-fable-5-2", Tier: TierMax, Premium: true, In: 8, Out: 40, CacheRead: 0.20, Context: 1_000_000},

	{Provider: "openai", Model: "gpt-5.4-nano", Tier: TierFast, In: 0.20, Out: 1.25, Context: 400_000},
	{Provider: "openai", Model: "gpt-5.4-mini", Tier: TierBalanced, In: 0.75, Out: 4.50, Context: 400_000},
	{Provider: "openai", Model: "gpt-5.5", Tier: TierStrong, In: 5, Out: 30, Context: 400_000},
	{Provider: "openai", Model: "gpt-5-nano", Tier: TierFast, In: 0.05, Out: 0.40, Context: 400_000},
	{Provider: "openai", Model: "gpt-5-mini", Tier: TierBalanced, In: 0.25, Out: 2, Context: 400_000},

	{Provider: "gemini", Model: "gemini-3.5-flash-lite", Tier: TierFast, In: 0.30, Out: 2.50, Context: 1_000_000},
	{Provider: "gemini", Model: "gemini-3.8-flash", Tier: TierBalanced, In: 0.75, Out: 3.75, Context: 1_000_000},
	{Provider: "gemini", Model: "gemini-3.1-pro-preview", Tier: TierStrong, In: 2, Out: 12, Context: 1_000_000},

	{Provider: "openrouter", Model: "anthropic/claude-haiku-5-5", Tier: TierFast, In: 0.10, Out: 0.50, Context: 1_000_000},
	{Provider: "openrouter", Model: "anthropic/claude-sonnet-5-5", Tier: TierBalanced, In: 2, Out: 10, Context: 1_000_000},
	{Provider: "openrouter", Model: "anthropic/claude-opus-5-5", Tier: TierStrong, In: 4, Out: 20, Context: 1_000_000},
}

var nonChat = regexp.MustCompile(`(?i)(embed|whisper|tts|dall-e|image|audio|moderation|realtime|transcri|search-|-search|rerank|guard|veo|imagen|aqa|vision-preview|davinci|babbage|computer-use|codex-mini-latest|sora|clip|speech|native-audio|robotics)`)

var paramSize = regexp.MustCompile(`(?i)(?:^|[^0-9.])(\d+(?:\.\d+)?)b(?:$|[^a-z])`)

// GuessTier classifies a model by its name (and parameter count for local
// models) when it is not in the catalog.
func GuessTier(name string, paramsB float64) Tier {
	n := strings.ToLower(name)
	if paramsB == 0 {
		if m := paramSize.FindStringSubmatch(n); m != nil {
			paramsB, _ = strconv.ParseFloat(m[1], 64)
		}
	}
	switch {
	case strings.Contains(n, "nano"), strings.Contains(n, "lite"), strings.Contains(n, "haiku"),
		strings.Contains(n, "tiny"), strings.Contains(n, "small"), strings.Contains(n, "instant"):
		return TierFast
	case strings.Contains(n, "opus"), strings.Contains(n, "-pro"), strings.Contains(n, "large"),
		strings.Contains(n, "ultra"), strings.Contains(n, "reasoner"), strings.Contains(n, "fable"),
		strings.Contains(n, "-max"):
		return TierStrong
	}
	if paramsB > 0 {
		switch {
		case paramsB <= 9:
			return TierFast
		case paramsB <= 40:
			return TierBalanced
		default:
			return TierStrong
		}
	}
	return TierBalanced
}

func IsChatModel(name string) bool { return !nonChat.MatchString(name) }
