package agent

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/codingsushi79/cairn/internal/config"
	"github.com/codingsushi79/cairn/internal/tools"
)

// ---------- saved sessions ----------

// SessionInfo describes a saved session.
type SessionInfo struct {
	ID, Title, Cwd string
	Updated        time.Time
	Messages       int
	Path           string
}

// ListSessions returns saved sessions, newest first. With cwd set, only
// sessions from that directory.
func ListSessions(cwd string) []SessionInfo {
	files, _ := filepath.Glob(filepath.Join(sessionsDir(), "*.json"))
	var out []SessionInfo
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			ID, Title, Cwd string
			Updated        time.Time
			Messages       []json.RawMessage
		}
		if json.Unmarshal(b, &s) != nil || (cwd != "" && s.Cwd != cwd) || len(s.Messages) == 0 {
			continue
		}
		out = append(out, SessionInfo{ID: s.ID, Title: s.Title, Cwd: s.Cwd, Updated: s.Updated, Messages: len(s.Messages), Path: f})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out
}

// LoadFile replaces this session's conversation with a saved one.
func (s *Session) LoadFile(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var saved Session
	if err := json.Unmarshal(b, &saved); err != nil {
		return err
	}
	s.ID, s.Created, s.Updated, s.Messages, s.Title, s.Pending = saved.ID, saved.Created, saved.Updated, saved.Messages, saved.Title, saved.Pending
	s.Checkpoints = saved.Checkpoints
	for i := range s.Checkpoints {
		s.Checkpoints[i].Undo = -1
	}
	if saved.Stats != nil {
		s.Stats = saved.Stats
	}
	s.prevTier, s.prevFailures, s.lastOutcome = nil, 0, nil
	return nil
}

// ---------- parallel attempts in git worktrees ----------

// Attempt is one agent's try at a task in its own worktree.
type Attempt struct {
	Index  int
	Model  string // what was asked for: tier or provider/model
	Used   string // the model that ran
	Dir    string
	Branch string
	base   string // commit the attempt started from
	Report string
	Stat   string // git diff --stat
	Files  int
	Add    int
	Del    int
	Cost   float64
	Took   time.Duration
	Err    error
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=cairn", "-c", "user.email=cairn@localhost"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// RepoRoot returns the git top-level directory containing dir.
func RepoRoot(dir string) (string, error) {
	out, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", errors.New("not a git repository: parallel attempts need git worktrees")
	}
	return strings.TrimSpace(out), nil
}

// RunParallel runs the task once per model, each in a fresh git worktree
// that starts from the current working tree (including uncommitted
// changes). Progress is emitted as subagent events under parentID.
func (s *Session) RunParallel(ctx context.Context, task string, models []string, parentID string, emit func(Event)) ([]*Attempt, error) {
	root, err := RepoRoot(s.Cwd)
	if err != nil {
		return nil, err
	}
	// git reports the root with symlinks resolved (/private/var on macOS),
	// so resolve the cwd too before taking the relative path.
	cwd := s.Cwd
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	rel, err := filepath.Rel(root, cwd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("can't place %s inside repository %s", s.Cwd, root)
	}
	// The current uncommitted state, so attempts start where the user is.
	wip, _ := git(root, "diff", "--binary", "HEAD")
	untracked, _ := git(root, "ls-files", "--others", "--exclude-standard", "-z")

	h := sha1.Sum([]byte(root))
	base := filepath.Join(config.DataDir(), "worktrees", hex.EncodeToString(h[:6]))
	id := time.Now().Format("150405")
	attempts := make([]*Attempt, len(models))
	for i, m := range models {
		a := &Attempt{Index: i + 1, Model: m, Dir: filepath.Join(base, fmt.Sprintf("%s-%d", id, i+1)), Branch: fmt.Sprintf("cairn/%s-%d", id, i+1)}
		attempts[i] = a
		if _, err := git(root, "worktree", "add", "-q", "-b", a.Branch, a.Dir, "HEAD"); err != nil {
			a.Err = err
			continue
		}
		if strings.TrimSpace(wip) != "" {
			cmd := exec.Command("git", "-C", a.Dir, "apply", "--whitespace=nowarn")
			cmd.Stdin = strings.NewReader(wip)
			cmd.Run()
		}
		for _, f := range strings.Split(untracked, "\x00") {
			if f == "" {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(root, f)); err == nil && len(b) < 5<<20 {
				os.MkdirAll(filepath.Dir(filepath.Join(a.Dir, f)), 0o755)
				os.WriteFile(filepath.Join(a.Dir, f), b, 0o644)
			}
		}
		git(a.Dir, "add", "-A")
		git(a.Dir, "commit", "-q", "--no-verify", "--allow-empty", "-m", "cairn: starting point")
		out, _ := git(a.Dir, "rev-parse", "HEAD")
		a.base = strings.TrimSpace(out)
	}

	var wg sync.WaitGroup
	var statsMu sync.Mutex
	for _, a := range attempts {
		if a.Err != nil {
			continue
		}
		wg.Add(1)
		go func(a *Attempt) {
			defer wg.Done()
			start := time.Now()
			sub := NewSession(filepath.Join(a.Dir, rel), s.Cfg, s.Reg)
			sub.Mode = "auto-edit"
			if s.Mode == "yolo" {
				sub.Mode = "yolo"
			}
			sub.Budget = 0
			name := fmt.Sprintf("attempt %d", a.Index)
			res := sub.RunAgent(ctx, "general", task, parentID, a.Model, func(e Event) {
				if e.Kind == EvSubagent {
					if a.Used == "" && strings.Contains(e.Text, "/") && !strings.Contains(e.Text, "(") {
						if f := strings.Fields(e.Text); len(f) > 0 {
							a.Used = f[len(f)-1] // "<tier> <provider/model>"
						}
					}
					e.Text = name + ": " + e.Text
				}
				if e.Kind == EvPermission && e.Perm != nil {
					e.Perm.Agent = name
				}
				emit(e)
			})
			a.Took = time.Since(start)
			a.Report = res.Content
			if res.IsError {
				a.Err = errors.New(res.Display)
			}
			cost, _, _ := sub.Totals()
			a.Cost = cost
			statsMu.Lock()
			s.mergeStats(sub)
			statsMu.Unlock()
			git(a.Dir, "add", "-A")
			a.Stat, _ = git(a.Dir, "diff", "--cached", "--stat", a.base)
			num, _ := git(a.Dir, "diff", "--cached", "--numstat", a.base)
			for _, l := range strings.Split(strings.TrimSpace(num), "\n") {
				var add, del int
				if n, _ := fmt.Sscanf(l, "%d\t%d", &add, &del); n == 2 {
					a.Add += add
					a.Del += del
				}
				if l != "" {
					a.Files++
				}
			}
		}(a)
	}
	wg.Wait()
	return attempts, nil
}

