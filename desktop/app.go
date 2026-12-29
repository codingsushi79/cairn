package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/codingsushi79/cairn/internal/agent"
	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/update"
)

// App is bound to the page: its exported methods are callable from app.js.
type App struct {
	ctx context.Context

	mu      sync.Mutex
	s       *agent.Session
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
	perms   map[string]*agent.PermRequest
	prefs   prefs
	files   []string // project file list for @ mentions, cached

	updating bool
	pending  *update.DesktopRelease // newest release found, if any
}

type prefs struct {
	Project string   `json:"project,omitempty"`
	Recent  []string `json:"recent,omitempty"`
	Mode    string   `json:"mode,omitempty"`
	Model   string   `json:"model,omitempty"`
	Writer  string   `json:"writer,omitempty"`
	// SetupVersion is the app version that last installed the CLI and
	// connected the other AI CLIs.
	SetupVersion string `json:"setup_version,omitempty"`
	// Updates: auto-check is on unless NoAutoUpdate; LastCheck is unix seconds.
	NoAutoUpdate bool  `json:"no_auto_update,omitempty"`
	LastCheck    int64 `json:"last_check,omitempty"`
}

func NewApp() *App { return &App{perms: map[string]*agent.PermRequest{}} }

func prefsFile() string { return filepath.Join(config.DataDir(), "desktop.json") }

func (a *App) savePrefs() {
	b, _ := json.MarshalIndent(a.prefs, "", "  ")
	_ = os.MkdirAll(filepath.Dir(prefsFile()), 0o755)
	_ = os.WriteFile(prefsFile(), b, 0o644)
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	if b, err := os.ReadFile(prefsFile()); err == nil {
		_ = json.Unmarshal(b, &a.prefs)
	}
	if p := a.prefs.Project; p != "" {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			if err := a.openProject(p); err != nil {
				a.toast(err.Error())
			}
		}
	}
	go a.setupCLIs()
	go a.autoCheck()
}

func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	s := a.s
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	if s != nil {
		_ = s.Save()
		s.CloseMCP()
	}
}

func (a *App) menu(action string) { wruntime.EventsEmit(a.ctx, "menu", action) }

func (a *App) toast(msg string) { wruntime.EventsEmit(a.ctx, "toast", msg) }

// ---------- projects and sessions ----------

// openProject loads a project's config and providers and starts a new chat
// there. Caller must not hold a.mu.
func (a *App) openProject(dir string) error {
	dir, _ = filepath.Abs(dir)
	cfg, err := config.Load(dir)
	if err != nil {
		return err
	}
	reg := config.Detect(cfg)
	if !config.CacheExists() {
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
	s := agent.NewSession(dir, cfg, reg)
	a.applyPrefs(s)

	a.mu.Lock()
	old := a.s
	a.s = s
	a.files = nil
	a.prefs.Project = dir
	a.prefs.Recent = pushRecent(a.prefs.Recent, dir)
	a.savePrefs()
	a.mu.Unlock()
	if old != nil {
		_ = old.Save()
		go old.CloseMCP()
	}
	go a.connectMCP(s)
	return nil
}

func (a *App) applyPrefs(s *agent.Session) {
	s.OnHook = func(event, cmd, failure string) {
		wruntime.EventsEmit(a.ctx, "turn", map[string]any{"k": "hook", "sid": s.ID, "label": cmd, "fail": failure})
	}
	if a.prefs.Mode != "" {
		s.Mode = a.prefs.Mode
	}
	if a.prefs.Model != "" && a.prefs.Model != "auto" {
		s.SetPin(a.prefs.Model)
	}
	s.SetWriter(a.prefs.Writer)
}

func (a *App) connectMCP(s *agent.Session) {
	for name, err := range s.ConnectMCP() {
		a.toast(fmt.Sprintf("MCP server %s didn't start: %v", name, err))
	}
	if len(s.MCP) > 0 {
		a.pushState()
	}
}

func pushRecent(list []string, dir string) []string {
	out := []string{dir}
	for _, d := range list {
		if d != dir && len(out) < 8 {
			out = append(out, d)
		}
	}
	return out
}

// fresh makes a new chat in the current project, keeping its settings and
// MCP connections. Caller holds a.mu.
func (a *App) fresh() *agent.Session {
	old := a.s
	s := agent.NewSession(old.Cwd, old.Cfg, old.Reg)
	s.Mode, s.Budget, s.MCP, s.OnHook = old.Mode, old.Budget, old.MCP, old.OnHook
	s.SetPin(old.LivePin())
	s.SetWriter(old.LiveWriter())
	return s
}

// waitIdle stops a running turn and waits for it to finish.
func (a *App) waitIdle() {
	a.mu.Lock()
	running, cancel, done := a.running, a.cancel, a.done
	a.mu.Unlock()
	if !running {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
	}
}

// LogError records an error from the page in desktop.log, for bug reports.
func (a *App) LogError(msg string) {
	p := filepath.Join(config.DataDir(), "desktop.log")
	if st, err := os.Stat(p); err == nil && st.Size() > 1<<20 {
		_ = os.Rename(p, p+".1")
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s page: %s\n", time.Now().Format(time.RFC3339), Version, clipText(msg, 2000))
	if os.Getenv("CAIRN_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "page error:", msg)
	}
}

// Init is called by the page when it loads.
func (a *App) Init() map[string]any {
	if os.Getenv("CAIRN_DEBUG") != "" {
		fmt.Fprintln(os.Stderr, "page called Init")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]any{
		"version":    Version,
		"os":         runtime.GOOS,
		"recent":     a.recentList(),
		"chromaCSS":  chromaCSS(),
		"configDir":  config.ConfigDir(),
		"autoUpdate": !a.prefs.NoAutoUpdate,
		"canUpdate":  Version != "dev" && runtime.GOOS == "darwin" && bundleOK(),
	}
	if a.s != nil {
		out["state"] = a.stateLocked()
		out["history"] = historyItems(a.s)
		out["models"] = modelList(a.s.Reg)
	}
	return out
}

type recentItem struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Show string `json:"show"`
}

func (a *App) recentList() []recentItem {
	var out []recentItem
	for _, d := range a.prefs.Recent {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			out = append(out, recentItem{Path: d, Name: filepath.Base(d), Show: tildePath(d)})
		}
	}
	return out
}

