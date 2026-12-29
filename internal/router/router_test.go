package router

import (
	"testing"

	"github.com/codingsushi79/cairn/internal/config"
)

func TestClassify(t *testing.T) {
	strong := config.TierStrong
	cases := []struct {
		prompt string
		prev   *config.Tier
		fails  int
		want   config.Tier
	}{
		{"what does this repo do?", nil, 0, config.TierFast},
		{"fix the typo in README", nil, 0, config.TierFast},
		{"where is the config loaded?", nil, 0, config.TierFast},
		{"add a --verbose flag to the CLI that prints debug logs", nil, 0, config.TierBalanced},
		{"write unit tests for the parser module", nil, 0, config.TierBalanced},
		{"refactor the storage layer to support concurrent writers without a global lock", nil, 0, config.TierStrong},
		{"design the architecture for a plugin system and migrate the existing commands", nil, 0, config.TierStrong},
		{"it's still broken, the test fails the same way", nil, 0, config.TierStrong},
		{"yes, do it", &strong, 0, config.TierStrong},
		{"update the error message", nil, 4, config.TierBalanced},
		{"panic: runtime error: index out of range [3] with length 3\n\ngoroutine 1 [running]:\nmain.main()\n\tmain.go:12 — fix this", nil, 0, config.TierStrong},
	}
	for _, c := range cases {
		got, why := Classify(c.prompt, Signals{PrevTier: c.prev, PrevFailures: c.fails})
		if got != c.want {
			t.Errorf("Classify(%q) = %s (%s), want %s", c.prompt, got, why, c.want)
		}
	}
}

func TestPremiumRouting(t *testing.T) {
	// Route only reaches the premium tier when routing.premium is on, the
	// task scores as very hard, and a premium model exists.
	prompt := "architect and migrate the entire distributed system, refactor the concurrent scheduler, investigate the race condition and deadlock, optimize performance across all services end-to-end, and prove correctness of the algorithm. error: deadlock detected"
	_, _, score := classify(prompt, Signals{})
	if score < maxScore {
		t.Fatalf("test prompt scored %d, want >= %d", score, maxScore)
	}
	if tier, _ := Classify(prompt, Signals{}); tier == config.TierMax {
		t.Fatal("Classify must never return the max tier on its own")
	}
	if got := EffortFor(config.TierMax); got != EffortFor(config.TierStrong) {
		t.Errorf("max effort = %v, want the strong-tier effort", got)
	}
	if tier, ok := config.ParseTier("fable"); !ok || tier != config.TierMax {
		t.Errorf("ParseTier(fable) = %v, %v", tier, ok)
	}
}
