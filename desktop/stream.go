package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/tools"
)

var itemSeq atomic.Int64

func nextID() string { return fmt.Sprintf("i%d", itemSeq.Add(1)) }

// renderEvery limits how often streaming Markdown is re-rendered.
const renderEvery = 60 * time.Millisecond

// stream turns one turn's agent events into page events. The answer text is
// rendered to HTML in Go (raw HTML in model output is escaped) and sent
// whole for the current segment, at most every renderEvery.
type stream struct {
	a    *App
	s    *agent.Session
	done chan struct{}

	mu    sync.Mutex
	seg   string // id of the text segment being written, "" if none
	buf   strings.Builder
	last  time.Time
	timer *time.Timer
	think string // id of the open thinking block
}

func (st *stream) send(ev map[string]any) {
	ev["sid"] = st.s.ID
	wruntime.EventsEmit(st.a.ctx, "turn", ev)
}

// flush sends the current segment. Caller holds st.mu.
func (st *stream) flush() {
	if st.seg == "" {
		return
	}
	st.last = time.Now()
	st.send(map[string]any{"k": "text", "id": st.seg, "html": renderMarkdown(st.buf.String())})
}

// closeText ends the text segment and any thinking block. Caller holds st.mu.
func (st *stream) closeText() {
	st.flush()
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	st.seg = ""
	st.buf.Reset()
	st.think = ""
}

func (st *stream) emit(e agent.Event) {
	st.mu.Lock()
	defer st.mu.Unlock()
	main := e.Agent == ""
	switch e.Kind {
	case agent.EvTurnStart:
		d := e.Decision
		st.send(map[string]any{"k": "route", "tier": d.Tier.String(), "icon": d.Tier.Icon(), "model": d.Model.ID, "reason": d.Reason, "effort": string(d.Effort)})
	case agent.EvThinking:
		if !main {
			return
		}
		if st.think == "" {
			st.think = nextID()
		}
		st.send(map[string]any{"k": "think", "id": st.think, "text": e.Text})
	case agent.EvText:
		if !main {
			return
		}
		st.think = ""
		if st.seg == "" {
			st.seg = nextID()
		}
		st.buf.WriteString(e.Text)
		if time.Since(st.last) >= renderEvery {
			st.flush()
		} else if st.timer == nil {
			st.timer = time.AfterFunc(renderEvery, func() {
				st.mu.Lock()
				defer st.mu.Unlock()
				st.timer = nil
				st.flush()
			})
		}
	case agent.EvToolStart:
		if !main {
			return
		}
		st.closeText()
		st.send(map[string]any{"k": "tool", "id": e.ToolID, "label": e.Label})
	case agent.EvToolEnd:
		if !main {
			return
		}
		st.send(map[string]any{"k": "tool_end", "id": e.ToolID, "label": e.Label, "display": e.Result.Display, "out": clipOutput(e.Result.Content), "diff": e.Result.Diff, "err": e.Result.IsError})
		go st.a.pushState()
	case agent.EvSubagent:
		st.send(map[string]any{"k": "sub", "parent": e.ParentID, "text": e.Text})
	case agent.EvExternal:
		if !main {
			return
		}
		st.closeText()
		st.send(map[string]any{"k": "ext", "label": e.Label, "text": e.Text})
	case agent.EvPermission:
		st.closeText()
		p := e.Perm
		id := nextID()
		st.a.mu.Lock()
		st.a.perms[id] = p
		st.a.mu.Unlock()
		st.send(map[string]any{"k": "perm", "id": id, "agent": p.Agent, "kind": kindName(p.Kind), "label": p.Label, "detail": p.Detail, "prefix": p.Prefix, "preview": p.Preview})
	case agent.EvTodos:
		st.send(map[string]any{"k": "todos", "todos": e.Todos})
		go st.a.pushState()
	case agent.EvNotice:
		st.send(map[string]any{"k": "notice", "agent": e.Agent, "text": e.Text})
	case agent.EvHook:
		st.send(map[string]any{"k": "hook", "label": e.Label, "fail": e.Text})
	case agent.EvUsage:
		go st.a.pushState()
	case agent.EvTurnEnd:
		st.closeText()
		ev := map[string]any{"k": "end"}
		if e.Err != nil {
			if errors.Is(e.Err, context.Canceled) {
				ev["canceled"] = true
			} else {
				ev["err"] = e.Err.Error()
			}
		}
		if t := e.Turn; t != nil {
			ev["ms"] = t.Duration.Milliseconds()
			ev["in"] = t.Usage.InputTokens + t.Usage.CacheReadTokens + t.Usage.CacheWriteTokens
			ev["out"] = t.Usage.OutputTokens
			ev["cost"] = t.Cost
			ev["model"] = t.Model
			ev["tools"] = t.ToolCalls
		}
		st.a.mu.Lock()
		if st.a.done == st.done {
			st.a.running = false
			st.a.cancel = nil
		}
		for id := range st.a.perms {
			delete(st.a.perms, id)
		}
		st.a.mu.Unlock()
		st.send(ev)
		close(st.done)
		go st.a.pushState()
	}
}

func kindName(k tools.Kind) string {
	switch k {
	case tools.KindEdit:
		return "edit"
	case tools.KindExec:
		return "exec"
	case tools.KindNetwork:
		return "network"
	case tools.KindMCP:
		return "mcp"
	}
	return "other"
}
