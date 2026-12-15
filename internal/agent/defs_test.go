package agent

import (
	"testing"

	"github.com/codingsushi79/cairn/internal/config"
)

func TestParseDef(t *testing.T) {
	src := `---
name: test-writer
description: Writes tests
tools: Read, Grep, Glob, Write, Bash
model: haiku
---
You write tests.`
	d, err := ParseDef(src, "x.md")
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "test-writer" || d.Prompt != "You write tests." || d.Tier == nil || *d.Tier != config.TierFast {
		t.Fatalf("%+v", d)
	}
	want := []string{"read_file", "grep", "glob", "write_file", "bash"}
	for i, w := range want {
		if d.Tools[i] != w {
			t.Fatalf("tools = %v", d.Tools)
		}
	}
	d, _ = ParseDef("---\nname: x\nmodel: ollama/qwen3:8b\n---\nhi", "x.md")
	if d.Model != "ollama/qwen3:8b" || d.Tier != nil {
		t.Fatalf("%+v", d)
	}
}
