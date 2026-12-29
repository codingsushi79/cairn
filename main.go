// cairn is a fast terminal coding agent that works with any AI: hosted APIs,
// local models and installed AI CLIs, routing each task to the cheapest
// model that can do it well.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-isatty"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/integrate"
	"github.com/codingsushi79/cairn/internal/mcp"
	"github.com/codingsushi79/cairn/internal/tui"
	"github.com/codingsushi79/cairn/internal/update"
)

func usage() {
	fmt.Fprintf(os.Stderr, `cairn %s: a coding agent for any AI, routed to the right model for each task

Usage:
  cairn [flags] [prompt]       interactive session (optional first prompt)
  cairn -p "prompt"            run once, print the answer, exit (stdin is appended)
  cairn models                 list available models by tier
  cairn doctor                 show detected providers
  cairn agents                 list agents
  cairn agents new "<desc>"    create an agent from a description
  cairn init                   write a starter ~/.config/cairn/config.json
  cairn integrate [agent…]     give every installed AI CLI (Claude Code, Codex, Gemini CLI,
                               Cursor, opencode) cairn's tools and skill (--status, --remove)
  cairn mcp                    run as an MCP server on stdio
  cairn update                 install the latest release

Flags:
`, tui.Version)
	flag.PrintDefaults()
}

func main() {
	var (
		printMode = flag.String("p", "", "non-interactive: run this prompt and print the result")
		model     = flag.String("model", "", "model: auto | fast | balanced | strong | provider/model")
		mode      = flag.String("mode", "", "permission mode: ask | auto-edit | plan | yolo")
		yolo      = flag.Bool("yolo", false, "allow all edits and commands without asking")
		cont      = flag.Bool("c", false, "continue the most recent session in this directory")
		version   = flag.Bool("version", false, "print version")
		inline    = flag.Bool("inline", os.Getenv("CAIRN_INLINE") != "", "print into normal terminal scrollback instead of taking the full screen")
		noMouse   = flag.Bool("no-mouse", os.Getenv("CAIRN_NO_MOUSE") != "", "full screen without mouse capture (keeps native text selection)")
	)
	flag.Usage = usage
	flag.Parse()
	if *version {
		fmt.Println("cairn", tui.Version)
		return
	}

	cwd, _ := os.Getwd()
	cfg, err := config.Load(cwd)
	if err != nil {
		fatal(err)
	}
	args := flag.Args()
	if len(args) > 0 && args[0] == "init" {
		p, err := config.WriteDefault()
		if err != nil {
			fatal(err)
		}
		fmt.Println("config:", p)
		return
	}

	reg := config.Detect(cfg)
	// Model discovery runs in the background so startup stays instant.
	if !config.CacheExists() {
		// First run: wait briefly so routing knows every model.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		reg.Refresh(ctx)
		cancel()
	} else if !config.CacheFresh() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			reg.Refresh(ctx)
		}()
	}

	s := agent.NewSession(cwd, cfg, reg)
	if *model != "" {
		s.SetPin(*model)
	}
	if *mode != "" {
		s.Mode = *mode
	}
	if *yolo {
		s.Mode = "yolo"
	}

	if len(args) > 0 {
		switch args[0] {
		case "mcp":
			mode := os.Getenv("CAIRN_MCP_MODE")
			if mode == "" {
				mode = "auto-edit"
			}
			srv := &mcp.Server{Version: tui.Version, Log: os.Stderr, NewSession: func(dir string) *agent.Session {
				c, err := config.Load(dir)
				if err != nil {
					c = cfg
				}
				ns := agent.NewSession(dir, c, reg)
				ns.Mode = mode
				return ns
			}}
			if err := srv.Serve(os.Stdin, os.Stdout); err != nil {
				fatal(err)
			}
			return
		case "integrate":
			os.Exit(runIntegrate(args[1:]))
		case "update", "upgrade":
			os.Exit(runUpdate())
		case "models":
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			reg.Refresh(ctx)
			cancel()
			printModels(s)
			return
		case "doctor":
			printDoctor(s)
			return
		case "agents":
			if len(args) > 2 && args[1] == "new" {
				createAgent(s, strings.Join(args[2:], " "))
				return
			}
			for _, d := range s.Defs {
				tier := "balanced"
				if d.Tier != nil {
					tier = d.Tier.String()
				}
				fmt.Printf("%-16s %-9s %s\n", d.Name, tier, d.Description)
			}
			return
		}
	}

	if *cont {
		if err := s.LoadLatest(); err != nil {
			fmt.Fprintln(os.Stderr, "cairn:", err)
		}
	}

	if *printMode != "" || !isatty.IsTerminal(os.Stdout.Fd()) && len(args) > 0 {
		prompt := *printMode
		if prompt == "" {
			prompt = strings.Join(args, " ")
		}
		if b := readPipedStdin(); len(b) > 0 {
			prompt += "\n\n<stdin>\n" + string(b) + "\n</stdin>"
		}
		for name, err := range s.ConnectMCP() {
			fmt.Fprintf(os.Stderr, "cairn: mcp %s: %v\n", name, err)
		}
		s.OnHook = func(event, cmd, failure string) {
			if failure != "" {
				fmt.Fprintf(os.Stderr, "cairn: hook failed (%s): %s\n", cmd, failure)
			}
		}
		code := runHeadless(s, prompt)
		s.CloseMCP()
		os.Exit(code)
	}

	m := tui.New(s, *cont, tui.Options{Inline: *inline, NoMouse: *noMouse})
	var popts []tea.ProgramOption
	if !*inline {
		popts = append(popts, tea.WithAltScreen())
		if !*noMouse {
			popts = append(popts, tea.WithMouseCellMotion())
		}
	}
	p := tea.NewProgram(m, popts...)
	if len(args) > 0 {
		first := strings.Join(args, " ")
		go func() {
			time.Sleep(50 * time.Millisecond)
			p.Send(tui.SubmitMsg(first))
		}()
	}
	if _, err := p.Run(); err != nil {
		fatal(err)
	}
	m.Close()
	if m.ExitSummary != "" {
		fmt.Println(m.ExitSummary)
	}
}

