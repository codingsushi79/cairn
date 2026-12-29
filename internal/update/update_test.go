package update

import "testing"

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.2.0", "0.1.0", true}, {"0.2.0", "0.2.0-dev", true}, {"0.2.0", "0.2.0", false},
		{"0.1.9", "0.2.0", false}, {"1.0.0", "0.9.9", true}, {"0.10.0", "0.9.0", true},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%s,%s)=%v", c.a, c.b, got)
		}
	}
}

func TestNewerPrereleases(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"0.4.0", "0.3.0-beta.2", true},
		{"0.3.0-beta.10", "0.3.0-beta.2", true},
		{"0.3.0-beta.2", "0.3.0-beta.10", false},
		{"0.3.0", "0.3.0-beta.2", true},
		{"0.3.0-beta.2", "0.3.0", false},
		{"0.3.0-rc.1", "0.3.0-beta.9", true},
		{"0.3.0-beta.2", "0.3.0-beta.2", false},
	}
	for _, c := range cases {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func rel(tag string, pre bool, assets ...string) ghRelease {
	r := ghRelease{TagName: tag, Prerelease: pre}
	for _, a := range assets {
		r.Assets = append(r.Assets, struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
			Size int64  `json:"size"`
		}{Name: a, URL: "https://example.test/" + a})
	}
	return r
}

func TestPickDesktop(t *testing.T) {
	stable := rel("v0.4.0", false, "Cairn-0.4.0-macos.zip", "Cairn-0.4.0-macos.zip.sha256", "cairn_darwin_arm64.tar.gz")
	beta := rel("v0.5.0-beta.1", true, "Cairn-0.5.0-beta.1-macos.zip", "Cairn-0.5.0-beta.1-macos.zip.sha256")
	noSum := rel("v0.6.0", false, "Cairn-0.6.0-macos.zip")
	cliOnly := rel("v0.7.0", false, "cairn_darwin_arm64.tar.gz")
	all := []ghRelease{cliOnly, noSum, beta, stable}

	if got := pickDesktop(all, "0.3.0"); got == nil || got.Version != "0.4.0" {
		t.Errorf("stable user got %+v, want 0.4.0 (no betas, no releases without a zip and checksum)", got)
	}
	if got := pickDesktop(all, "0.3.0-beta.2"); got == nil || got.Version != "0.5.0-beta.1" {
		t.Errorf("beta user got %+v, want 0.5.0-beta.1", got)
	}
	if got := pickDesktop(all, "0.4.0"); got != nil {
		t.Errorf("up-to-date user got %+v, want nil", got)
	}
}

func TestParseSum(t *testing.T) {
	good := "bc23c59af607526ad24f04c86fca5694ed5e4e740223ea5213b8a3d909b5fc9c  Cairn-0.3.0-beta.2-macos.zip\n"
	if s, err := parseSum([]byte(good)); err != nil || len(s) != 64 {
		t.Errorf("parseSum(good) = %q, %v", s, err)
	}
	for _, bad := range []string{"", "nothex", "zz23c59af607526ad24f04c86fca5694ed5e4e740223ea5213b8a3d909b5fc9c x"} {
		if _, err := parseSum([]byte(bad)); err == nil {
			t.Errorf("parseSum(%q) should fail", bad)
		}
	}
}
