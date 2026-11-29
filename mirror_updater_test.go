package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"cnb.cool/dtapp/certflow/internal/settings"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestMirrorProvider(t *testing.T, cfg settings.Settings, cnbToken string, prerelease bool, transport roundTripFunc) *mirrorProvider {
	t.Helper()
	client := &http.Client{Transport: transport}
	provider, err := newMirrorProvider(github.Config{
		Repository: "dtapps/certflow",
		BaseURL:    "https://api.github.test",
		Prerelease: prerelease,
	}, client, client, "2026-01-01T00:00:00Z", "abc1234", cnbToken, func() settings.Settings {
		return cfg
	})
	if err != nil {
		t.Fatalf("newMirrorProvider: %v", err)
	}
	return provider
}

func TestCNBTokenConfiguredReflectsBuildInjection(t *testing.T) {
	previous := cnbToken
	t.Cleanup(func() { cnbToken = previous })
	service := NewSettingsServiceWrapper(nil)

	cnbToken = ""
	if service.IsCNBTokenConfigured() {
		t.Fatal("expected CNB to be unavailable without an injected token")
	}
	cnbToken = "  cnb-token  "
	if !service.IsCNBTokenConfigured() {
		t.Fatal("expected CNB to be available with an injected token")
	}
}

func TestCheckDefaultsToGitHubRegardlessOfLanguage(t *testing.T) {
	provider := newTestMirrorProvider(t, settings.Settings{Language: "zh-CN"}, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.test" {
			t.Fatalf("unexpected update source: %s", req.URL)
		}
		return testHTTPResponse(http.StatusOK, `{
			"tag_name":"v2.0.0",
			"assets":[{"name":"updater-darwin-arm64.zip","size":4,"url":"https://github.com/dtapps/certflow/download/updater-darwin-arm64.zip"}]
		}`), nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "2.0.0" || rel.Metadata[updateSourceMetadataKey] != "github" {
		t.Fatalf("unexpected release: %#v", rel)
	}
}

func TestCheckCNBStableDoesNotRequestGitHub(t *testing.T) {
	provider := newTestMirrorProvider(t, settings.Settings{Language: "en-US", UpdateSource: "cnb"}, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.cnb.cool" {
			t.Fatalf("CNB check requested another source: %s", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer cnb-token" {
			t.Fatalf("Authorization = %q", got)
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v1.5.0","assets":[]},
			{"tag_name":"v2.0.0","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]},
			{"tag_name":"v3.0.0","prerelease":true,"assets":[]},
			{"tag_name":"v4.0.0-nightly.20260101","prerelease":true,"assets":[]}
		]`), nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "2.0.0" || rel.Metadata[updateSourceMetadataKey] != "cnb" {
		t.Fatalf("unexpected release: %#v", rel)
	}
	if rel.Verification == nil || string(rel.Verification.Digest) != "abcd" {
		t.Fatalf("unexpected verification: %#v", rel.Verification)
	}
}

func TestCheckCNBRequiresToken(t *testing.T) {
	provider := newTestMirrorProvider(t, settings.Settings{UpdateSource: "cnb"}, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("request made without CNB token: %s", req.URL)
		return nil, nil
	}))

	if _, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0"}); err == nil {
		t.Fatal("expected missing-token error")
	}
}

func TestDownloadUsesSourceRecordedAtCheck(t *testing.T) {
	cfg := settings.Settings{UpdateSource: "cnb"}
	provider := newTestMirrorProvider(t, cfg, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.cnb.cool":
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]}]`), nil
		case "dl-stats.dtapp.net":
			return testHTTPResponse(http.StatusBadGateway, "proxy unavailable"), nil
		case "cnb.cool":
			return testHTTPResponse(http.StatusOK, "test"), nil
		default:
			return nil, fmt.Errorf("unexpected download source: %s", req.URL)
		}
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	cfg.UpdateSource = "github"
	var dst strings.Builder
	if err := provider.Download(context.Background(), rel, &dst, nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if dst.String() != "test" {
		t.Fatalf("downloaded %q", dst.String())
	}
}

func TestPickNewestCNBRelease(t *testing.T) {
	rels := []cnbRelease{
		{TagName: "1.9.0"},
		{TagName: "2.0.0"},
		{TagName: "v2.1.0", Draft: true},
		{TagName: "v3.0.0-rc.1", Prerelease: true},
		{TagName: "v4.0.0-nightly.20260101", Prerelease: true},
		{TagName: "invalid"},
	}
	rel, ok := pickNewestCNBRelease(rels, "1.0.0", false)
	if !ok || rel.TagName != "2.0.0" {
		t.Fatalf("pickNewestCNBRelease = %#v, %v", rel, ok)
	}
	rel, ok = pickNewestCNBRelease(rels, "1.0.0", true)
	if !ok || rel.TagName != "v3.0.0-rc.1" {
		t.Fatalf("pickNewestCNBRelease prerelease = %#v, %v", rel, ok)
	}
	if _, ok := pickNewestCNBRelease(rels, "3.0.0", false); ok {
		t.Fatal("expected no newer stable release")
	}
}