// ChooseProject asks for a folder and opens it.
func (a *App) ChooseProject() (map[string]any, error) {
	dir, err := wruntime.OpenDirectoryDialog(a.ctx, wruntime.OpenDialogOptions{
		Title:                "Open a project folder",
		CanCreateDirectories: true,
	})
	if err != nil || dir == "" {
		return nil, err
	}
	return a.SetProject(dir)
}

// SetProject switches to a project folder and starts a new chat there.
func (a *App) SetProject(dir string) (map[string]any, error) {
	a.waitIdle()
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s isn't a folder", dir)
	}
	if err := a.openProject(dir); err != nil {
		return nil, err
	}
	return a.Init(), nil
}

// NewChat starts a new conversation in the current project.
func (a *App) NewChat() map[string]any {
	a.waitIdle()
	a.mu.Lock()
	if a.s != nil {
		_ = a.s.Save()
		a.s = a.fresh()
	}
	a.mu.Unlock()
	return a.Init()
}

type sessionItem struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	When     string `json:"when"`
	Updated  int64  `json:"updated"`
	Messages int    `json:"messages"`
	Path     string `json:"path"`
	Project  string `json:"project"`
}

// Sessions lists saved chats, for this project or all of them.
func (a *App) Sessions(all bool) []sessionItem {
	a.mu.Lock()
	cwd := ""
	if a.s != nil && !all {
		cwd = a.s.Cwd
	}
	a.mu.Unlock()
	if cwd == "" && !all {
		return nil
	}
	var out []sessionItem
	for _, si := range agent.ListSessions(cwd) {
		title := si.Title
		if title == "" {
			title = "Untitled chat"
		}
		out = append(out, sessionItem{ID: si.ID, Title: title, When: ago(si.Updated), Updated: si.Updated.Unix(), Messages: si.Messages, Path: si.Path, Project: tildePath(si.Cwd)})
		if len(out) == 200 {
			break
		}
	}
	return out
}

// OpenSession resumes a saved chat. A chat from another project switches
// to that project.
func (a *App) OpenSession(path string) (map[string]any, error) {
	a.waitIdle()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var head struct{ Cwd string }
	_ = json.Unmarshal(b, &head)
	a.mu.Lock()
	cur := ""
	if a.s != nil {
		cur = a.s.Cwd
	}
	a.mu.Unlock()
	if head.Cwd != "" && head.Cwd != cur {
		if st, err := os.Stat(head.Cwd); err == nil && st.IsDir() {
			if err := a.openProject(head.Cwd); err != nil {
				return nil, err
			}
		}
	}
	a.mu.Lock()
	if a.s == nil {
		a.mu.Unlock()
		return nil, errors.New("open a project folder first")
	}
	_ = a.s.Save()
	s := a.fresh()
	if err := s.LoadFile(path); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	a.s = s
	a.mu.Unlock()
	return a.Init(), nil
}

