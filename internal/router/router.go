// Package router picks the cheapest model that can do a job well.
//
// Every user turn is classified into a tier (fast / balanced / strong) with
// instant local heuristics: no extra model call, so routing adds no latency.
// The model stays fixed for the whole turn so provider prompt caches keep
// hitting across agent-loop iterations. Failures escalate the next turn;
// follow-ups like "yes, do it" stay on the current tier.
package router

import (
	"regexp"
	"sort"
	"strings"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/llm"
)

type Decision struct {
	Model  config.ModelInfo
	Tier   config.Tier
	Effort llm.Effort
	Reason string
}

// Signals carry conversation state into classification.
type Signals struct {
	PrevTier     *config.Tier
	PrevFailures int // tool errors in the previous turn
	Turns        int
}

type Router struct {
	reg *config.Registry
	cfg *config.Config
}

func New(reg *config.Registry, cfg *config.Config) *Router { return &Router{reg: reg, cfg: cfg} }

var (
	strongWords = regexp.MustCompile(`(?i)\b(architect\w*|design\w*|refactor\w*|migrat\w*|rewrite|re-?implement|from scratch|optimi[sz]\w*|performance|concurren\w*|race condition|deadlock|thread[- ]safe|security|vulnerab\w*|root cause|investigat\w*|complex|whole (?:codebase|project|repo)|entire|across (?:the|all)|algorithm\w*|prove|correctness|distributed|scal(?:e|ing|able)|memory leak|plan out|end[- ]to[- ]end)\b`)
	buildWords  = regexp.MustCompile(`(?i)\b(implement\w*|build|create|add (?:a |an )?(?:new )?(?:feature|endpoint|command|page|component|module|service|api)|write (?:a|an|the) (?:\w+ ){0,2}(?:app|service|server|parser|compiler|library|engine|test suite)|(?:write|add) (?:\w+ )?tests?|debug\w*|fix\w*|why (?:does|is|isn't|doesn't|do)|integrat\w*)\b`)
	fastWords   = regexp.MustCompile(`(?i)\b(typo|rename|what(?:'s| is| are| does)|explain (?:this|what)|list|show me|where (?:is|are|do)|find|search|look up|format|lint|docstring|comment|commit message|summari[sz]e|quick(?:ly)?|simple|small|one[- ]liner?|version|how do i (?:run|install|start)|translate|spell|grep|count|which file)\b`)
	troubleRE   = regexp.MustCompile(`(?i)(traceback|panic:|exception|stack ?trace|segfault|error:|undefined is not|cannot read propert|failed with|exit (?:code|status) [1-9])`)
	unhappyRE   = regexp.MustCompile(`(?i)\b(still (?:broken|failing|wrong|not)|doesn'?t work|does not work|not working|didn'?t work|wrong|broke|you (?:missed|forgot)|try again|that'?s not)\b`)
	followRE    = regexp.MustCompile(`(?i)^(?:[\s,.!]*(?:y|yes|yep|yeah|ok|okay|sure|go|go ahead|do it|continue|proceed|sounds good|lgtm|please(?: do)?|next|keep going|thanks|great|perfect))+[\s,.!]*$`)
	fileRefRE   = regexp.MustCompile(`@[\w./-]+`)
)

// Unhappy reports whether a prompt says the last attempt failed.
func Unhappy(prompt string) bool { return unhappyRE.MatchString(prompt) }

// Classify scores a prompt into a tier, explaining why. It never returns
// TierMax; Route upgrades the hardest strong work when premium is on.
func Classify(prompt string, sig Signals) (config.Tier, string) {
	t, why, _ := classify(prompt, sig)
	return t, why
}

// maxScore is the score at which premium models take over from strong ones.
const maxScore = 7

