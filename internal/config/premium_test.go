package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSetUserRoutingKeepsOtherSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CAIRN_CONFIG_DIR", dir)
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"model":"auto","routing":{"fast":"anthropic/claude-haiku-5-5"},"budget":{"daily":5}}`), 0o644)
	if err := SetUserRouting("premium", true); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	r := got["routing"].(map[string]any)
	if r["premium"] != true || r["fast"] != "anthropic/claude-haiku-5-5" {
		t.Errorf("routing = %v", r)
	}
	if got["model"] != "auto" || got["budget"] == nil {
		t.Errorf("other settings lost: %v", got)
	}
}

func TestFableIsPremiumMaxTier(t *testing.T) {
	for _, m := range builtinCatalog {
		if m.Model == "claude-fable-5-2" {
			if !m.Premium || m.Tier != TierMax || m.In != 8 || m.Out != 40 {
				t.Errorf("fable catalog entry = %+v", m)
			}
			return
		}
	}
	t.Fatal("claude-fable-5-2 missing from catalog")
}