func (s *Session) mergeStats(sub *Session) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range sub.Stats {
		st := s.Stats[k]
		if st == nil {
			st = &ModelStats{Model: v.Model, Tier: v.Tier}
			s.Stats[k] = st
		}
		st.Calls += v.Calls
		st.Usage.Add(v.Usage)
		st.Cost += v.Cost
		st.Baseline += v.Baseline
	}
}

// ApplyAttempt copies an attempt's changes into the main working tree.
func (s *Session) ApplyAttempt(a *Attempt) error {
	root, err := RepoRoot(s.Cwd)
	if err != nil {
		return err
	}
	patch, err := git(a.Dir, "diff", "--cached", "--binary", a.base)
	if err != nil {
		return err
	}
	if strings.TrimSpace(patch) == "" {
		return errors.New("that attempt changed nothing")
	}
	check := exec.Command("git", "-C", root, "apply", "--check", "--whitespace=nowarn")
	check.Stdin = strings.NewReader(patch)
	if out, err := check.CombinedOutput(); err != nil {
		return fmt.Errorf("could not apply cleanly (%s); the attempt is kept on branch %s", strings.TrimSpace(string(out)), a.Branch)
	}
	// Snapshot every touched file first so /undo and /rewind work.
	num, _ := git(a.Dir, "diff", "--cached", "--numstat", a.base)
	type change struct {
		path     string
		add, del int
	}
	var changes []change
	for _, l := range strings.Split(strings.TrimSpace(num), "\n") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) != 3 {
			continue
		}
		var add, del int
		fmt.Sscanf(f[0], "%d", &add)
		fmt.Sscanf(f[1], "%d", &del)
		p := filepath.Join(root, f[2])
		s.Env.Snapshot(p)
		changes = append(changes, change{p, add, del})
	}
	cmd := exec.Command("git", "-C", root, "apply", "--whitespace=nowarn")
	cmd.Stdin = strings.NewReader(patch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply: %s", strings.TrimSpace(string(out)))
	}
	for _, c := range changes {
		s.Env.RecordChange(c.path, c.add, c.del)
	}
	return nil
}

// CleanupAttempts removes worktrees and branches. keep is a branch to leave.
func (s *Session) CleanupAttempts(attempts []*Attempt, keep string) {
	root, err := RepoRoot(s.Cwd)
	if err != nil {
		return
	}
	for _, a := range attempts {
		if a == nil || a.Branch == keep {
			continue
		}
		git(root, "worktree", "remove", "--force", a.Dir)
		git(root, "branch", "-D", a.Branch)
	}
	git(root, "worktree", "prune")
}

var _ = tools.KindRead
