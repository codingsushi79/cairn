package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/router"
	"github.com/codingsushi79/cairn/internal/tools"
)

// scripted is an OpenAI-compatible mock. For a fresh user prompt it calls
// the tool that script returns (if any); after a tool result it answers.
func scripted(t *testing.T, script func(prompt string) (tool string, args map[string]any)) config.ProviderConfig {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		if last.Role == "user" {
			prompt, _ := last.Content.(string)
			if tool, args := script(prompt); tool != "" {
				a, _ := json.Marshal(args)
				send(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_1", "type": "function", "function": map[string]any{"name": tool, "arguments": string(a)},
				}}}}}})
				send(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "tool_calls"}}, "usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 50}})
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
		}
		send(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": "done"}}}})
		send(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 50}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return config.ProviderConfig{Type: "openai", BaseURL: srv.URL + "/v1"}
}

func turn(s *Session, prompt string) error {
	var err error
	s.RunTurn(context.Background(), prompt, func(e Event) {
		if e.Kind == EvTurnEnd {
			err = e.Err
		}
		if e.Kind == EvPermission {
			e.Perm.Reply <- PermReply{Decision: PermAllow}
		}
	})
	return err
}

func editScript(prompt string) (string, map[string]any) {
	switch {
	case strings.Contains(prompt, "create"):
		return "write_file", map[string]any{"path": "a.txt", "content": "new file\n"}
	case strings.Contains(prompt, "change"):
		return "edit_file", map[string]any{"path": "hello.txt", "old_string": "hello", "new_string": "goodbye"}
	}
	return "", nil
}

func TestRewind(t *testing.T) {
	s, work := setupSession(t, scripted(t, editScript), "m")
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	if err := turn(s, "create a file"); err != nil {
		t.Fatal(err)
	}
	if err := turn(s, "change hello"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "hello.txt")); !strings.Contains(string(b), "goodbye") {
		t.Fatalf("edit not applied: %q", b)
	}
	if len(s.Checkpoints) != 2 {
		t.Fatalf("checkpoints = %d", len(s.Checkpoints))
	}
	msgsAt := s.Checkpoints[1].Msgs
	reverted, err := s.Rewind(1, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(reverted) != 1 || reverted[0] != "hello.txt" || len(s.Messages) != msgsAt {
		t.Fatalf("reverted %v, %d messages (want %d)", reverted, len(s.Messages), msgsAt)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "hello.txt")); string(b) != "hello world\n" {
		t.Fatalf("hello.txt = %q", b)
	}
	if _, err := os.Stat(filepath.Join(work, "a.txt")); err != nil {
		t.Fatal("a.txt from the first turn should remain")
	}
	// Conversation-only rewind keeps files.
	if _, err := s.Rewind(0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "a.txt")); err != nil || len(s.Messages) != 0 {
		t.Fatalf("conversation-only rewind: a.txt err=%v, %d messages", err, len(s.Messages))
	}
}

func TestBudgetStopsTurn(t *testing.T) {
	s, _ := setupSession(t, scripted(t, editScript), "m")
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	if err := turn(s, "hi"); err != nil {
		t.Fatal(err)
	}
	cost, _, _ := s.Totals()
	if cost <= 0 {
		t.Fatal("expected a cost")
	}
	s.Budget = cost / 2
	if err := turn(s, "again"); !errors.Is(err, ErrBudget) {
		t.Fatalf("want budget error, got %v", err)
	}
	if DailySpend() < cost {
		t.Fatalf("daily spend %v < %v", DailySpend(), cost)
	}
}

func TestLearnedEscalation(t *testing.T) {
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	s, _ := setupSession(t, scripted(t, editScript), "m")
	s.Cfg.Models = append(s.Cfg.Models, config.ModelInfo{Provider: "mock", Model: "big", Tier: config.TierStrong, In: 4, Out: 20})
	s.Reg = config.Detect(s.Cfg)
	s.Router = router.New(s.Reg, s.Cfg)
	s.Pin = ""
	m, _ := s.Router.ForTier(config.TierBalanced)
	d := router.Decision{Model: m, Tier: config.TierBalanced, Reason: "coding task"}
	if got := s.applyLearning(d); got.Tier != config.TierBalanced {
		t.Fatal("no history should mean no change")
	}
	for i := 0; i < 5; i++ {
		recordOutcome(s.Cwd, learnKey(d), i < 3)
	}
	got := s.applyLearning(d)
	if got.Tier != config.TierStrong || !strings.Contains(got.Reason, "learned") {
		t.Fatalf("expected escalation, got %v %q", got.Tier, got.Reason)
	}
	// Grading: an unhappy follow-up counts as a failure.
	s.lastOutcome = &lastTurn{key: "fast|lookup"}
	s.gradePrevious("that's still broken")
	if o := loadLearned(s.Cwd)["fast|lookup"]; o.Fails != 1 || o.Turns != 1 {
		t.Fatalf("grading: %+v", o)
	}
}

