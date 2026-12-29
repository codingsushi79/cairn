package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DesktopRelease is a published build of the desktop app.
type DesktopRelease struct {
	Version string `json:"version"`
	URL     string `json:"url"`    // the macOS zip
	SumURL  string `json:"sumUrl"` // its .sha256 file
	Size    int64  `json:"size"`
	Notes   string `json:"notes"`
	Page    string `json:"page"`
	Beta    bool   `json:"beta"`
}

type ghRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Body       string `json:"body"`
	HTMLURL    string `json:"html_url"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// IsPrerelease reports whether a version string carries a suffix such as
// "-beta.2".
func IsPrerelease(v string) bool { return strings.ContainsAny(strings.TrimPrefix(v, "v"), "-+") }

// pickDesktop returns the newest release newer than current that has a macOS
// zip and checksum. Prereleases are only offered to users already on one.
func pickDesktop(rels []ghRelease, current string) *DesktopRelease {
	var best *DesktopRelease
	for _, r := range rels {
		if r.Draft || (r.Prerelease && !IsPrerelease(current)) {
			continue
		}
		ver := strings.TrimPrefix(r.TagName, "v")
		zip := fmt.Sprintf("Cairn-%s-macos.zip", ver)
		d := &DesktopRelease{Version: ver, Notes: strings.TrimSpace(r.Body), Page: r.HTMLURL, Beta: r.Prerelease}
		for _, a := range r.Assets {
			switch a.Name {
			case zip:
				d.URL, d.Size = a.URL, a.Size
			case zip + ".sha256":
				d.SumURL = a.URL
			}
		}
		if d.URL == "" || d.SumURL == "" || !Newer(ver, current) {
			continue
		}
		if best == nil || Newer(ver, best.Version) {
			best = d
		}
	}
	return best
}

// LatestDesktop looks for a newer desktop build. It returns nil if current is
// up to date.
func LatestDesktop(ctx context.Context, current string) (*DesktopRelease, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/repos/"+Repo+"/releases?per_page=20", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cairn-desktop-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GitHub API: %s", resp.Status)
	}
	var rels []ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&rels); err != nil {
		return nil, err
	}
	return pickDesktop(rels, current), nil
}

// AppBundle returns the path of the running Cairn.app, or an error when the
// program isn't running from an app bundle (a dev build, for example).
func AppBundle() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	const marker = ".app/Contents/MacOS/"
	i := strings.Index(exe, marker)
	if i < 0 {
		return "", errors.New("not running from an app bundle")
	}
	return exe[:i+len(".app")], nil
}

// parseSum reads "<hex>  <name>" and returns the hex digest.
func parseSum(b []byte) (string, error) {
	f := strings.Fields(string(b))
	if len(f) == 0 || len(f[0]) != 64 {
		return "", errors.New("malformed checksum file")
	}
	if _, err := hex.DecodeString(f[0]); err != nil {
		return "", errors.New("malformed checksum file")
	}
	return strings.ToLower(f[0]), nil
}

type countWriter struct {
	w        io.Writer
	done     int64
	total    int64
	progress func(done, total int64)
	last     time.Time
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.done += int64(n)
	if c.progress != nil && time.Since(c.last) > 80*time.Millisecond {
		c.last = time.Now()
		c.progress(c.done, c.total)
	}
	return n, err
}

// InstallDesktop downloads rel, verifies its SHA-256, checks that the new
// bundle is intact, and swaps it in for the app at appPath. The old app is
// restored if anything fails after the swap starts. The caller relaunches.
func InstallDesktop(ctx context.Context, rel *DesktopRelease, appPath string, progress func(done, total int64)) error {
	if runtime.GOOS != "darwin" {
		return errors.New("in-app updates are only supported on macOS")
	}
	parent := filepath.Dir(appPath)
	// Work next to the app so the final rename stays on one volume.
	work, err := os.MkdirTemp(parent, ".cairn-update-")
	if err != nil {
		return fmt.Errorf("can't write to %s (move Cairn to Applications, or update from the website): %w", parent, err)
	}
	defer os.RemoveAll(work)

	sumReq, _ := http.NewRequestWithContext(ctx, "GET", rel.SumURL, nil)
	sumResp, err := http.DefaultClient.Do(sumReq)
	if err != nil {
		return err
	}
	sumBytes, err := io.ReadAll(io.LimitReader(sumResp.Body, 4096))
	sumResp.Body.Close()
	if err != nil {
		return err
	}
	if sumResp.StatusCode != 200 {
		return fmt.Errorf("checksum download: %s", sumResp.Status)
	}
	want, err := parseSum(sumBytes)
	if err != nil {
		return err
	}

	zipPath := filepath.Join(work, "cairn.zip")
	req, _ := http.NewRequestWithContext(ctx, "GET", rel.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download: %s", resp.Status)
	}
	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	h := sha256.New()
	total := resp.ContentLength
	if total <= 0 {
		total = rel.Size
	}
	cw := &countWriter{w: io.MultiWriter(f, h), total: total, progress: progress}
	if _, err := io.Copy(cw, io.LimitReader(resp.Body, 600<<20)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if progress != nil {
		progress(cw.done, total)
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return errors.New("checksum mismatch: the download was corrupted or tampered with; not installing")
	}

	out := filepath.Join(work, "x")
	if b, err := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", zipPath, out).CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking: %v: %s", err, strings.TrimSpace(string(b)))
	}
	fresh := filepath.Join(out, "Cairn.app")
	if _, err := os.Stat(filepath.Join(fresh, "Contents", "MacOS", "Cairn")); err != nil {
		return errors.New("the download doesn't contain a Cairn app")
	}
	if b, err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", fresh).CombinedOutput(); err != nil {
		return fmt.Errorf("the new app's signature is broken: %s", strings.TrimSpace(string(b)))
	}

	old := filepath.Join(work, "previous.app")
	if err := os.Rename(appPath, old); err != nil {
		return fmt.Errorf("couldn't replace %s: %w", appPath, err)
	}
	if err := os.Rename(fresh, appPath); err != nil {
		_ = os.Rename(old, appPath) // put the old one back
		return fmt.Errorf("couldn't install the new app: %w", err)
	}
	return nil
}
