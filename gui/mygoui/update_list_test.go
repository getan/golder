package mygoui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func guiReleaseJSONForTest(t *testing.T, release guiRelease) string {
	t.Helper()
	data, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func guiReleaseListClientForTest(t *testing.T, site, latest guiRelease, releases []guiRelease, calls *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: guiRoundTrip(func(r *http.Request) (*http.Response, error) {
		*calls = append(*calls, r.URL.Host+r.URL.Path)
		status, body := http.StatusOK, ""
		switch {
		case r.URL.Host == "golder-cli.pages.dev" && r.URL.Path == "/api/gui-release":
			body = guiReleaseJSONForTest(t, site)
		case r.URL.Host == "api.github.com" && r.URL.Path == "/repos/getan/golder/releases/latest":
			body = guiReleaseJSONForTest(t, latest)
		case r.URL.Host == "api.github.com" && r.URL.Path == "/repos/getan/golder/releases":
			if got := r.URL.Query().Get("per_page"); got != "30" {
				t.Errorf("release list per_page = %q, want 30", got)
			}
			data, err := json.Marshal(releases)
			if err != nil {
				t.Fatal(err)
			}
			body = string(data)
		default:
			status, body = http.StatusNotFound, "not found"
			t.Errorf("unexpected request: %s %s", r.URL.Host, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func guiOtherPlatformAssetName(tag string) string {
	for _, platform := range []struct{ goos, arch string }{{"darwin", "arm64"}, {"windows", "amd64"}, {"linux", "amd64"}} {
		if platform.goos == runtime.GOOS && platform.arch == runtime.GOARCH {
			continue
		}
		if name := guiAssetName(tag, platform.goos, platform.arch); name != "" {
			return name
		}
	}
	return ""
}

func TestGUIReleaseListFallbackFindsNewestInstallablePackage(t *testing.T) {
	name := guiAssetName("v1.6.46", runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("unsupported platform")
	}
	other := guiOtherPlatformAssetName("v1.6.47")
	if other == "" {
		t.Skip("no alternate platform")
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	latest := guiRelease{Tag: "v1.6.47", Assets: []guiReleaseAsset{{Name: other, State: "uploaded", Size: 10, Digest: digest}}}
	releases := []guiRelease{
		{Tag: "v1.6.49", Prerelease: true, Assets: []guiReleaseAsset{{Name: guiAssetName("v1.6.49", runtime.GOOS, runtime.GOARCH), State: "uploaded", Size: 10, Digest: digest}}},
		{Tag: "v1.6.48", Draft: true, Assets: []guiReleaseAsset{{Name: guiAssetName("v1.6.48", runtime.GOOS, runtime.GOARCH), State: "uploaded", Size: 10, Digest: digest}}},
		latest,
		{Tag: "v1.6.46", Assets: []guiReleaseAsset{{Name: name, State: "uploaded", Size: 10, Digest: digest}}},
		{Tag: "v1.6.45", Assets: []guiReleaseAsset{{Name: guiAssetName("v1.6.45", runtime.GOOS, runtime.GOARCH), State: "uploaded", Size: 10, Digest: digest}}},
	}
	var calls []string
	client := guiReleaseListClientForTest(t, latest, latest, releases, &calls)
	release, cached, err := fetchGUIReleaseWithFallback(context.Background(), client, "v1.6.30")
	if err != nil || cached || release.Tag != "v1.6.46" {
		t.Fatalf("release=%+v cached=%t calls=%v err=%v", release, cached, calls, err)
	}
	if len(calls) != 3 {
		t.Fatalf("calls=%v, want site + latest + release list", calls)
	}
	if _, ok, err := guiReleaseDownload(release, "v1.6.30", runtime.GOOS, runtime.GOARCH); err != nil || !ok {
		t.Fatalf("list fallback package rejected: ok=%t err=%v", ok, err)
	}
}

func TestGUIReleaseListFallbackWhenSiteUnavailable(t *testing.T) {
	name := guiAssetName("v1.6.46", runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("unsupported platform")
	}
	digest := "sha256:" + strings.Repeat("d", 64)
	latest := guiRelease{Tag: "v1.6.47"}
	releases := []guiRelease{
		latest,
		{Tag: "v1.6.46", Assets: []guiReleaseAsset{{Name: name, State: "uploaded", Size: 10, Digest: digest}}},
	}
	var calls []string
	client := &http.Client{Transport: guiRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Host+r.URL.Path)
		status, body := http.StatusOK, ""
		switch {
		case r.URL.Host == "golder-cli.pages.dev" && r.URL.Path == "/api/gui-release":
			status, body = http.StatusForbidden, "denied"
		case r.URL.Host == "api.github.com" && r.URL.Path == "/repos/getan/golder/releases/latest":
			body = guiReleaseJSONForTest(t, latest)
		case r.URL.Host == "api.github.com" && r.URL.Path == "/repos/getan/golder/releases":
			data, err := json.Marshal(releases)
			if err != nil {
				t.Fatal(err)
			}
			body = string(data)
		default:
			status, body = http.StatusNotFound, "not found"
			t.Errorf("unexpected request: %s %s", r.URL.Host, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	release, cached, err := fetchGUIReleaseWithFallback(context.Background(), client, "v1.6.30")
	if err != nil || cached || release.Tag != "v1.6.46" {
		t.Fatalf("release=%+v cached=%t calls=%v err=%v", release, cached, calls, err)
	}
	if len(calls) != 3 {
		t.Fatalf("calls=%v, want site + latest + release list", calls)
	}
}

func TestGUIReleaseListFallbackRejectsInvalidMetadata(t *testing.T) {
	name := guiAssetName("v1.6.46", runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("unsupported platform")
	}
	latest := guiRelease{Tag: "v1.6.47"}
	releases := []guiRelease{
		latest,
		{Tag: "v1.6.46", Assets: []guiReleaseAsset{{Name: name, State: "uploaded", Size: 10, Digest: "sha256:bad"}}},
	}
	var calls []string
	client := guiReleaseListClientForTest(t, latest, latest, releases, &calls)
	_, _, err := fetchGUIReleaseWithFallback(context.Background(), client, "v1.6.30")
	if err == nil {
		t.Fatalf("invalid list metadata accepted: calls=%v", calls)
	}
}

func TestGUIReleaseListFallbackNoInstallableRelease(t *testing.T) {
	name := guiAssetName("v1.6.30", runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("unsupported platform")
	}
	digest := "sha256:" + strings.Repeat("e", 64)
	latest := guiRelease{Tag: "v1.6.47"}
	releases := []guiRelease{
		latest,
		{Tag: "v1.6.30", Assets: []guiReleaseAsset{{Name: name, State: "uploaded", Size: 10, Digest: digest}}},
	}
	var calls []string
	client := guiReleaseListClientForTest(t, latest, latest, releases, &calls)
	release, cached, err := fetchGUIReleaseWithFallback(context.Background(), client, "v1.6.30")
	if err != nil || cached || release.Tag != "v1.6.47" {
		t.Fatalf("release=%+v cached=%t calls=%v err=%v", release, cached, calls, err)
	}
	if got := guiUpdateUnavailableMessage("v1.6.30", release); got != "Latest release v1.6.47 has no GUI package for this platform." {
		t.Fatalf("unavailable message = %q", got)
	}
	if got := guiUpdateUnavailableMessage("v1.6.47", release); got != "No newer GUI package is available for this platform." {
		t.Fatalf("up-to-date message = %q", got)
	}
}