// ---------- turns ----------

// Send starts a turn. It returns the checkpoint index the turn will use, so
// the page can offer to rewind to it.
func (a *App) Send(text string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return 0, errors.New("open a project folder first")
	}
	if a.running {
		return 0, errors.New("cairn is still working on the last message")
	}
	s := a.s
	prompt := expandMentions(s, text)
	cp := len(s.Checkpoints)
	ctx, cancel := context.WithCancel(context.Background())
	a.running, a.cancel, a.done = true, cancel, make(chan struct{})
	st := &stream{a: a, s: s, done: a.done}
	go s.RunTurn(ctx, prompt, st.emit)
	return cp, nil
}

// Stop interrupts the running turn.
func (a *App) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running && a.cancel != nil {
		a.cancel()
	}
}

// ReplyPerm answers a permission request: allow, always or deny.
func (a *App) ReplyPerm(id, decision, feedback string) {
	a.mu.Lock()
	req := a.perms[id]
	delete(a.perms, id)
	a.mu.Unlock()
	if req == nil {
		return
	}
	d := agent.PermDeny
	switch decision {
	case "allow":
		d = agent.PermAllow
	case "always":
		d = agent.PermAllowAlways
	}
	select {
	case req.Reply <- agent.PermReply{Decision: d, Feedback: strings.TrimSpace(feedback)}:
	default:
	}
}

// SetMode sets the permission mode: ask, auto-edit, plan or yolo.
func (a *App) SetMode(mode string) {
	switch mode {
	case "ask", "auto-edit", "plan", "yolo":
	default:
		return
	}
	a.mu.Lock()
	if a.s != nil {
		a.s.Mode = mode
	}
	a.prefs.Mode = mode
	a.savePrefs()
	a.mu.Unlock()
	a.pushState()
}

// SetModel pins a tier or provider/model; "auto" routes per message.
func (a *App) SetModel(pin string) {
	a.mu.Lock()
	if a.s != nil {
		a.s.SetPin(pin)
	}
	a.prefs.Model = pin
	a.savePrefs()
	a.mu.Unlock()
	a.pushState()
}

// SetWriter picks the model that writes final replies ("off" for none).
func (a *App) SetWriter(w string) {
	a.mu.Lock()
	if a.s != nil {
		a.s.SetWriter(w)
	}
	a.prefs.Writer = w
	a.savePrefs()
	a.mu.Unlock()
	a.pushState()
}

// SetPremium turns routing to usage-billed models (such as Claude Fable) on
// or off, and remembers the choice.
func (a *App) SetPremium(on bool) error {
	a.mu.Lock()
	if a.s != nil {
		a.s.Cfg.Routing.Premium = on
	}
	a.mu.Unlock()
	err := config.SetUserRouting("premium", on)
	a.pushState()
	return err
}

// SetBudget caps this chat's spend in dollars; 0 removes the cap.
func (a *App) SetBudget(dollars float64) {
	a.mu.Lock()
	if a.s != nil && dollars >= 0 {
		a.s.Budget = dollars
	}
	a.mu.Unlock()
	a.pushState()
}

// Undo reverts the most recent file change.
func (a *App) Undo() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return "", errors.New("nothing to undo")
	}
	if a.running {
		return "", errors.New("wait for cairn to finish first")
	}
	p, err := a.s.Env.Undo()
	go a.pushState()
	return p, err
}

type checkpointItem struct {
	Index    int    `json:"index"`
	Prompt   string `json:"prompt"`
	When     string `json:"when"`
	CanFiles bool   `json:"canFiles"`
}

// Checkpoints lists the turns that can be rewound to, newest first.
func (a *App) Checkpoints() []checkpointItem {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return nil
	}
	var out []checkpointItem
	for i := len(a.s.Checkpoints) - 1; i >= 0; i-- {
		cp := a.s.Checkpoints[i]
		out = append(out, checkpointItem{Index: i, Prompt: clipText(stripContext(cp.Prompt), 200), When: ago(cp.Time), CanFiles: cp.Undo >= 0})
	}
	return out
}

