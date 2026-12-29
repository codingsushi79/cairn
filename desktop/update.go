package main

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"time"

	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/codingsushi79/cairn/internal/update"
)

func bundleOK() bool {
	_, err := update.AppBundle()
	return err == nil
}

// autoCheck looks for a new version a few seconds after launch, at most once
// every six hours, and tells the page if there is one.
func (a *App) autoCheck() {
	time.Sleep(6 * time.Second)
	a.mu.Lock()
	skip := a.prefs.NoAutoUpdate || Version == "dev" || time.Since(time.Unix(a.prefs.LastCheck, 0)) < 6*time.Hour
	a.mu.Unlock()
	if skip {
		return
	}
	if info, err := a.CheckUpdate(); err == nil && info["available"] == true {
		wruntime.EventsEmit(a.ctx, "update", map[string]any{"phase": "available", "info": info})
	}
}

// CheckUpdate asks GitHub for a newer desktop build.
func (a *App) CheckUpdate() (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rel, err := update.LatestDesktop(ctx, Version)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pending = rel
	a.prefs.LastCheck = time.Now().Unix()
	a.savePrefs()
	a.mu.Unlock()
	out := map[string]any{"current": Version, "available": rel != nil, "canInstall": Version != "dev" && bundleOK()}
	if rel != nil {
		out["version"] = rel.Version
		out["notes"] = rel.Notes
		out["page"] = rel.Page
		out["size"] = rel.Size
		out["beta"] = rel.Beta
	}
	return out, nil
}

// SetAutoUpdate turns the automatic check on or off.
func (a *App) SetAutoUpdate(on bool) {
	a.mu.Lock()
	a.prefs.NoAutoUpdate = !on
	a.savePrefs()
	a.mu.Unlock()
}

// InstallUpdate downloads and installs the release found by CheckUpdate,
// then restarts the app. Progress goes to the page as "update" events.
func (a *App) InstallUpdate() error {
	a.mu.Lock()
	rel := a.pending
	switch {
	case rel == nil:
		a.mu.Unlock()
		return errors.New("check for updates first")
	case a.running:
		a.mu.Unlock()
		return errors.New("cairn is working. Wait for it to finish, or stop it, then update")
	case a.updating:
		a.mu.Unlock()
		return errors.New("an update is already in progress")
	}
	a.updating = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.updating = false; a.mu.Unlock() }()

	app, err := update.AppBundle()
	if err != nil {
		return errors.New("this build isn't running from Cairn.app, so it can't update itself. Download the new version from the website")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	err = update.InstallDesktop(ctx, rel, app, func(done, total int64) {
		wruntime.EventsEmit(a.ctx, "update", map[string]any{"phase": "download", "done": done, "total": total})
	})
	if err != nil {
		return err
	}
	wruntime.EventsEmit(a.ctx, "update", map[string]any{"phase": "restarting", "version": rel.Version})
	// Relaunch after this process has exited.
	cmd := exec.Command("/bin/sh", "-c", `sleep 1; /usr/bin/open "$1"`, "sh", app)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return errors.New("updated, but couldn't restart: open Cairn again to finish (" + strings.TrimSpace(err.Error()) + ")")
	}
	go func() {
		time.Sleep(600 * time.Millisecond)
		wruntime.Quit(a.ctx)
	}()
	return nil
}
