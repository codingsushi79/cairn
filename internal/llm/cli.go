package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// Depth is how many cairn processes are above this one (CAIRN_DEPTH). CLI
// agents started by cairn get depth+1, so a nested cairn (e.g. the MCP
// server inside a spawned Claude Code) never spawns CLIs again.
func Depth() int {
	n, _ := strconv.Atoi(os.Getenv("CAIRN_DEPTH"))
	return n
}

// CLISpec describes how to drive an installed AI CLI non-interactively.
// Placeholders in Args: {prompt}, {model}. Args containing {model} are
// dropped when the model is "default".
type CLISpec struct {
	Name    string   `json:"name"`
	Bin     string   `json:"bin"`
	Args    []string `json:"args"`
	YoloArg []string `json:"yolo_args,omitempty"` // added in yolo mode
	EditArg []string `json:"edit_args,omitempty"` // added in ask/auto-edit mode
	Format  string   `json:"format,omitempty"`    // "claude-stream-json" or "text"
}

// KnownCLIs are AI CLIs that cairn can detect on PATH and delegate to.
var KnownCLIs = []CLISpec{
	{
		Name: "claude-cli", Bin: "claude",
		Args:    []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--model", "{model}", "{prompt}"},
		EditArg: []string{"--permission-mode", "acceptEdits"},
		YoloArg: []string{"--dangerously-skip-permissions"},
		Format:  "claude-stream-json",
	},
	{Name: "codex-cli", Bin: "codex", Args: []string{"exec", "--model", "{model}", "{prompt}"}, YoloArg: []string{"--full-auto"}},
	{Name: "gemini-cli", Bin: "gemini", Args: []string{"--model", "{model}", "-p", "{prompt}"}, YoloArg: []string{"--yolo"}},
	{Name: "opencode-cli", Bin: "opencode", Args: []string{"run", "--model", "{model}", "{prompt}"}},
	{Name: "cursor-cli", Bin: "cursor-agent", Args: []string{"-p", "--model", "{model}", "{prompt}"}, YoloArg: []string{"--force"}},
	{Name: "aider-cli", Bin: "aider", Args: []string{"--no-pretty", "--yes-always", "--model", "{model}", "--message", "{prompt}"}},
}

// CLIAgent runs an external AI CLI as an agentic backend: it receives the
// conversation as a prompt and uses its own tools.
type CLIAgent struct {
	spec     CLISpec
	mu       sync.Mutex
	sessions map[string]string // cairn session key -> CLI session id
}

func NewCLIAgent(spec CLISpec) *CLIAgent {
	return &CLIAgent{spec: spec, sessions: map[string]string{}}
}

func (c *CLIAgent) Name() string  { return c.spec.Name }
func (c *CLIAgent) Agentic() bool { return true }

func lastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser && msgs[i].Text != "" {
			return withImagePaths(msgs[i])
		}
	}
	return ""
}

// withImagePaths tells a CLI agent where attached images are; it opens them
// with its own tools.
func withImagePaths(m Message) string {
	t := m.Text
	for _, img := range m.Images {
		if img.Path != "" {
			t += "\n\n[Attached image: " + img.Path + "]"
		}
	}
	return t
}

// transcriptPrompt flattens a conversation for CLIs without session resume.
func transcriptPrompt(system string, msgs []Message) string {
	if len(msgs) <= 1 {
		p := lastUserText(msgs)
		if system != "" {
			p = system + "\n\n" + p
		}
		return p
	}
	var b strings.Builder
	if system != "" {
		b.WriteString(system + "\n\n")
	}
	b.WriteString("Conversation so far (most recent last):\n")
	start := 0
	if len(msgs) > 12 {
		start = len(msgs) - 12
	}
	for _, m := range msgs[start : len(msgs)-1] {
		t := m.Text
		if t == "" {
			continue
		}
		if len(t) > 1500 {
			t = t[:1500] + "…"
		}
		fmt.Fprintf(&b, "[%s] %s\n", m.Role, t)
	}
	b.WriteString("\nCurrent request:\n" + lastUserText(msgs))
	return b.String()
}