// Rewind drops a turn and everything after it, optionally reverting the
// file changes made since. It returns the prompt to put back in the input.
func (a *App) Rewind(index int, files bool) (map[string]any, error) {
	a.waitIdle()
	a.mu.Lock()
	if a.s == nil || index < 0 || index >= len(a.s.Checkpoints) {
		a.mu.Unlock()
		return nil, errors.New("that turn can't be rewound")
	}
	prompt := stripContext(a.s.Checkpoints[index].Prompt)
	reverted, err := a.s.Rewind(index, files)
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	out := a.Init()
	out["prompt"] = prompt
	out["reverted"] = reverted
	return out, nil
}

// Compact summarizes the conversation with the fast model to free context.
func (a *App) Compact() error {
	a.mu.Lock()
	if a.s == nil || a.running {
		a.mu.Unlock()
		return errors.New("nothing to compact right now")
	}
	s := a.s
	a.running = true
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	err := s.Compact(ctx)
	a.mu.Lock()
	a.running = false
	a.mu.Unlock()
	a.pushState()
	return err
}

// ---------- images and files ----------

type imageChip struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

func (a *App) chipsLocked() []imageChip {
	var out []imageChip
	for _, img := range a.s.PendingImages {
		out = append(out, imageChip{Name: filepath.Base(img.Path), URL: "data:" + img.MediaType + ";base64," + img.Data})
	}
	return out
}

func (a *App) attach(path string) error {
	img, err := agent.AttachImage(path)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return errors.New("open a project folder first")
	}
	a.s.PendingImages = append(a.s.PendingImages, img)
	return nil
}

// PickImages opens a file dialog and attaches the chosen images.
func (a *App) PickImages() ([]imageChip, error) {
	paths, err := wruntime.OpenMultipleFilesDialog(a.ctx, wruntime.OpenDialogOptions{
		Title:   "Attach images",
		Filters: []wruntime.FileFilter{{DisplayName: "Images", Pattern: "*.png;*.jpg;*.jpeg;*.gif;*.webp"}},
	})
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		if err := a.attach(p); err != nil {
			return a.Images(), err
		}
	}
	return a.Images(), nil
}

// PasteImage attaches an image pasted into the input (base64 data).
func (a *App) PasteImage(mediaType, data string) ([]imageChip, error) {
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}[mediaType]
	if ext == "" {
		return a.Images(), errors.New("unsupported image type " + mediaType)
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return a.Images(), err
	}
	dir := filepath.Join(config.DataDir(), "pasted")
	_ = os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, time.Now().Format("20060102-150405.000")+ext)
	if err := os.WriteFile(p, raw, 0o644); err != nil {
		return a.Images(), err
	}
	return a.Images(), a.attach(p)
}

// DropPaths attaches dropped images and returns @mentions for other files.
func (a *App) DropPaths(paths []string) (map[string]any, error) {
	var mentions []string
	var firstErr error
	for _, p := range paths {
		if imageExt[strings.ToLower(filepath.Ext(p))] {
			if err := a.attach(p); err != nil && firstErr == nil {
				firstErr = err
			}
			continue
		}
		a.mu.Lock()
		rel := p
		if a.s != nil {
			rel = a.s.Env.Rel(p)
		}
		a.mu.Unlock()
		if strings.ContainsAny(rel, " \t") {
			continue
		}
		mentions = append(mentions, "@"+rel)
	}
	return map[string]any{"images": a.Images(), "mentions": mentions}, firstErr
}

// Images lists the images attached to the next message.
func (a *App) Images() []imageChip {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return nil
	}
	return a.chipsLocked()
}

// RemoveImage drops an attached image.
func (a *App) RemoveImage(i int) []imageChip {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return nil
	}
	if i >= 0 && i < len(a.s.PendingImages) {
		a.s.PendingImages = append(a.s.PendingImages[:i], a.s.PendingImages[i+1:]...)
	}
	return a.chipsLocked()
}

// Files lists project files for @ completion.
func (a *App) Files() []string {
	a.mu.Lock()
	if a.s == nil {
		a.mu.Unlock()
		return nil
	}
	if a.files != nil {
		defer a.mu.Unlock()
		return a.files
	}
	cwd := a.s.Cwd
	a.mu.Unlock()
	files := listFiles(cwd, 5000)
	a.mu.Lock()
	a.files = files
	a.mu.Unlock()
	return files
}

