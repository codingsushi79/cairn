# cairn

A coding agent for your terminal that works with any model: Claude, GPT, Gemini, local models through Ollama or LM Studio, or AI CLIs you already have installed (Claude Code, Codex, Gemini CLI and others).

Each message goes to the cheapest model that can handle it. Lookups and small edits go to a small model, normal coding work goes to a mid-size one, and hard problems go to the largest. `/cost` shows what you spent and what the same work would have cost on the largest model.

Website: https://cairn.sushii.dev

## Install

```sh
curl -fsSL https://cairn.sushii.dev/install.sh | sh
```

This installs one binary to `~/.local/bin` and checks it against the release checksums. With Go installed you can also run `go install github.com/codingsushi79/cairn@latest`. Update later with `cairn update`.

Then give it at least one model and start it in a project:

```sh
export ANTHROPIC_API_KEY=...   # or: ant auth login
export OPENAI_API_KEY=...      # also GEMINI_API_KEY, OPENROUTER_API_KEY, GROQ_API_KEY,
                               # DEEPSEEK_API_KEY, XAI_API_KEY, MISTRAL_API_KEY, ...
ollama serve                   # local models; LM Studio on :1234 also works
cd my-project && cairn
```

If you only have the `claude` CLI, that works too: cairn uses Haiku, Sonnet and Opus through it.

## How it picks a model

Every message is scored locally with simple rules, with no extra model call:

| Tier | Typical work | With Anthropic |
|---|---|---|
| fast | questions, lookups, renames, small edits, search subagents, summaries | `claude-haiku-5-5` |
| balanced | features, bug fixes, tests | `claude-sonnet-5-5` |
| strong | design work, refactors, concurrency, stack traces, reviews, retries | `claude-opus-5-5` |

- The model stays the same for a whole turn, so prompt caching keeps working.
- Replies like "yes, do it" stay on the same tier.
- "Still broken", or a turn with several failed tool calls, moves the next turn up a tier.
- cairn also learns per project: if a kind of task keeps needing a retry on one tier, it starts on the next one up. `/router` shows this history.

You can always choose yourself: `cairn --model strong`, `/model openai/gpt-5.5`, `/model ollama/qwen3-coder:30b`, `/model auto`.

## Using it

The interface takes the whole terminal. The conversation scrolls above the input box. On wide terminals a side panel shows routing, spend, running agents, todos and changed files (toggle it with `ctrl+t`). Run `cairn --inline` to print into normal scrollback instead.

| Key | |
|---|---|
| `enter` | send (queues if cairn is busy) |
| `alt+enter`, `ctrl+j` | new line |
| `esc` | stop the current turn |
| `esc esc` | rewind to an earlier message |
| `shift+tab` | switch between ask, accept edits and plan mode |
| `ctrl+v` | paste an image from the clipboard |
| `pgup`/`pgdn`, mouse wheel | scroll |
| `ctrl+t` | side panel |

Type `@path` to attach a file (images work too) and `!command` to run a shell command and share its output.

Commands: `/model /models /router /mode /agents /agent /cost /budget /premium /compact /clear /undo /rewind /resume /changes /parallel /image /mcp /trust /copy /export /panel /mouse /integrate /init /doctor /refresh /help`.

### Undo and rewind

- `/undo` reverts cairn's last file change.
- `/rewind` (or `esc esc`) goes back to before any earlier message. You can roll back the conversation only, or the conversation and every file cairn changed since then. Your old prompt goes back into the input box so you can edit it.
- `/resume` picks up any saved session. `cairn -c` continues the last one in the current directory.

### Usage-billed models (Fable)

Some models bill per token against cloud credits instead of a flat subscription. cairn ships with `claude-fable-5-2` ($8 / $40 per million tokens) as a fourth tier, **max**, above strong. It is off by default. If you have an Anthropic API key or `ant auth login` with credits, turn it on:

```
/premium on      # saved to your config; /premium off to undo
```

Then only the hardest work goes to it: tasks that score as very hard (several hard-task signals plus an error trace, a long spec or many files), and retries after a strong-tier failure. Everything else stays on the cheaper tiers. If the account has no access or no credits, cairn drops back to the strong tier for that turn and turns premium off for the session. `/budget` still caps spend, and past 80% of a cap max falls back to balanced. You can also pin it (`/model max`), set a different model with `routing.max`, or turn it on in config with `"routing": {"premium": true}`. The desktop app has the same switch in the model menu.

### Spending limits

```
/budget 2        # stop this session at $2
/budget off
```

Above 80% of a limit, hard tasks use the balanced tier instead of strong. At 100%, cairn stops and tells you. A daily limit across all sessions goes in the config (`"budget": {"daily": 10}`).

### Trying a task several ways

```
/parallel fix the flaky login test             # balanced and strong side by side
/parallel 3 add rate limiting to the API       # fast, balanced and strong
/parallel openai/gpt-5.5,anthropic/claude-opus-5-5 port this to TypeScript
```

Each attempt runs in its own git worktree, starting from your current files, including uncommitted changes. When they finish, you see what each one changed and what it cost, and choose one to apply to your working tree, or keep them all as branches. An applied attempt can be undone like any other change.

### Agents

Built in: `explore` (fast and read-only, for searching), `general` (balanced, all tools) and `reviewer` (strong, reads and runs tests). The main agent hands work to them and can run several at once.

