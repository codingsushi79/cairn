package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// OpenAICompat speaks the OpenAI Chat Completions wire format, which covers
// OpenAI, Gemini, OpenRouter, Groq, DeepSeek, xAI, Mistral, Together,
// Ollama, LM Studio, llama.cpp, vLLM and most other servers.
type OpenAICompat struct {
	name    string
	baseURL string
	apiKey  string
	headers map[string]string
	http    *http.Client
}

func NewOpenAICompat(name, baseURL, apiKey string, headers map[string]string) *OpenAICompat {
	return &OpenAICompat{
		name:    name,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		headers: headers,
		http:    &http.Client{Timeout: 0},
	}
}

func (o *OpenAICompat) Name() string  { return o.name }
func (o *OpenAICompat) Agentic() bool { return false }

type oaMsg struct {
	Role       string       `json:"role"`
	Content    any          `json:"content"` // *string, or []oaPart with images
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type oaToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func strp(s string) *string { return &s }

func toOpenAIMessages(system string, msgs []Message) []oaMsg {
	out := []oaMsg{}
	if system != "" {
		out = append(out, oaMsg{Role: "system", Content: strp(system)})
	}
	for _, m := range msgs {
		if m.Role == RoleAssistant {
			am := oaMsg{Role: "assistant"}
			if m.Text != "" || len(m.ToolCalls) == 0 {
				am.Content = strp(m.Text)
			}
			for _, tc := range m.ToolCalls {
				c := oaToolCall{ID: tc.ID, Type: "function"}
				c.Function.Name = tc.Name
				c.Function.Arguments = string(tc.Input)
				am.ToolCalls = append(am.ToolCalls, c)
			}
			out = append(out, am)
			continue
		}
		for _, r := range m.ToolResults {
			content := r.Content
			if r.IsError {
				content = "ERROR: " + content
			}
			out = append(out, oaMsg{Role: "tool", ToolCallID: r.CallID, Content: strp(content)})
		}
		if len(m.Images) > 0 {
			var parts []map[string]any
			for _, img := range m.Images {
				if img.Data != "" {
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + img.MediaType + ";base64," + img.Data}})
				}
			}
			if m.Text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Text})
			}
			out = append(out, oaMsg{Role: "user", Content: parts})
		} else if m.Text != "" {
			out = append(out, oaMsg{Role: "user", Content: strp(m.Text)})
		}
	}
	return out
}

func (o *OpenAICompat) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, method, o.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	for k, v := range o.headers {
		r.Header.Set(k, v)
	}
	return r, nil
}

func (o *OpenAICompat) Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error) {
	body := map[string]any{
		"model":          req.Model,
		"messages":       toOpenAIMessages(req.System, req.Messages),
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
	}
	if len(req.Tools) > 0 {
		var tools []map[string]any
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": t.Name, "description": t.Description, "parameters": t.Schema,
				},
			})
		}
		body["tools"] = tools
	}
	buf, _ := json.Marshal(body)

	var resp *http.Response
	for attempt := 0; ; attempt++ {
		r, err := o.newRequest(ctx, "POST", "/chat/completions", bytes.NewReader(buf))
		if err != nil {
			return nil, err
		}
		resp, err = o.http.Do(r)
		if err != nil {
			if ctx.Err() != nil || attempt >= 3 {
				return nil, err
			}
		} else if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
			resp.Body.Close()
			if attempt >= 3 {
				return nil, fmt.Errorf("%s: HTTP %d: %s", o.name, resp.StatusCode, strings.TrimSpace(string(msg)))
			}
		} else {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(1<<attempt) * time.Second):
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4000))
		return nil, fmt.Errorf("%s: HTTP %d: %s", o.name, resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	out := &Response{Message: Message{Role: RoleAssistant}, Stop: StopEnd}
	var text, reasoning strings.Builder
	calls := map[int]*ToolCall{}
	args := map[int]*strings.Builder{}
	finish := ""

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string       `json:"content"`
					ReasoningContent string       `json:"reasoning_content"`
					Reasoning        string       `json:"reasoning"`
					ToolCalls        []oaToolCall `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int64 `json:"prompt_tokens"`
				CompletionTokens    int64 `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return nil, fmt.Errorf("%s: %s", o.name, chunk.Error.Message)
		}
		if chunk.Usage != nil {
			out.Usage.InputTokens = chunk.Usage.PromptTokens
			out.Usage.OutputTokens = chunk.Usage.CompletionTokens
			if d := chunk.Usage.PromptTokensDetails; d != nil {
				out.Usage.CacheReadTokens = d.CachedTokens
				out.Usage.InputTokens -= d.CachedTokens
			}
		}
		for _, ch := range chunk.Choices {
			d := ch.Delta
			if r := d.ReasoningContent + d.Reasoning; r != "" {
				reasoning.WriteString(r)
				onEvent(Event{Kind: EvThinking, Text: r})
			}
			if d.Content != "" {
				text.WriteString(d.Content)
				onEvent(Event{Kind: EvText, Text: d.Content})
			}
			for i, tc := range d.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				c, ok := calls[idx]
				if !ok {
					c = &ToolCall{}
					calls[idx] = c
					args[idx] = &strings.Builder{}
				}
				if tc.ID != "" {
					c.ID = tc.ID
				}
				if tc.Function.Name != "" {
					if c.Name == "" {
						onEvent(Event{Kind: EvToolStart, Name: tc.Function.Name})
					}
					c.Name += tc.Function.Name
				}
				args[idx].WriteString(tc.Function.Arguments)
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	idxs := make([]int, 0, len(calls))
	for i := range calls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for n, i := range idxs {
		c := calls[i]
		if c.ID == "" {
			c.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), n)
		}
		a := strings.TrimSpace(args[i].String())
		if a == "" {
			a = "{}"
		}
		c.Input = json.RawMessage(a)
		out.Message.ToolCalls = append(out.Message.ToolCalls, *c)
	}
	out.Message.Text = text.String()
	switch {
	case finish == "length":
		out.Stop = StopMaxTokens
	case finish == "content_filter":
		out.Stop = StopRefusal
	case len(out.Message.ToolCalls) > 0:
		out.Stop = StopToolUse
	}
	return out, nil
}

// ListModels queries GET /models. Works for OpenAI, Gemini's OpenAI
// endpoint, OpenRouter, Groq, Ollama, LM Studio, etc.
func (o *OpenAICompat) ListModels(ctx context.Context) ([]string, error) {
	r, err := o.newRequest(ctx, "GET", "/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.http.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var lst struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&lst); err != nil {
		return nil, err
	}
	var ids []string
	for _, d := range lst.Data {
		ids = append(ids, strings.TrimPrefix(d.ID, "models/"))
	}
	return ids, nil
}