// OpenPath opens a project file, or the config folder, with the system's
// default app.
func (a *App) OpenPath(p string) error {
	a.mu.Lock()
	var abs string
	switch {
	case p == "config":
		abs = config.ConfigDir()
		_ = os.MkdirAll(abs, 0o755)
	case a.s != nil:
		abs = a.s.Env.Abs(p)
		if rel, err := filepath.Rel(a.s.Cwd, abs); err != nil || strings.HasPrefix(rel, "..") {
			a.mu.Unlock()
			return errors.New("only files inside the project can be opened")
		}
	}
	a.mu.Unlock()
	if abs == "" {
		return errors.New("nothing to open")
	}
	opener := "xdg-open"
	switch runtime.GOOS {
	case "darwin":
		opener = "open"
	case "windows":
		return exec.Command("cmd", "/c", "start", "", abs).Start()
	}
	return exec.Command(opener, abs).Start()
}

// ---------- state for the side panel and status line ----------

func (a *App) pushState() {
	a.mu.Lock()
	if a.s == nil {
		a.mu.Unlock()
		return
	}
	st := a.stateLocked()
	a.mu.Unlock()
	wruntime.EventsEmit(a.ctx, "state", st)
}

// State returns the side panel and status line data.
func (a *App) State() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return nil
	}
	return a.stateLocked()
}

func (a *App) stateLocked() map[string]any {
	s := a.s
	cost, baseline, u := s.Totals()
	var routing []map[string]any
	tbl := s.Router.Table()
	for _, t := range []config.Tier{config.TierFast, config.TierBalanced, config.TierStrong, config.TierMax} {
		if _, ok := tbl[t]; !ok && t == config.TierMax {
			continue // only shown when a usage-billed model is available
		}
		row := map[string]any{"tier": t.String()}
		if m, ok := tbl[t]; ok {
			row["model"] = m.ID
			row["local"] = m.Local
			row["agentic"] = m.Agentic
		}
		routing = append(routing, row)
	}
	var changes []map[string]any
	for _, c := range s.Env.Changes() {
		changes = append(changes, map[string]any{"path": c.Path, "add": c.Add, "del": c.Del})
	}
	var stats []map[string]any
	for _, m := range s.StatsList() {
		stats = append(stats, map[string]any{"model": m.Model, "calls": m.Calls, "cost": m.Cost, "tier": m.Tier.String()})
	}
	var mcp []string
	for _, c := range s.MCP {
		mcp = append(mcp, c.Name)
	}
	pin := s.LivePin()
	if pin == "" {
		pin = "auto"
	}
	writer := s.LiveWriter()
	if writer == "" {
		writer = "off"
	}
	return map[string]any{
		"sid":       s.ID,
		"title":     s.Title,
		"project":   s.Cwd,
		"name":      filepath.Base(s.Cwd),
		"show":      tildePath(s.Cwd),
		"branch":    gitBranch(s.Cwd),
		"mode":      s.Mode,
		"pin":       pin,
		"writer":    writer,
		"running":   a.running,
		"routing":   routing,
		"cost":      cost,
		"baseline":  baseline,
		"tokensIn":  u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens,
		"tokensOut": u.OutputTokens,
		"budget":    s.Budget,
		"daily":     agent.DailySpend(),
		"changes":   changes,
		"todos":     s.Env.Todos,
		"undo":      s.Env.UndoDepth(),
		"stats":     stats,
		"mcp":       mcp,
		"canRewind": len(s.Checkpoints) > 0,
		"images":    a.chipsLocked(),
		"providers": providerList(s.Reg),
		"premium":   s.Cfg.Routing.Premium,
		"premiumOK": s.Reg.HasPremium(),
	}
}

func providerList(reg *config.Registry) []map[string]any {
	var out []map[string]any
	for _, p := range reg.Status {
		out = append(out, map[string]any{"name": p.Name, "kind": p.Kind, "detail": p.Detail})
	}
	return out
}

func modelList(reg *config.Registry) []map[string]any {
	var out []map[string]any
	for _, m := range reg.Models() {
		out = append(out, map[string]any{"id": m.ID, "tier": m.Tier.String(), "local": m.Local, "agentic": m.Agentic})
	}
	return out
}

// Models lists every available model, for the picker.
func (a *App) Models() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.s == nil {
		return nil
	}
	return modelList(a.s.Reg)
}