func classify(prompt string, sig Signals) (config.Tier, string, int) {
	if sig.PrevTier != nil && followRE.MatchString(prompt) {
		return *sig.PrevTier, "follow-up, same tier", 0
	}
	score := 0
	var why []string
	words := len(strings.Fields(prompt))

	if n := len(strongWords.FindAllString(prompt, 3)); n > 0 {
		score += 3 + n - 1
		why = append(why, "hard task")
	}
	if buildWords.MatchString(prompt) {
		score++
		why = append(why, "coding task")
	}
	if fastWords.MatchString(prompt) {
		score -= 2
		why = append(why, "lookup")
	}
	if troubleRE.MatchString(prompt) {
		score += 2
		why = append(why, "error trace")
	}
	switch {
	case words > 250:
		score += 2
		why = append(why, "long spec")
	case words > 80:
		score++
	case words <= 12 && !buildWords.MatchString(prompt):
		score--
		if len(why) == 0 {
			why = append(why, "short question")
		}
	}
	if n := len(fileRefRE.FindAllString(prompt, -1)); n > 2 {
		score += n - 2
		why = append(why, "multi-file")
	}
	if strings.Count(prompt, "```") >= 2 {
		score++
	}
	if unhappyRE.MatchString(prompt) {
		score += 4
		why = append(why, "escalating after failure")
	} else if sig.PrevFailures >= 3 {
		score += 2
		why = append(why, "previous turn struggled")
	}

	tier := config.TierBalanced
	switch {
	case score <= -1:
		tier = config.TierFast
	case score >= 3:
		tier = config.TierStrong
	}
	if len(why) == 0 {
		why = append(why, "general")
	}
	return tier, strings.Join(dedupe(why), ", "), score
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func EffortFor(t config.Tier) llm.Effort {
	switch t {
	case config.TierFast:
		return llm.EffortLow
	case config.TierStrong, config.TierMax:
		return llm.EffortHigh
	}
	return llm.EffortMedium
}

// Route classifies the prompt and resolves a model.
func (r *Router) Route(prompt string, sig Signals) (Decision, bool) {
	tier, why, score := classify(prompt, sig)
	if r.cfg.Routing.Premium && tier == config.TierStrong && (score >= maxScore ||
		(sig.PrevTier != nil && *sig.PrevTier >= config.TierStrong && Unhappy(prompt))) {
		tier = config.TierMax
		why += ", premium model"
	}
	m, ok := r.ForTier(tier)
	if !ok {
		return Decision{}, false
	}
	if m.Tier != tier && tier == config.TierMax {
		// No premium model is available: plain strong routing.
		tier = config.TierStrong
		why = strings.TrimSuffix(why, ", premium model")
	}
	return Decision{Model: m, Tier: tier, Effort: EffortFor(tier), Reason: why}, true
}

// ForTier picks the best available model for a tier, falling back to the
// nearest tier (preferring stronger) if nothing serves it exactly.
func (r *Router) ForTier(t config.Tier) (config.ModelInfo, bool) {
	explicit := map[config.Tier]string{
		config.TierFast: r.cfg.Routing.Fast, config.TierBalanced: r.cfg.Routing.Balanced, config.TierStrong: r.cfg.Routing.Strong,
		config.TierMax: r.cfg.Routing.Max,
	}[t]
	if explicit != "" {
		if m, ok := r.reg.Find(explicit); ok {
			m.Tier = t
			return m, true
		}
	}
	order := []config.Tier{t}
	switch t {
	case config.TierFast:
		order = append(order, config.TierBalanced, config.TierStrong)
	case config.TierBalanced:
		order = append(order, config.TierStrong, config.TierFast)
	case config.TierStrong:
		order = append(order, config.TierBalanced, config.TierFast)
	case config.TierMax:
		if !r.cfg.Routing.Premium {
			return config.ModelInfo{}, false
		}
		order = append(order, config.TierStrong, config.TierBalanced, config.TierFast)
	}
	for _, want := range order {
		if c := r.candidates(want); len(c) > 0 {
			return c[0], true
		}
	}
	// No API or local model: fall back to installed AI CLI agents.
	for _, want := range order {
		for _, m := range r.reg.Models() {
			if m.Agentic && m.Tier == want {
				return m, true
			}
		}
	}
	return config.ModelInfo{}, false
}

func (r *Router) providerRank(p string) int {
	for i, x := range r.cfg.Routing.Prefer {
		if x == p {
			return i
		}
	}
	def := []string{"anthropic", "openai", "gemini", "openrouter", "deepseek", "xai", "mistral", "groq", "together", "cerebras"}
	for i, x := range def {
		if x == p {
			return 100 + i
		}
	}
	return 200
}

func sourceRank(s string) int {
	switch s {
	case "config":
		return 0
	case "catalog":
		return 1
	}
	return 2
}

var codeHint = regexp.MustCompile(`(?i)coder|code|devstral|codestral`)

func (r *Router) candidates(t config.Tier) []config.ModelInfo {
	var out []config.ModelInfo
	hasCloud := false
	for _, m := range r.reg.Models() {
		if m.Routable() && !m.Local {
			hasCloud = true
		}
	}
	for _, m := range r.reg.Models() {
		if !m.Routable() || m.Tier != t {
			continue
		}
		if m.Premium && !r.cfg.Routing.Premium {
			continue
		}
		// Local models serve strong/balanced work only if no cloud model
		// exists, and fast work when local_first is on.
		if m.Local && hasCloud && !(t == config.TierFast && r.cfg.Routing.LocalFirst) {
			continue
		}
		out = append(out, m)
	}
	localFirst := r.cfg.Routing.LocalFirst && t == config.TierFast
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if localFirst && a.Local != b.Local {
			return a.Local
		}
		if ra, rb := r.providerRank(a.Provider), r.providerRank(b.Provider); ra != rb {
			return ra < rb
		}
		if sa, sb := sourceRank(a.Source), sourceRank(b.Source); sa != sb {
			return sa < sb
		}
		if ca, cb := codeHint.MatchString(a.Model), codeHint.MatchString(b.Model); ca != cb {
			return ca
		}
		return a.Model > b.Model // newer versions usually sort higher
	})
	return out
}

// Table returns the current tier -> model mapping for display.
func (r *Router) Table() map[config.Tier]config.ModelInfo {
	out := map[config.Tier]config.ModelInfo{}
	for _, t := range []config.Tier{config.TierFast, config.TierBalanced, config.TierStrong} {
		if m, ok := r.ForTier(t); ok {
			out[t] = m
		}
	}
	if m, ok := r.ForTier(config.TierMax); ok && m.Tier == config.TierMax {
		out[config.TierMax] = m
	}
	return out
}