Create your own with `/agent new reviews SQL migrations for locking problems`, or write a markdown file in `.cairn/agents/` or `~/.config/cairn/agents/`. Files in `.claude/agents/` also work.

```markdown
---
name: test-writer
description: Writes focused unit tests for a module
tools: read_file, grep, glob, write_file, edit_file, bash
tier: balanced          # fast | balanced | strong, or model: provider/model
---
You write unit tests. Read the module first, match the existing test style...
```

## MCP servers

cairn's agents can use tools from MCP servers. Add them to `~/.config/cairn/config.json`:

```json
{
  "mcp_servers": {
    "github": { "command": "github-mcp-server", "args": ["stdio"], "env": { "GITHUB_TOKEN": "$GITHUB_TOKEN" } },
    "docs":   { "url": "https://example.com/mcp", "headers": { "Authorization": "Bearer $DOCS_TOKEN" } }
  }
}
```

Stdio and streamable HTTP servers are supported. cairn asks before running a server's tools, unless the server marks a tool read-only or you set `"trusted": true`. A project's own `.mcp.json` or `.cairn/config.json` servers start only after you run `/trust` in that project.

## Hooks

Run commands after edits or turns. A failing hook's output goes back to the model so it can fix the problem.

```json
{
  "hooks": [
    { "on": "after_edit", "match": "*.go", "run": "gofmt -w {file}" },
    { "on": "after_edit", "match": "*.ts", "run": "npx prettier --write {file}" },
    { "on": "after_turn", "run": "go test ./...", "timeout": 300 }
  ]
}
```

`after_turn` hooks run only when the turn changed files. Like MCP servers, hooks defined inside a project need `/trust`.

## Use cairn from other agents

```sh
cairn integrate            # Claude Code, Codex, Gemini CLI, Cursor, opencode (whichever you have)
cairn integrate codex      # just one
cairn integrate --status   # or --remove
```

This adds cairn as an MCP server to those tools, keeping their other settings (a `.bak` copy is written first). They get three tools:

- `spawn_agent` runs a cairn agent on a suitable model and returns its report. Several can run at once.
- `ask_model` sends one prompt, with no tools, to a cheap model: summaries, drafts, classification.
- `route` shows which model cairn would use for a task.

Agents started this way can edit files and run read-only commands. Other commands are refused and reported back to the calling agent. Set `CAIRN_MCP_MODE=plan` or `yolo` to change that.

## Scripts and CI

```sh
cairn -p "summarize this failure" < ci.log
cairn -p "add tests for parser.go" --mode auto-edit
```

## Desktop app (beta)

`desktop/` is a desktop version of cairn: the same agent, routing, permissions and sessions, in a window instead of a terminal. It has:

- a sidebar with your projects and past chats
- the conversation, with each message's routing line, tool calls, diffs and permission prompts
- a working line above the input that shows what cairn is doing and for how long; messages you type meanwhile are queued, not lost
- a plan card that tracks the task list, and in plan mode a proposed plan you can approve with one click
- a side panel (⌘.) with routing, spend, todos and changed files

Commands pop up above the input as you type `/`, and `@` completes file names. You can paste or drop images. Chats are saved in the same place as the CLI's, so `cairn -c` and the app share history.

Download it from [cairn.sushii.dev](https://cairn.sushii.dev/#desktop) or the [releases page](https://github.com/codingsushi79/cairn/releases) (macOS 13 or later, Apple silicon and Intel). The beta is signed ad hoc, not notarized, so macOS blocks it the first time: open System Settings → Privacy & Security and click Open Anyway, or run `xattr -dr com.apple.quarantine /Applications/Cairn.app`.

The app updates itself: it checks for a new version shortly after launch (at most every six hours), shows an Update button in the title bar, and installs a verified download and restarts when you click it. You can also use Help → Check for Updates, or turn the automatic check off in Settings. Versions before 0.4.0 don't have this, so install 0.4.0 by hand once.

To build it yourself on macOS, run `scripts/desktop.sh 0.4.0`, which writes `dist/Cairn.app` (universal) and a zip. Linux builds need `libgtk-3-dev` and `libwebkit2gtk-4.1-dev` and are untested.

An app opened from the Finder doesn't get your shell's environment. To find your API keys and installed CLIs, the app reads `PATH` and any unset variables from your login shell when it starts; set `CAIRN_NO_SHELL_ENV=1` to turn that off. Page errors are logged to `~/.local/share/cairn/desktop.log`.

## Config

`~/.config/cairn/config.json`, plus `.cairn/config.json` in a project. `cairn init` writes a starting file.

```json
{
  "model": "auto",
  "permission_mode": "ask",
  "routing": { "prefer": ["anthropic", "openai"], "local_first": true, "strong": "anthropic/claude-opus-5-5" },
  "budget": { "session": 5, "daily": 20 },
  "providers": { "gpu-box": { "type": "openai", "base_url": "http://gpu-box:8000/v1", "local": true } },
  "models": [ { "provider": "gpu-box", "model": "qwen3-coder", "tier": 1 } ]
}
```

## Development

```sh
go test ./...
go build -o cairn .
./scripts/release.sh 0.2.0   # dist/ archives; pushing a v* tag does this in CI and publishes a release
```

The website is `site/index.html`, a single static file.

## License

MIT
