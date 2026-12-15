package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/codingsushi79/cairn/internal/config"
)

type recorder struct {
	mu   sync.Mutex
	reqs []map[string]any
}

func (r *recorder) add(req *http.Request) (map[string]any, int) {
	b, _ := io.ReadAll(req.Body)
	var m map[string]any
	json.Unmarshal(b, &m)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, m)
	return m, len(r.reqs)
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprint(w, e)
		w.(http.Flusher).Flush()
	}
}

func setupSession(t *testing.T, prov config.ProviderConfig, model string) (*Session, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("CAIRN_CONFIG_DIR", filepath.Join(home, "cfg"))
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(k, "")
	}
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "hello.txt"), []byte("hello world\n"), 0o644)
	cfg := &config.Config{
		Providers:      map[string]config.ProviderConfig{"mock": prov},
		Models:         []config.ModelInfo{{Provider: "mock", Model: model, Tier: config.TierBalanced, In: 1, Out: 2}},
		PermissionMode: "auto-edit",
		Routing:        config.RoutingConfig{CompactAt: 1 << 40},
	}
	reg := config.Detect(cfg)
	s := NewSession(work, cfg, reg)
	s.Pin = "mock/" + model
	return s, work
}

func runTurn(t *testing.T, s *Session, prompt string) (string, []Event) {
	var text strings.Builder
	var evs []Event
	var mu sync.Mutex
	done := make(chan struct{})
	s.RunTurn(context.Background(), prompt, func(e Event) {
		mu.Lock()
		defer mu.Unlock()
		evs = append(evs, e)
		if e.Kind == EvText && e.Agent == "" {
			text.WriteString(e.Text)
		}
		if e.Kind == EvTurnEnd {
			if e.Err != nil {
				t.Errorf("turn error: %v", e.Err)
			}
			close(done)
		}
	})
	<-done
	return text.String(), evs
}

func TestOpenAILoop(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, n := rec.add(r)
		if body["stream"] != true {
			t.Errorf("not streaming")
		}
		switch n {
		case 1:
			// Two parallel tool calls, arguments split across chunks.
			sse(w,
				`data: {"choices":[{"delta":{"content":"Let me look."}}]}`+"\n\n",
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"pa"}}]}}]}`+"\n\n",
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"hello.txt\"}"}}]}}]}`+"\n\n",
				`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"glob","arguments":"{\"pattern\":\"*.txt\"}"}}]}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n",
				`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20}}`+"\n\n",
				"data: [DONE]\n\n")
		default:
			msgs := body["messages"].([]any)
			var toolMsgs []string
			for _, m := range msgs {
				mm := m.(map[string]any)
				if mm["role"] == "tool" {
					toolMsgs = append(toolMsgs, mm["tool_call_id"].(string)+"="+mm["content"].(string))
				}
			}
			if len(toolMsgs) != 2 || !strings.Contains(toolMsgs[0], "c1=") || !strings.Contains(toolMsgs[0], "hello world") || !strings.Contains(toolMsgs[1], "hello.txt") {
				t.Errorf("tool results wrong: %v", toolMsgs)
			}
			sse(w,
				`data: {"choices":[{"delta":{"content":"The file says hello world."}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":8}}`+"\n\n",
				"data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	s, _ := setupSession(t, config.ProviderConfig{Type: "openai", BaseURL: srv.URL}, "m1")
	text, evs := runTurn(t, s, "what's in hello.txt?")
	if !strings.Contains(text, "hello world") {
		t.Fatalf("text = %q", text)
	}
	if len(rec.reqs) != 2 {
		t.Fatalf("requests = %d", len(rec.reqs))
	}
	tools := 0
	for _, e := range evs {
		if e.Kind == EvToolEnd {
			tools++
		}
	}
	if tools != 2 {
		t.Fatalf("tool ends = %d", tools)
	}
	cost, _, u := s.Totals()
	if u.InputTokens != 250 || cost <= 0 {
		t.Fatalf("usage %+v cost %v", u, cost)
	}
	// Second turn continues the conversation.
	if len(s.Messages) != 4 {
		t.Fatalf("messages = %d", len(s.Messages))
	}
}

func anthropicEvent(typ, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", typ, data)
}

func TestAnthropicLoop(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			http.NotFound(w, r)
			return
		}
		body, n := rec.add(r)
		start := `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`
		switch n {
		case 1:
			sse(w,
				anthropicEvent("message_start", start),
				anthropicEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`),
				anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"I should edit."}}`),
				anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}`),
				anthropicEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
				anthropicEvent("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"edit_file","input":{}}}`),
				anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"hello.txt\",\"old_"}}`),
				anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"string\":\"world\",\"new_string\":\"cairn\"}"}}`),
				anthropicEvent("content_block_stop", `{"type":"content_block_stop","index":1}`),
				anthropicEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":40}}`),
				anthropicEvent("message_stop", `{"type":"message_stop"}`))
		default:
			// Verify the replayed history.
			msgs := body["messages"].([]any)
			asst := msgs[1].(map[string]any)["content"].([]any)
			if b := asst[0].(map[string]any); b["type"] != "thinking" || b["signature"] != "sig123" {
				t.Errorf("thinking block not replayed: %v", b)
			}
			if b := asst[1].(map[string]any); b["type"] != "tool_use" || b["id"] != "toolu_1" {
				t.Errorf("tool_use not replayed: %v", b)
			}
			res := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
			if res["type"] != "tool_result" || res["tool_use_id"] != "toolu_1" {
				t.Errorf("bad tool_result: %v", res)
			}
			sse(w,
				anthropicEvent("message_start", start),
				anthropicEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
				anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Done: hello cairn."}}`),
				anthropicEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
				anthropicEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5,"cache_read_input_tokens":40}}`),
				anthropicEvent("message_stop", `{"type":"message_stop"}`))
		}
	}))
	defer srv.Close()

	s, work := setupSession(t, config.ProviderConfig{Type: "anthropic", BaseURL: srv.URL, APIKey: "test"}, "claude-sonnet-5-5")
	text, _ := runTurn(t, s, "change world to cairn in hello.txt")
	if !strings.Contains(text, "Done") {
		t.Fatalf("text = %q", text)
	}
	b, _ := os.ReadFile(filepath.Join(work, "hello.txt"))
	if string(b) != "hello cairn\n" {
		t.Fatalf("file = %q", b)
	}
	first := rec.reqs[0]
	if first["fallbacks"] != "default" {
		t.Errorf("fallbacks = %v", first["fallbacks"])
	}
	if _, ok := first["cache_control"]; !ok {
		t.Error("no cache_control")
	}
	if th := first["thinking"].(map[string]any); th["type"] != "adaptive" {
		t.Errorf("thinking = %v", th)
	}
	if oc := first["output_config"].(map[string]any); oc["effort"] != "medium" {
		t.Errorf("effort = %v", oc)
	}
	tool := first["tools"].([]any)[0].(map[string]any)
	if tool["eager_input_streaming"] != true {
		t.Errorf("eager_input_streaming missing: %v", tool)
	}
	if _, ok := first["temperature"]; ok {
		t.Error("temperature must not be sent")
	}
}