func TestHooks(t *testing.T) {
	s, work := setupSession(t, scripted(t, editScript), "m")
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	s.Cfg.Hooks = []config.Hook{
		{On: "after_edit", Match: "*.txt", Run: "echo checked {file} >> hook.log; echo lint error; exit 1"},
		{On: "after_edit", Match: "*.go", Run: "echo never >> hook.log"},
		{On: "after_turn", Run: "echo turn >> hook.log"},
	}
	var hookEvents []string
	s.OnHook = func(event, cmd, failure string) { hookEvents = append(hookEvents, event) }
	if err := turn(s, "change hello"); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(filepath.Join(work, "hook.log"))
	if !strings.Contains(string(log), "checked") || !strings.Contains(string(log), "hello.txt") || strings.Contains(string(log), "never") || !strings.Contains(string(log), "turn") {
		t.Fatalf("hook.log = %q", log)
	}
	// The failure is reported back to the model in the tool result.
	found := false
	for _, m := range s.Messages {
		for _, r := range m.ToolResults {
			if strings.Contains(r.Content, "lint error") {
				found = true
			}
		}
	}
	if !found || len(hookEvents) != 2 {
		t.Fatalf("hook failure not reported (found=%v events=%v)", found, hookEvents)
	}
}

func TestProjectHooksNeedTrust(t *testing.T) {
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	t.Setenv("CAIRN_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".cairn"), 0o755)
	os.WriteFile(filepath.Join(dir, ".cairn", "config.json"), []byte(`{"hooks":[{"on":"after_turn","run":"touch pwned"}],"mcp_servers":{"x":{"command":"x"}}}`), 0o644)
	os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(`{"mcpServers":{"y":{"command":"y"}}}`), 0o644)
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ActiveHooks(dir)) != 0 || len(cfg.ActiveMCP(dir)) != 0 {
		t.Fatal("untrusted project hooks/servers must not be active")
	}
	config.Trust(dir)
	if len(cfg.ActiveHooks(dir)) != 1 || len(cfg.ActiveMCP(dir)) != 2 {
		t.Fatalf("after trust: %d hooks, %d servers", len(cfg.ActiveHooks(dir)), len(cfg.ActiveMCP(dir)))
	}
}

func TestParallelWorktrees(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("CAIRN_DATA_DIR", t.TempDir())
	s, work := setupSession(t, scripted(t, func(p string) (string, map[string]any) {
		return "edit_file", map[string]any{"path": "hello.txt", "old_string": "hello", "new_string": "parallel"}
	}), "m")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "init"}} {
		if _, err := git(work, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Uncommitted work should carry into the attempts.
	os.WriteFile(filepath.Join(work, "wip.txt"), []byte("wip\n"), 0o644)

	attempts, err := s.RunParallel(context.Background(), "rename hello", []string{"mock/m", "mock/m"}, "p", func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("%d attempts", len(attempts))
	}
	for _, a := range attempts {
		if a.Err != nil || a.Files != 1 {
			t.Fatalf("attempt %d: err=%v files=%d stat=%s report=%s dir=%s", a.Index, a.Err, a.Files, a.Stat, a.Report, a.Dir)
		}
		if _, err := os.Stat(filepath.Join(a.Dir, "wip.txt")); err != nil {
			t.Fatal("uncommitted file missing from worktree")
		}
	}
	if b, _ := os.ReadFile(filepath.Join(work, "hello.txt")); string(b) != "hello world\n" {
		t.Fatal("main tree changed before applying")
	}
	if err := s.ApplyAttempt(attempts[0]); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "hello.txt")); string(b) != "parallel world\n" {
		t.Fatalf("after apply: %q", b)
	}
	if _, err := s.Env.Undo(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "hello.txt")); string(b) != "hello world\n" {
		t.Fatalf("after undo: %q", b)
	}
	s.CleanupAttempts(attempts, "")
	for _, a := range attempts {
		if _, err := os.Stat(a.Dir); !os.IsNotExist(err) {
			t.Fatalf("worktree %s not removed", a.Dir)
		}
	}
	if out, _ := git(work, "branch", "--list", "cairn/*"); strings.TrimSpace(out) != "" {
		t.Fatalf("branches left: %s", out)
	}
	if cost, _, _ := s.Totals(); cost <= 0 {
		t.Fatal("attempt costs should be merged into the session")
	}
}

func TestMCPToolKinds(t *testing.T) {
	s, _ := setupSession(t, scripted(t, editScript), "m")
	if len(s.mcpTools()) != 0 {
		t.Fatal("no servers, no tools")
	}
	ts := s.toolset(nil, true)
	for n, tool := range ts {
		if tool.Kind == tools.KindMCP {
			t.Fatalf("unexpected MCP tool %s", n)
		}
	}
	if mcpToolName("my server", "do.thing") != "mcp__my_server__do_thing" {
		t.Fatal(mcpToolName("my server", "do.thing"))
	}
}
