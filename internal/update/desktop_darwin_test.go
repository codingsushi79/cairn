//go:build darwin

package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// fakeApp builds a minimal ad-hoc-signed Cairn.app whose executable prints tag.
func fakeApp(t *testing.T, dir, tag string) string {
	t.Helper()
	app := filepath.Join(dir, "Cairn.app")
	macos := filepath.Join(app, "Contents", "MacOS")
	if err := os.MkdirAll(macos, 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleExecutable</key><string>Cairn</string><key>CFBundleIdentifier</key><string>dev.cairn.test</string></dict></plist>`
	os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644)
	os.WriteFile(filepath.Join(macos, "Cairn"), []byte("#!/bin/sh\necho "+tag+"\n"), 0o755)
	if b, err := exec.Command("codesign", "--force", "--deep", "--sign", "-", app).CombinedOutput(); err != nil {
		t.Skipf("codesign unavailable: %v %s", err, b)
	}
	return app
}

func serve(t *testing.T, zip []byte, sum string) *DesktopRelease {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/z.zip", func(w http.ResponseWriter, r *http.Request) { w.Write(zip) })
	mux.HandleFunc("/z.sha256", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(sum + "  Cairn-9.9.9-macos.zip\n")) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &DesktopRelease{Version: "9.9.9", URL: srv.URL + "/z.zip", SumURL: srv.URL + "/z.sha256", Size: int64(len(zip))}
}

func zipOf(t *testing.T, app string) ([]byte, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "a.zip")
	if b, err := exec.Command("ditto", "-c", "-k", "--keepParent", app, out).CombinedOutput(); err != nil {
		t.Fatalf("ditto: %v %s", err, b)
	}
	b, _ := os.ReadFile(out)
	s := sha256.Sum256(b)
	return b, hex.EncodeToString(s[:])
}

func TestInstallDesktopSwapsApp(t *testing.T) {
	newZip, sum := zipOf(t, fakeApp(t, t.TempDir(), "new"))
	installDir := t.TempDir()
	old := fakeApp(t, installDir, "old")

	var last int64
	rel := serve(t, newZip, sum)
	if err := InstallDesktop(context.Background(), rel, old, func(done, total int64) { last = done }); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command(filepath.Join(old, "Contents", "MacOS", "Cairn")).Output()
	if string(out) != "new\n" {
		t.Errorf("installed app prints %q, want the new build", out)
	}
	if last != int64(len(newZip)) {
		t.Errorf("progress ended at %d of %d bytes", last, len(newZip))
	}
	entries, _ := os.ReadDir(installDir)
	if len(entries) != 1 {
		t.Errorf("leftover files next to the app: %v", entries)
	}
}

func TestInstallDesktopRejectsBadChecksumAndKeepsOldApp(t *testing.T) {
	newZip, _ := zipOf(t, fakeApp(t, t.TempDir(), "new"))
	installDir := t.TempDir()
	old := fakeApp(t, installDir, "old")

	rel := serve(t, newZip, "0000000000000000000000000000000000000000000000000000000000000000")
	err := InstallDesktop(context.Background(), rel, old, nil)
	if err == nil {
		t.Fatal("expected a checksum error")
	}
	out, _ := exec.Command(filepath.Join(old, "Contents", "MacOS", "Cairn")).Output()
	if string(out) != "old\n" {
		t.Errorf("old app was damaged: prints %q", out)
	}
	if entries, _ := os.ReadDir(installDir); len(entries) != 1 {
		t.Errorf("leftover files after failed update: %v", entries)
	}
}

func TestInstallDesktopRejectsTamperedBundle(t *testing.T) {
	src := fakeApp(t, t.TempDir(), "new")
	// Change the executable after signing: the signature no longer matches.
	os.WriteFile(filepath.Join(src, "Contents", "MacOS", "Cairn"), []byte("#!/bin/sh\necho evil\n"), 0o755)
	zip, sum := zipOf(t, src)
	installDir := t.TempDir()
	old := fakeApp(t, installDir, "old")
	if err := InstallDesktop(context.Background(), serve(t, zip, sum), old, nil); err == nil {
		t.Fatal("a bundle with a broken signature must not install")
	}
	out, _ := exec.Command(filepath.Join(old, "Contents", "MacOS", "Cairn")).Output()
	if string(out) != "old\n" {
		t.Errorf("old app replaced by a tampered one: %q", out)
	}
}
