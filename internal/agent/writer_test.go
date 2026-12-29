package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/router"
)

func twoModelSession(t *testing.T, srv *httptest.Server) *Session {
	s, _ := setupSession(t, config.ProviderConfig{Type: "openai", BaseURL: srv.URL}, "worker")
	s.Cfg.Models = append(s.Cfg.Models, config.ModelInfo{Provider: "mock", Model: "other", Tier: config.TierStrong, In: 1, Out: 2})
	s.Reg = config.Detect(s.Cfg)
	s.Router = router.New(s.Reg, s.Cfg)
	s.SetPin("mock/worker")
	return s
}

func TestWriterModelComposesFinalReply(t *testing.T) {
	rec := &recorder{}
	var used []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, n := rec.add(r)
		used = append(used, body["model"].(string))
		switch n {
		case 1:
			sse(w,
				`data: {"choices":[{"delta":{"content":"Checking."}}]}`+"\n\n",
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"hello.txt\"}"}}]}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n", "data: [DONE]\n\n")
		case 2:
			sse(w, `data: {"choices":[{"delta":{"content":"DRAFT"}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n", "data: [DONE]\n\n")
		default:
			sse(w, `data: {"choices":[{"delta":{"content":"POLISHED"}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n", "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()
	s := twoModelSession(t, srv)
	s.SetWriter("mock/other")
	text, _ := runTurn(t, s, "what's in hello.txt?")
	if text != "Checking.POLISHED" {
		t.Fatalf("text = %q", text)
	}
	if strings.Join(used, ",") != "worker,worker,other" {
		t.Fatalf("models used = %v", used)
	}
	if last := s.Messages[len(s.Messages)-1]; last.Text != "POLISHED" || last.Model != "mock/other" {
		t.Fatalf("history ends with %+v", last)
	}
}

func TestSwitchModelMidTurn(t *testing.T) {
	rec := &recorder{}
	var used []string
	var s *Session
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, n := rec.add(r)
		used = append(used, body["model"].(string))
		if n == 1 {
			s.SetPin("mock/other") // the user switches while the first call runs
			sse(w,
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"hello.txt\"}"}}]}}]}`+"\n\n",
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n", "data: [DONE]\n\n")
			return
		}
		sse(w, `data: {"choices":[{"delta":{"content":"done"}}]}`+"\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n", "data: [DONE]\n\n")
	}))
	defer srv.Close()
	s = twoModelSession(t, srv)
	runTurn(t, s, "read hello.txt")
	if strings.Join(used, ",") != "worker,other" {
		t.Fatalf("models used = %v", used)
	}
}
