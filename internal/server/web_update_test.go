package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCompareSemverTags(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.3.5", "v1.3.4", 1},
		{"v1.3.12", "v1.3.2", 1},
		{"1.3.5", "v1.3.5", 0},
		{"v1.3.4", "v1.3.5", -1},
		{"v1.3.5", "v1.3.5-rc.1", 1},
		{"v1.3.5-rc.2", "v1.3.5-rc.1", 1},
		{"v2.0.0", "v1.9.9", 1},
	}
	for _, tc := range cases {
		if got := compareSemverTags(tc.a, tc.b); got != tc.want {
			t.Errorf("compareSemverTags(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseLatestReleaseFromAtom(t *testing.T) {
	sample := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Repository/1/v1.3.4</id>
    <updated>2026-12-18T03:59:49Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/XCool-603/wrokbuddy2api/releases/tag/v1.3.4"/>
    <title>v1.3.4</title>
  </entry>
  <entry>
    <id>tag:github.com,2008:Repository/1/v1.3.5</id>
    <updated>2026-12-18T06:30:00Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/XCool-603/wrokbuddy2api/releases/tag/v1.3.5"/>
    <title>v1.3.5</title>
  </entry>
</feed>`

	rel, err := parseLatestReleaseFromAtom([]byte(sample), "https://github.com/XCool-603/wrokbuddy2api")
	if err != nil {
		t.Fatalf("parseLatestReleaseFromAtom failed: %v", err)
	}
	if rel.TagName != "v1.3.5" {
		t.Fatalf("got tag %q, want v1.3.5", rel.TagName)
	}
	winURL, _ := findMatchingAsset(rel.Assets, "windows", "amd64")
	wantWin := "https://github.com/XCool-603/wrokbuddy2api/releases/download/v1.3.5/workbuddy2api.exe"
	if winURL != wantWin {
		t.Fatalf("windows amd64 asset url = %q, want %q", winURL, wantWin)
	}
	linuxURL, _ := findMatchingAsset(rel.Assets, "linux", "arm64")
	if !strings.HasSuffix(linuxURL, "/workbuddy2api-linux-arm64") {
		t.Fatalf("unexpected linux arm64 asset url %q", linuxURL)
	}
}

func TestFetchLatestReleaseFallbackToAtomMirror(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/releases/latest", "/mirror/https://api.example/releases/latest":
			http.Error(w, "rate limit", http.StatusForbidden)
		case "/atom/releases.atom":
			http.Error(w, "blocked", http.StatusBadGateway)
		case "/mirror/https://atom.example/releases.atom":
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <updated>2026-12-18T06:30:00Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/XCool-603/wrokbuddy2api/releases/tag/v1.3.9"/>
    <title>v1.3.9</title>
  </entry>
</feed>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 通过 path prefix 模拟直连失败后回退到镜像 Atom
	var apiHit, mirrorAtomHit int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/direct/releases/latest":
			apiHit++
			http.Error(w, "rate limited", http.StatusForbidden)
		case strings.HasPrefix(r.URL.Path, "/mirror/"):
			if strings.HasSuffix(r.URL.Path, "/releases/latest") {
				http.Error(w, "mirror api disabled", http.StatusForbidden)
				return
			}
			mirrorAtomHit++
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <updated>2026-12-18T06:30:00Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/XCool-603/wrokbuddy2api/releases/tag/v1.3.9"/>
    <title>v1.3.9</title>
  </entry>
</feed>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	rel, err := fetchLatestReleaseWithOptions(
		&http.Client{Timeout: 3 * time.Second},
		proxySrv.URL+"/direct/releases/latest",
		proxySrv.URL+"/direct/releases.atom",
		"https://github.com/XCool-603/wrokbuddy2api",
		[]string{"", proxySrv.URL + "/mirror/"},
	)
	if err != nil {
		t.Fatalf("expected fallback to succeed, got error: %v", err)
	}
	if apiHit == 0 || mirrorAtomHit == 0 {
		t.Fatalf("expected API probe (%d) and mirror Atom (%d) to both run", apiHit, mirrorAtomHit)
	}
	if rel.TagName != "v1.3.9" {
		t.Fatalf("got tag %q, want v1.3.9", rel.TagName)
	}
}