// readPipedStdin returns piped input. An open pipe that sends nothing (CI
// runners, scripts) must not hang the run, so wait briefly for a first byte.
func readPipedStdin() []byte {
	if isatty.IsTerminal(os.Stdin.Fd()) {
		return nil
	}
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&(os.ModeNamedPipe|os.ModeType) == os.ModeCharDevice {
		return nil
	}
	first := make(chan []byte, 1)
	go func() {
		buf := make([]byte, 1)
		n, _ := os.Stdin.Read(buf)
		first <- buf[:n]
	}()
	select {
	case b := <-first:
		if len(b) == 0 {
			return nil
		}
		rest, _ := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
		return append(b, rest...)
	case <-time.After(300 * time.Millisecond):
		return nil
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "cairn:", err)
	os.Exit(1)
}

// runHeadless prints the answer to stdout and progress to stderr.
func runHeadless(s *agent.Session, prompt string) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	tty := isatty.IsTerminal(os.Stderr.Fd())
	dim := func(s string) string {
		if tty {
			return "\x1b[2m" + s + "\x1b[0m"
		}
		return s
	}
	code := 0
	done := make(chan struct{})
	emit := func(e agent.Event) {
		switch e.Kind {
		case agent.EvTurnStart:
			fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("%s · %s · %s", e.Decision.Tier, e.Decision.Model.ID, e.Decision.Reason)))
		case agent.EvText:
			if e.Agent == "" {
				fmt.Print(e.Text)
			}
		case agent.EvToolEnd:
			if e.Agent == "" {
				mark := "ok"
				if e.Result.IsError {
					mark = "error"
				}
				fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("\n%s %s · %s", mark, e.Label, e.Result.Display)))
			}
		case agent.EvExternal:
			fmt.Fprintln(os.Stderr, dim("\n• "+e.Label+" "+e.Text))
		case agent.EvNotice:
			fmt.Fprintln(os.Stderr, "warning:", e.Text)
		case agent.EvPermission:
			fmt.Fprintln(os.Stderr, dim("denied (non-interactive; use --mode auto-edit or --yolo): "+e.Perm.Label))
			e.Perm.Reply <- agent.PermReply{Decision: agent.PermDeny, Feedback: "Running non-interactively; this action is not permitted. Do what you can without it and explain what's left."}
		case agent.EvTurnEnd:
			fmt.Println()
			if e.Err != nil {
				fmt.Fprintln(os.Stderr, "cairn:", e.Err)
				code = 1
				if errors.Is(e.Err, context.Canceled) {
					code = 130
				}
			}
			if t := e.Turn; t != nil {
				fmt.Fprintln(os.Stderr, dim(fmt.Sprintf("%s · %d in · %d out · $%.4f", t.Duration.Round(100*time.Millisecond), t.Usage.InputTokens+t.Usage.CacheReadTokens+t.Usage.CacheWriteTokens, t.Usage.OutputTokens, t.Cost)))
			}
			close(done)
		}
	}
	go s.RunTurn(ctx, prompt, emit)
	<-done
	return code
}

