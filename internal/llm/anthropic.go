package llm

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Anthropic talks to the Claude API through the official Go SDK. With no
// explicit key, the SDK resolves ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN or
// an `ant auth login` profile on its own.
type Anthropic struct {
	client anthropic.Client
}

func NewAnthropic(apiKey, baseURL string) *Anthropic {
	opts := []option.RequestOption{option.WithMaxRetries(3), option.WithRequestTimeout(30 * time.Minute)}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &Anthropic{client: anthropic.NewClient(opts...)}
}

func (a *Anthropic) Name() string  { return "anthropic" }
func (a *Anthropic) Agentic() bool { return false }

// Models that accept server-side refusal fallbacks ("default" routing).
func supportsFallbacks(model string) bool {
	for _, p := range []string{"claude-opus-5", "claude-sonnet-5-5", "claude-fable-5"} {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

func (a *Anthropic) Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: 64000,
		Messages:  toAnthropicMessages(req.Messages),
		// Top-level automatic prompt caching: the stable prefix (tools, system,
		// earlier turns) is cached between agent-loop iterations.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
			Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized,
		}},
	}
	if req.System != "" {
		params.System = []anthropic.BetaTextBlockParam{{Text: req.System}}
	}
	switch req.Effort {
	case EffortLow:
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow}
	case EffortMedium:
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortMedium}
	case EffortHigh:
		params.OutputConfig = anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortHigh}
	}
	if supportsFallbacks(req.Model) {
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	for _, t := range req.Tools {
		tp := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{
				Properties: t.Schema["properties"],
			},
			// Stream large inputs (file bodies) as they are generated; we
			// validate the JSON ourselves before running anything.
			EagerInputStreaming: anthropic.Bool(true),
		}
		if req, ok := t.Schema["required"].([]string); ok {
			tp.InputSchema.Required = req
		}
		params.Tools = append(params.Tools, anthropic.BetaToolUnionParam{OfTool: &tp})
	}

	stream := a.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, err
		}
		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				onEvent(Event{Kind: EvToolStart, Name: ev.ContentBlock.Name})
			}
		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				onEvent(Event{Kind: EvText, Text: ev.Delta.Text})
			case "thinking_delta":
				onEvent(Event{Kind: EvThinking, Text: ev.Delta.Thinking})
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}

	out := &Response{Message: Message{Role: RoleAssistant}}
	var text strings.Builder
	for _, b := range msg.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking":
			out.Message.Thinking = append(out.Message.Thinking, Thinking{Text: b.Thinking, Signature: b.Signature})
		case "redacted_thinking":
			out.Message.Thinking = append(out.Message.Thinking, Thinking{Redacted: b.Data})
		case "tool_use":
			in := json.RawMessage(b.Input)
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Input: in})
		}
	}
	out.Message.Text = text.String()
	switch msg.StopReason {
	case anthropic.BetaStopReasonToolUse:
		out.Stop = StopToolUse
	case anthropic.BetaStopReasonMaxTokens:
		out.Stop = StopMaxTokens
	case anthropic.BetaStopReasonRefusal:
		out.Stop = StopRefusal
	default:
		out.Stop = StopEnd
	}
	out.Usage = Usage{
		InputTokens:      msg.Usage.InputTokens,
		OutputTokens:     msg.Usage.OutputTokens,
		CacheReadTokens:  msg.Usage.CacheReadInputTokens,
		CacheWriteTokens: msg.Usage.CacheCreationInputTokens,
	}
	return out, nil
}

func toAnthropicMessages(msgs []Message) []anthropic.BetaMessageParam {
	out := make([]anthropic.BetaMessageParam, 0, len(msgs))
	for _, m := range msgs {
		var blocks []anthropic.BetaContentBlockParamUnion
		if m.Role == RoleAssistant {
			// Thinking blocks go back unchanged; the API drops, unbilled, any
			// block the current model cannot read (e.g. after a model switch).
			for _, t := range m.Thinking {
				if t.Redacted != "" {
					blocks = append(blocks, anthropic.NewBetaRedactedThinkingBlock(t.Redacted))
				} else if t.Signature != "" {
					blocks = append(blocks, anthropic.NewBetaThinkingBlock(t.Signature, t.Text))
				}
			}
			if m.Text != "" {
				blocks = append(blocks, anthropic.NewBetaTextBlock(m.Text))
			}
			for _, tc := range m.ToolCalls {
				var input any = map[string]any{}
				if json.Valid(tc.Input) {
					input = tc.Input
				}
				blocks = append(blocks, anthropic.NewBetaToolUseBlock(tc.ID, input, tc.Name))
			}
			if len(blocks) == 0 {
				blocks = append(blocks, anthropic.NewBetaTextBlock("(no output)"))
			}
			out = append(out, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
			continue
		}
		for _, r := range m.ToolResults {
			content := r.Content
			if content == "" {
				content = "(empty)"
			}
			blocks = append(blocks, anthropic.NewBetaToolResultBlock(r.CallID, content, r.IsError))
		}
		for _, img := range m.Images {
			if img.Data == "" {
				continue
			}
			blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
				Data: img.Data, MediaType: anthropic.BetaBase64ImageSourceMediaType(img.MediaType),
			}))
		}
		if m.Text != "" {
			blocks = append(blocks, anthropic.NewBetaTextBlock(m.Text))
		}
		if len(blocks) == 0 {
			continue
		}
		out = append(out, anthropic.NewBetaUserMessage(blocks...))
	}
	return out
}
