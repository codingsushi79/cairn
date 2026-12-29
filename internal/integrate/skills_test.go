package integrate

import (
	"os"
	"strings"
	"testing"
)

func TestSkillInstallIsIdempotentAndKeepsUserContent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	gem := home(".gemini", "GEMINI.md")
	os.MkdirAll(home(".gemini"), 0o755)
	os.WriteFile(gem, []byte("# mine\nkeep this\n"), 0o644)
	for i := 0; i < 3; i++ {
		for _, n := range []string{"claude", "codex", "opencode", "gemini", "cursor"} {
			if _, err := installSkill(n); err != nil {
				t.Fatal(n, err)
			}
		}
	}
	b, _ := os.ReadFile(gem)
	if strings.Count(string(b), blockStart) != 1 || !strings.Contains(string(b), "keep this") {
		t.Fatalf("GEMINI.md = %q", b)
	}
	if _, err := os.Stat(home(".claude", "skills", "cairn", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"claude", "codex", "opencode", "gemini", "cursor"} {
		removeSkill(n)
	}
	b, _ = os.ReadFile(gem)
	if strings.TrimSpace(string(b)) != "# mine\nkeep this" {
		t.Fatalf("after remove: %q", b)
	}
	if _, err := os.Stat(home(".claude", "skills", "cairn")); err == nil {
		t.Fatal("skill dir remains")
	}
}