func printModels(s *agent.Session) {
	tbl := s.Router.Table()
	fmt.Println("Routing:")
	for _, t := range []config.Tier{config.TierFast, config.TierBalanced, config.TierStrong, config.TierMax} {
		if m, ok := tbl[t]; ok {
			fmt.Printf("  %-9s %s\n", t, m.ID)
		} else if t != config.TierMax {
			fmt.Printf("  %-9s (none)\n", t)
		} else if s.Reg.HasPremium() {
			fmt.Printf("  %-9s off (usage-billed; turn on with /premium on or routing.premium)\n", t)
		}
	}
	fmt.Println("\nAvailable models:")
	for _, m := range s.Reg.Models() {
		price := ""
		switch {
		case m.Agentic:
			price = "external agent"
		case m.Local:
			price = "local"
		case m.Priced():
			price = fmt.Sprintf("$%g / $%g per M tokens", m.In, m.Out)
		}
		if m.Premium {
			price += " (usage-billed)"
		}
		fmt.Printf("  %-50s %-9s %s\n", m.ID, m.Tier, price)
	}
}

func printDoctor(s *agent.Session) {
	if len(s.Reg.Status) == 0 {
		fmt.Println("No providers detected.")
	}
	for _, st := range s.Reg.Status {
		fmt.Printf("  %-14s %-6s %s\n", st.Name, st.Kind, st.Detail)
	}
	fmt.Printf("\nconfig: %s/config.json\n", config.ConfigDir())
	fmt.Println("Set any of: ANTHROPIC_API_KEY (or `ant auth login`), OPENAI_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY, GROQ_API_KEY, DEEPSEEK_API_KEY, XAI_API_KEY, MISTRAL_API_KEY, TOGETHER_API_KEY, CEREBRAS_API_KEY; run Ollama or LM Studio; or install claude/codex/gemini CLIs.")
}

