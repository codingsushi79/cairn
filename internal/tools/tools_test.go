package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, env *Env, name string, in any) Result {
	t.Helper()
	b, _ := json.Marshal(in)
	tool := Builtin()[name]
	if err := ValidateInput(tool, b); err != nil {
		t.Fatalf("%s: invalid input: %v", name, err)
	}
	return tool.Run(context.Background(), env, b)
}

func TestEditFlow(t *testing.T) {
	dir := t.TempDir()
	env := NewEnv(dir)
	r := run(t, env, "write_file", map[string]any{"path": "a/b.txt", "content": "one\ntwo\nthree\n"})
	if r.IsError {
		t.Fatal(r.Content)
	}
	r = run(t, env, "edit_file", map[string]any{"path": "a/b.txt", "old_string": "two", "new_string": "TWO"})
	if r.IsError || !strings.Contains(r.Diff, "-two") || !strings.Contains(r.Diff, "+TWO") {
		t.Fatalf("edit: %+v", r)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "a/b.txt"))
	if string(b) != "one\nTWO\nthree\n" {
		t.Fatalf("content = %q", b)
	}
	// ambiguous
	run(t, env, "write_file", map[string]any{"path": "c.txt", "content": "x\nx\n"})
	if r := run(t, env, "edit_file", map[string]any{"path": "c.txt", "old_string": "x", "new_string": "y"}); !r.IsError {
		t.Fatal("expected ambiguity error")
	}
	if r := run(t, env, "edit_file", map[string]any{"path": "c.txt", "old_string": "x", "new_string": "y", "replace_all": true}); r.IsError {
		t.Fatal(r.Content)
	}
	// not found
	if r := run(t, env, "edit_file", map[string]any{"path": "c.txt", "old_string": "zzz", "new_string": "y"}); !r.IsError {
		t.Fatal("expected not found")
	}
	r = run(t, env, "read_file", map[string]any{"path": "a/b.txt", "offset": 2, "limit": 1})
	if !strings.Contains(r.Content, "2→TWO") || strings.Contains(r.Content, "three") {
		t.Fatalf("read: %q", r.Content)
	}
}

func TestGlobGrep(t *testing.T) {
	dir := t.TempDir()
	env := NewEnv(dir)
	os.MkdirAll(filepath.Join(dir, "src/x"), 0o755)
	os.MkdirAll(filepath.Join(dir, "node_modules/p"), 0o755)
	os.WriteFile(filepath.Join(dir, "src/x/main.go"), []byte("package main\nfunc Hello() {}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "src/util.ts"), []byte("export const hello = 1\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "node_modules/p/i.go"), []byte("func Hello"), 0o644)

	r := run(t, env, "glob", map[string]any{"pattern": "**/*.go"})
	if !strings.Contains(r.Content, "src/x/main.go") || strings.Contains(r.Content, "node_modules") {
		t.Fatalf("glob: %q", r.Content)
	}
	r = run(t, env, "glob", map[string]any{"pattern": "src/**/*.{go,ts}"})
	if !strings.Contains(r.Content, "util.ts") || !strings.Contains(r.Content, "main.go") {
		t.Fatalf("glob braces: %q", r.Content)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "hello", "ignore_case": true})
	if !strings.Contains(r.Content, "main.go:2:") || !strings.Contains(r.Content, "util.ts:1:") || strings.Contains(r.Content, "node_modules") {
		t.Fatalf("grep: %q", r.Content)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "Hello", "path": "src", "files_only": true})
	if strings.TrimSpace(r.Content) != "src/x/main.go" {
		t.Fatalf("grep path: %q", r.Content)
	}
}

func TestBash(t *testing.T) {
	env := NewEnv(t.TempDir())
	r := run(t, env, "bash", map[string]any{"command": "echo hi && exit 3"})
	if !r.IsError || !strings.Contains(r.Content, "hi") || !strings.Contains(r.Content, "exit code 3") {
		t.Fatalf("%+v", r)
	}
	r = run(t, env, "bash", map[string]any{"command": "sleep 5", "timeout_ms": 200})
	if !r.IsError || !strings.Contains(r.Content, "timed out") {
		t.Fatalf("%+v", r)
	}
}

func TestSafeCommands(t *testing.T) {
	safe := []string{"ls -la", "git status", "git diff HEAD~1 | head -50", "rg foo src", "find . -name '*.go'", "cat a.txt | wc -l", "go version"}
	unsafe := []string{"rm -rf /", "git push", "echo x > f", "find . -delete", "ls; rm x", "cat $(whoami)", "npm install", "go test ./...", "rg --pre=sh foo", "sort -o out in"}
	for _, c := range safe {
		if !IsSafeCommand(c) {
			t.Errorf("expected safe: %s", c)
		}
	}
	for _, c := range unsafe {
		if IsSafeCommand(c) {
			t.Errorf("expected unsafe: %s", c)
		}
	}
	if p := CommandPrefix("npm test -- --watch"); p != "npm test" {
		t.Errorf("prefix %q", p)
	}
	if p := CommandPrefix("./build.sh fast"); p != "./build.sh fast" && p != "./build.sh" {
		t.Errorf("prefix %q", p)
	}
}

func TestValidateInput(t *testing.T) {
	tool := Builtin()["edit_file"]
	if err := ValidateInput(tool, json.RawMessage(`{"path":"a","old_string":"x"`)); err == nil {
		t.Error("truncated JSON accepted")
	}
	if err := ValidateInput(tool, json.RawMessage(`{"path":"a","old_string":"x"}`)); err == nil {
		t.Error("missing field accepted")
	}
}

func TestUndo(t *testing.T) {
	dir := t.TempDir()
	env := NewEnv(dir)
	os.WriteFile(filepath.Join(dir, "f.txt"), []byte("a\n"), 0o644)
	run(t, env, "edit_file", map[string]any{"path": "f.txt", "old_string": "a", "new_string": "b"})
	run(t, env, "write_file", map[string]any{"path": "new.txt", "content": "x\n"})
	if ch := env.Changes(); len(ch) != 2 {
		t.Fatalf("changes %+v", ch)
	}
	if p, err := env.Undo(); err != nil || p != "new.txt" {
		t.Fatal(p, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("new.txt should be removed")
	}
	env.Undo()
	if ch := env.Changes(); len(ch) != 0 {
		t.Fatalf("changes after undo %+v", ch)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "f.txt")); string(b) != "a\n" {
		t.Fatalf("f.txt = %q", b)
	}
	if _, err := env.Undo(); err == nil {
		t.Fatal("expected nothing to undo")
	}
}
