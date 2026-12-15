// Package llm defines a provider-neutral chat model interface and the
// providers that implement it (Anthropic, OpenAI-compatible, external CLIs).
package llm

import (
	"context"
	"encoding/json"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ToolCall is a model's request to run a tool.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	CallID  string `json:"call_id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
}

// Thinking is an opaque reasoning block that some providers require to be
// passed back unchanged on later requests.
type Thinking struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
}

// Message is one conversation turn. User turns carry Text and/or ToolResults;
// assistant turns carry Thinking, Text and/or ToolCalls.
type Message struct {
	Role        Role         `json:"role"`
	Text        string       `json:"text,omitempty"`
	Thinking    []Thinking   `json:"thinking,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls,omitempty"`
	ToolResults []ToolResult `json:"tool_results,omitempty"`
	// Images attached to a user message.
	Images []Image `json:"images,omitempty"`
	// Model that produced an assistant message ("provider/model").
	Model string `json:"model,omitempty"`
}

// Image is a picture attached to a user message. Path is where it lives on
// disk (CLI agents get the path); Data is base64 for APIs.
type Image struct {
	MediaType string `json:"media_type"`
	Path      string `json:"path"`
	Data      string `json:"data,omitempty"`
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Effort is a provider-neutral reasoning-depth hint.
type Effort string

const (
	EffortLow    Effort = "low"
	EffortMedium Effort = "medium"
	EffortHigh   Effort = "high"
)

type Request struct {
	Model    string // provider-local model id
	System   string
	Messages []Message
	Tools    []ToolSpec
	Effort   Effort
	// Extra options for CLI-backed providers.
	PermissionMode string
	SessionKey     string // stable key for providers that keep their own session
}

type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// CostUSD is set by providers that report their own cost (CLIs).
	CostUSD float64 `json:"cost_usd,omitempty"`
}

func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
	u.CostUSD += o.CostUSD
}

type StopReason string

const (
	StopEnd       StopReason = "end"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
)

// EventKind identifies a streaming event.
type EventKind int

const (
	EvText      EventKind = iota // incremental assistant text
	EvThinking                   // incremental reasoning text
	EvToolStart                  // a tool call began streaming (Name set)
	EvExternal                   // activity line from an external agent (CLI)
)

type Event struct {
	Kind EventKind
	Text string
	Name string
}

// Response is the complete result of one model call.
type Response struct {
	Message Message
	Stop    StopReason
	Usage   Usage
}

// Provider is a chat model backend.
type Provider interface {
	Name() string
	// Stream runs one model call, invoking onEvent for incremental output.
	Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error)
	// Agentic reports whether the backend runs its own tools (external CLI
	// agents). Such providers receive no tool specs.
	Agentic() bool
}