func (c *CLIAgent) Stream(ctx context.Context, req Request, onEvent func(Event)) (*Response, error) {
	c.mu.Lock()
	sid := c.sessions[req.SessionKey]
	c.mu.Unlock()

	prompt := ""
	resume := c.spec.Format == "claude-stream-json" && sid != ""
	if resume {
		prompt = lastUserText(req.Messages)
	} else {
		prompt = transcriptPrompt(req.System, req.Messages)
	}

	var args []string
	for i := 0; i < len(c.spec.Args); i++ {
		a := c.spec.Args[i]
		if a == "--model" || a == "-m" {
			if req.Model == "" || req.Model == "default" {
				i++ // skip flag and its value
				continue
			}
		}
		a = strings.ReplaceAll(a, "{model}", req.Model)
		a = strings.ReplaceAll(a, "{prompt}", prompt)
		args = append(args, a)
	}
	extra := c.spec.EditArg
	if req.PermissionMode == "yolo" {
		extra = c.spec.YoloArg
	}
	if resume {
		extra = append(append([]string{}, extra...), "--resume", sid)
	}
	// Flags go before the trailing prompt argument.
	if len(args) > 0 && len(extra) > 0 {
		last := args[len(args)-1]
		args = append(append(args[:len(args)-1:len(args)-1], extra...), last)
	}

	cmd := exec.CommandContext(ctx, c.spec.Bin, args...)
	cmd.Env = append(os.Environ(), "CAIRN_DEPTH="+strconv.Itoa(Depth()+1))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", c.spec.Bin, err)
	}

	out := &Response{Message: Message{Role: RoleAssistant}, Stop: StopEnd}
	var text strings.Builder
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if c.spec.Format != "claude-stream-json" {
			text.WriteString(line + "\n")
			onEvent(Event{Kind: EvText, Text: line + "\n"})
			continue
		}
		c.handleClaudeLine(line, req.SessionKey, &text, out, onEvent)
	}
	werr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if werr != nil && text.Len() == 0 {
		return nil, fmt.Errorf("%s failed: %v: %s", c.spec.Bin, werr, strings.TrimSpace(stderr.String()))
	}
	out.Message.Text = strings.TrimSpace(text.String())
	return out, nil
}

func (c *CLIAgent) handleClaudeLine(line, key string, text *strings.Builder, out *Response, onEvent func(Event)) {
	var ev struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		SessionID string          `json:"session_id"`
		Event     json.RawMessage `json:"event"`
		Message   struct {
			Content []struct {
				Type  string          `json:"type"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content"`
		} `json:"message"`
		Result string  `json:"result"`
		Cost   float64 `json:"total_cost_usd"`
		Usage  struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
			CacheRead    int64 `json:"cache_read_input_tokens"`
			CacheWrite   int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return
	}
	if ev.SessionID != "" {
		c.mu.Lock()
		c.sessions[key] = ev.SessionID
		c.mu.Unlock()
	}
	switch ev.Type {
	case "stream_event":
		var se struct {
			Type  string `json:"type"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		}
		if json.Unmarshal(ev.Event, &se) == nil && se.Type == "content_block_delta" {
			switch se.Delta.Type {
			case "text_delta":
				text.WriteString(se.Delta.Text)
				onEvent(Event{Kind: EvText, Text: se.Delta.Text})
			case "thinking_delta":
				onEvent(Event{Kind: EvThinking, Text: se.Delta.Thinking})
			}
		}
	case "assistant":
		for _, b := range ev.Message.Content {
			if b.Type == "tool_use" {
				onEvent(Event{Kind: EvExternal, Name: b.Name, Text: summarizeInput(b.Input)})
				// Separate text segments around tool calls.
				if text.Len() > 0 && !strings.HasSuffix(text.String(), "\n\n") {
					text.WriteString("\n\n")
					onEvent(Event{Kind: EvText, Text: "\n\n"})
				}
			}
		}
	case "result":
		out.Usage = Usage{
			InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens,
			CacheReadTokens: ev.Usage.CacheRead, CacheWriteTokens: ev.Usage.CacheWrite,
			CostUSD: ev.Cost,
		}
		if text.Len() == 0 && ev.Result != "" {
			text.WriteString(ev.Result)
			onEvent(Event{Kind: EvText, Text: ev.Result})
		}
	}
}

func summarizeInput(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "description", "prompt"} {
		if v, ok := m[k].(string); ok {
			if len(v) > 80 {
				v = v[:80] + "…"
			}
			return v
		}
	}
	return ""
}
