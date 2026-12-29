// Package update replaces the running binary with the latest GitHub release.
package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is where releases are published.
var Repo = "codingsushi79/cairn"

// Latest returns the newest release tag (without "v").
func Latest(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/repos/"+Repo+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return "", errors.New("no releases published yet")
	}
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("GitHub API: %s", resp.Status)
	}
	var r struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return strings.TrimPrefix(r.TagName, "v"), nil
}

// Newer reports whether version a is newer than b (dotted numbers; a "-dev"
// or other suffix counts as older than the plain version).
func Newer(a, b string) bool {
	pa, sa := split(a)
	pb, sb := split(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	switch {
	case sa == "" && sb != "":
		return true
	case sa != "" && sb == "":
		return false
	}
	return cmpSuffix(sa, sb) > 0
}

// cmpSuffix orders prerelease suffixes like "-beta.2" < "-beta.10" < "-rc.1".
func cmpSuffix(a, b string) int {
	pa, na := splitNum(a)
	pb, nb := splitNum(b)
	if pa != pb {
		return strings.Compare(pa, pb)
	}
	return na - nb
}

func splitNum(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(s[i:])
	return s[:i], n
}

func split(v string) ([3]int, string) {
	v = strings.TrimPrefix(v, "v")
	suffix := ""
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v, suffix = v[:i], v[i:]
	}
	var out [3]int
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out, suffix
}

func get(ctx context.Context, url string) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 200<<20))
}

// Install downloads version, checks its SHA-256 against the release's
// checksums.txt, and replaces the executable at exe.
func Install(ctx context.Context, version, exe string) error {
	base := fmt.Sprintf("https://github.com/%s/releases/download/v%s/", Repo, version)
	name := fmt.Sprintf("cairn_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sums, err := get(ctx, base+"checksums.txt")
	if err != nil {
		return err
	}
	want := ""
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[1] == name {
			want = f[0]
		}
	}
	if want == "" {
		return fmt.Errorf("no %s in this release", name)
	}
	archive, err := get(ctx, base+name)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != want {
		return errors.New("checksum mismatch: download corrupted or tampered with; not installing")
	}
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	var bin []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if filepath.Base(h.Name) == "cairn" && h.Typeflag == tar.TypeReg {
			bin, err = io.ReadAll(io.LimitReader(tr, 200<<20))
			if err != nil {
				return err
			}
		}
	}
	if len(bin) == 0 {
		return errors.New("archive has no cairn binary")
	}
	// Write next to the target, then rename over it (atomic on one filesystem).
	tmp := filepath.Join(filepath.Dir(exe), fmt.Sprintf(".cairn-update-%d", time.Now().UnixNano()))
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return fmt.Errorf("can't write to %s: %w", filepath.Dir(exe), err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
