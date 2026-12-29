// Command cairn-desktop is the desktop app for cairn (beta). It runs the
// same agent as the CLI, with a window in place of the terminal.
package main

import (
	"embed"
	"io/fs"
	"log"
	"os/exec"
	"runtime"
	"strings"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/menu/keys"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

//go:embed all:frontend
var assets embed.FS

func main() {
	loadShellEnv()
	front, err := fs.Sub(assets, "frontend")
	if err != nil {
		log.Fatal(err)
	}
	app := NewApp()

	bg := &options.RGBA{R: 251, G: 250, B: 247, A: 255}
	if systemDark() {
		bg = &options.RGBA{R: 22, G: 24, B: 27, A: 255}
	}
	// On macOS the window is translucent so the sidebar gets the system's
	// vibrancy; the page paints every other area itself.
	if runtime.GOOS == "darwin" {
		bg.A = 0
	}

	err = wails.Run(&options.App{
		Title:            "Cairn",
		Width:            1280,
		Height:           840,
		MinWidth:         720,
		MinHeight:        520,
		BackgroundColour: bg,
		AssetServer:      &assetserver.Options{Assets: front},
		Menu:             appMenu(app),
		OnStartup:        app.startup,
		OnShutdown:       app.shutdown,
		Bind:             []interface{}{app},
		DragAndDrop:      &options.DragAndDrop{EnableFileDrop: true, DisableWebViewDrop: true},
		Mac: &mac.Options{
			TitleBar:             mac.TitleBarHiddenInset(),
			Appearance:           mac.DefaultAppearance,
			WebviewIsTransparent: true,
			WindowIsTranslucent:  true,
			About: &mac.AboutInfo{
				Title:   "Cairn " + Version,
				Message: "A coding agent that routes each task to the right model.\nBeta.",
			},
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}

func appMenu(a *App) *menu.Menu {
	m := menu.NewMenu()
	if runtime.GOOS == "darwin" {
		m.Append(menu.AppMenu())
	}
	file := m.AddSubmenu("File")
	file.AddText("New Chat", keys.CmdOrCtrl("n"), func(*menu.CallbackData) { a.menu("new") })
	file.AddText("Open Project…", keys.CmdOrCtrl("o"), func(*menu.CallbackData) { a.menu("open") })
	file.AddSeparator()
	file.AddText("Settings…", keys.CmdOrCtrl(","), func(*menu.CallbackData) { a.menu("settings") })
	if runtime.GOOS != "darwin" {
		file.AddSeparator()
		file.AddText("Quit", keys.CmdOrCtrl("q"), func(*menu.CallbackData) { wruntime.Quit(a.ctx) })
	}
	// The Edit menu is what makes copy, paste and undo shortcuts work in the
	// webview on macOS.
	m.Append(menu.EditMenu())
	view := m.AddSubmenu("View")
	view.AddText("Search and Commands…", keys.CmdOrCtrl("k"), func(*menu.CallbackData) { a.menu("palette") })
	view.AddSeparator()
	view.AddText("Toggle Side Panel", keys.CmdOrCtrl("."), func(*menu.CallbackData) { a.menu("panel") })
	view.AddText("Toggle Sidebar", keys.CmdOrCtrl("\\"), func(*menu.CallbackData) { a.menu("sidebar") })
	chat := m.AddSubmenu("Chat")
	chat.AddText("Stop", keys.Combo("c", keys.ControlKey, keys.ShiftKey), func(*menu.CallbackData) { a.Stop() })
	chat.AddText("Undo Last File Change", keys.Combo("z", keys.CmdOrCtrlKey, keys.OptionOrAltKey), func(*menu.CallbackData) { a.menu("undo") })
	chat.AddText("Rewind…", keys.Combo("r", keys.CmdOrCtrlKey, keys.ShiftKey), func(*menu.CallbackData) { a.menu("rewind") })
	help := m.AddSubmenu("Help")
	help.AddText("Check for Updates…", nil, func(*menu.CallbackData) { a.menu("update") })
	return m
}

// systemDark reports whether macOS is in dark mode, so the window's first
// frame matches the page.
func systemDark() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	out, _ := exec.Command("defaults", "read", "-g", "AppleInterfaceStyle").Output()
	return strings.Contains(string(out), "Dark")
}