func createAgent(s *agent.Session, desc string) {
	m, ok := s.Router.ForTier(config.TierBalanced)
	if !ok {
		fatal(errors.New("no model available"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	path, err := agent.GenerateDef(ctx, s.Reg.Provider(m.Provider), m.Model, s.Cwd, desc)
	if err != nil {
		fatal(err)
	}
	fmt.Println("created", path)
}

// runIntegrate installs cairn's MCP server into other AI agents.
func runIntegrate(args []string) int {
	remove, status := false, false
	var names []string
	for _, a := range args {
		switch a {
		case "--remove", "-r", "remove":
			remove = true
		case "--status", "status":
			status = true
		default:
			names = append(names, a)
		}
	}
	self, err := os.Executable()
	if err != nil {
		fatal(err)
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	ok := "\x1b[32mok\x1b[0m"
	bad := "\x1b[31mfail\x1b[0m"
	dim := func(s string) string { return "\x1b[2m" + s + "\x1b[0m" }
	want := map[string]bool{}
	for _, n := range names {
		if n == "all" {
			want = nil
			break
		}
		want[n] = true
	}
	code, did := 0, 0
	for _, t := range integrate.Targets() {
		explicit := want != nil && want[t.Name]
		if want != nil && len(want) > 0 && !explicit {
			continue
		}
		if !explicit && !t.Detected() {
			if status {
				fmt.Printf("  %-9s %s\n", t.Name, dim("not installed"))
			}
			continue
		}
		did++
		switch {
		case status:
			tools, skill := t.Check(), t.SkillInstalled()
			switch {
			case tools && skill:
				fmt.Printf("  %s %-9s tools and skill installed\n", ok, t.Name)
			case tools || skill:
				fmt.Printf("  %s %-9s %s\n", dim("~"), t.Name, dim(fmt.Sprintf("partly set up (tools %v, skill %v) · cairn integrate %s", tools, skill, t.Name)))
			default:
				fmt.Printf("  %s %-9s %s\n", dim("·"), t.Name, dim("not set up · cairn integrate "+t.Name))
			}
		case remove:
			t.RemoveSkill()
			where, err := t.Remove()
			if err != nil {
				fmt.Printf("  %s %-9s %v\n", bad, t.Name, err)
				code = 1
				continue
			}
			fmt.Printf("  %s %-9s removed %s\n", ok, t.Name, dim(where))
		default:
			where, err := t.Add(self)
			if err != nil {
				fmt.Printf("  %s %-9s %v\n", bad, t.Name, err)
				code = 1
				continue
			}
			skill, serr := t.InstallSkill()
			if serr != nil {
				fmt.Printf("  %s %-9s tools ok, skill failed: %v\n", bad, t.Name, serr)
				code = 1
				continue
			}
			fmt.Printf("  %s %-9s %s\n", ok, t.Name, dim(where+" + skill"))
			_ = skill
		}
	}
	if did == 0 {
		fmt.Println("No supported agents found (claude, codex, gemini, cursor-agent, opencode). Name one to install anyway: cairn integrate codex")
		return 1
	}
	if !status && !remove && code == 0 {
		fmt.Println()
		fmt.Println("  Restart those agents. They now have cairn's skill and tools:")
		fmt.Println("    spawn_agent  run an explore / general / reviewer agent on a right-sized model")
		fmt.Println("    ask_model    one-shot prompt to a cheap model (summaries, drafts, bulk text)")
		fmt.Println("    route        see which model cairn would pick")
		fmt.Println(dim("  Delegated agents may edit files but can't run state-changing commands."))
		fmt.Println(dim("  Set CAIRN_MCP_MODE=yolo or plan to change that. Undo: cairn integrate --remove"))
	}
	return code
}

func runUpdate() int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	latest, err := update.Latest(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cairn update:", err)
		return 1
	}
	if !update.Newer(latest, tui.Version) {
		fmt.Printf("cairn %s is the latest version.\n", tui.Version)
		return 0
	}
	exe, err := os.Executable()
	if err != nil {
		fatal(err)
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	if strings.Contains(exe, string(filepath.Separator)+"go-build") {
		fmt.Fprintln(os.Stderr, "cairn update: running from `go run`; install a release first")
		return 1
	}
	fmt.Printf("Updating cairn %s → %s…\n", tui.Version, latest)
	if err := update.Install(ctx, latest, exe); err != nil {
		fmt.Fprintln(os.Stderr, "cairn update:", err)
		return 1
	}
	fmt.Printf("Installed cairn %s at %s\n", latest, exe)
	// Refresh tools and skills in every agent, using the new binary.
	if out, err := exec.Command(exe, "integrate").CombinedOutput(); err == nil {
		fmt.Print(string(out))
	}
	return 0
}
