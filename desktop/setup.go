package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/codingsushi79/cairn/internal/integrate"
	"github.com/codingsushi79/cairn/internal/update"
)

// bundledCLI returns the cairn CLI shipped inside the app, if any.
func bundledCLI() string {
	app, err := update.AppBundle()
	if err != nil {
		return ""
	}
	p := filepath.Join(app, "Contents", "Resources", "cairn")
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

func cliVersion(bin string) string {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "cairn ")
}

func copyExec(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// setupCLIs runs once per app version (first launch and after each update):
// it puts the bundled cairn command in ~/.local/bin when it's missing or
// older, then gives every installed AI CLI cairn's tools and skill.
func (a *App) setupCLIs() {
	a.mu.Lock()
	done := a.prefs.SetupVersion == Version
	a.mu.Unlock()
	if done || Version == "dev" {
		return
	}
	cli := ""
	if b := bundledCLI(); b != "" {
		home, _ := os.UserHomeDir()
		dst := filepath.Join(home, ".local", "bin", "cairn")
		if p, err := exec.LookPath("cairn"); err == nil {
			dst = p // update the one already on PATH
		}
		if p, err := filepath.EvalSymlinks(dst); err == nil {
			dst = p
		}
		if cliVersion(dst) != cliVersion(b) {
			if err := copyExec(b, dst); err != nil {
				a.toast("Couldn't install the cairn command: " + err.Error())
				dst = b
			}
		}
		cli = dst
	} else if p, err := exec.LookPath("cairn"); err == nil {
		cli = p
	}
	if cli == "" {
		return
	}
	var ok []string
	var bad []string
	for _, r := range integrate.Setup(cli) {
		if r.Err != nil {
			bad = append(bad, r.Agent)
		} else {
			ok = append(ok, r.Agent)
		}
	}
	a.mu.Lock()
	a.prefs.SetupVersion = Version
	a.savePrefs()
	a.mu.Unlock()
	if len(ok) > 0 {
		wruntime.EventsEmit(a.ctx, "toast", fmt.Sprintf("Connected to %s. Restart them to pick up cairn's tools and skill.", strings.Join(ok, ", ")))
	}
	if len(bad) > 0 {
		a.toast("Couldn't connect " + strings.Join(bad, ", ") + ". Run `cairn integrate` for details.")
	}
}
