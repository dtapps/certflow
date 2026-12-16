package updater

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"cnb.cool/dtapp/certflow/internal/buildinfo"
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

// withRepoSource 临时改写构建来源（升级渠道完全由它决定），用例结束自动还原。
func withRepoSource(t *testing.T, source string) {
	t.Helper()
	old := buildinfo.RepoSource
	buildinfo.RepoSource = source
	t.Cleanup(func() { buildinfo.RepoSource = old })
}

func newTestMirrorProvider(t *testing.T, cnbToken string, prerelease bool, transport roundTripFunc) *mirrorProvider {
	t.Helper()
	client := &http.Client{Transport: transport}
	provider, err := newMirrorProvider(github.Config{
		Repository: "dtapps/certflow",
		BaseURL:    "https://api.github.test",
		Prerelease: prerelease,
	}, client, client, "abc1234", cnbToken)
	if err != nil {
		t.Fatalf("newMirrorProvider: %v", err)
	}
	return provider
}

func TestCheckFallsBackToGitHubWhenRepoSourceEmpty(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.github.test":
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v2.0.0","target_commitish":"main",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4,"url":"https://github.com/dtapps/certflow/download/updater-darwin-arm64.zip"}]}
			]`), nil
		case "github.com":
			// 校验侧车文件：SHA256SUMS 中目标资产的摘要。
			return testHTTPResponse(http.StatusOK, "abcd  updater-darwin-arm64.zip\n"), nil
		}
		t.Fatalf("unexpected update source: %s", req.URL)
		return nil, nil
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
	withRepoSource(t, "cnb")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.cnb.cool" {
			t.Fatalf("CNB check requested another source: %s", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "token cnb-token" {
			t.Fatalf("Authorization = %q", got)
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v1.5.0","tag_commitish":"main","assets":[]},
			{"tag_name":"v2.0.0","tag_commitish":"main","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]},
			{"tag_name":"v3.0.0","tag_commitish":"main","prerelease":true,"assets":[]},
			{"tag_name":"v4.0.0-nightly.20260101","tag_commitish":"main","prerelease":true,"assets":[]}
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
	withRepoSource(t, "cnb")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatalf("request made without CNB token: %s", req.URL)
		return nil, nil
	}))

	if _, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0"}); err == nil {
		t.Fatal("expected missing-token error")
	}
}

func TestDownloadUsesSourceRecordedAtCheck(t *testing.T) {
	withRepoSource(t, "cnb")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.cnb.cool":
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","tag_commitish":"main","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]}]`), nil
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
		{TagName: "1.9.0", TagCommitish: "main"},
		{TagName: "2.0.0", TagCommitish: "main"},
		{TagName: "v2.1.0", TagCommitish: "main", Draft: true},
		{TagName: "v3.0.0-rc.1", TagCommitish: "main", Prerelease: true},
		{TagName: "v4.0.0-nightly.20260101", TagCommitish: "main", Prerelease: true},
		{TagName: "invalid", TagCommitish: "main"},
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

func TestCheckGitHubNoUpdateWhenNotNewer(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v1.0.0","target_commitish":"main",
			 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
		]`), nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel != nil {
		t.Fatalf("同版本不应提示更新: %#v", rel)
	}
}

func TestCheckGitHubPrereleaseSkipsNightly(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.test" {
			// SHA256SUMS 侧车：不存在，走降级跳过校验。
			return testHTTPResponse(http.StatusNotFound, ""), nil
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v2.0.0-nightly.20260101","target_commitish":"main","prerelease":true,"assets":[{"name":"updater-darwin-arm64.zip","size":4}]},
			{"tag_name":"v2.0.0-beta.2","target_commitish":"main","prerelease":true,"assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
		]`), nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "2.0.0-beta.2" {
		t.Fatalf("预发布通道应选非 nightly 的最高版本: %#v", rel)
	}
}

// TestCheckGitHubIgnoresOtherBranches 稳定通道与预发布通道都只接受 main 分支发布的 Release：
// releases/latest 指向非 main 时不得误选，列表里只有非 main 的高版本时也不得提示更新。
func TestCheckGitHubIgnoresOtherBranches(t *testing.T) {
	t.Run("stable", func(t *testing.T) {
		withRepoSource(t, "")
		provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v9.0.0","target_commitish":"dev",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]},
				{"tag_name":"v2.0.0","target_commitish":"main",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
			]`), nil
		}))
		rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if rel == nil || rel.Version != "2.0.0" {
			t.Fatalf("非 main 的高版本应被忽略，只选 main: %#v", rel)
		}
	})

	t.Run("prerelease", func(t *testing.T) {
		withRepoSource(t, "")
		provider := newTestMirrorProvider(t, "", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "api.github.test" {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v9.0.0","target_commitish":"dev","prerelease":true,
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]},
				{"tag_name":"v9.1.0-nightly.20260101","target_commitish":"feature/x","prerelease":true,
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
			]`), nil
		}))
		rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if rel != nil {
			t.Fatalf("只有非 main 分支的 Release 不应提示更新: %#v", rel)
		}
	})
}

// TestPickNewestCNBReleaseIgnoresOtherBranches 验证 CNB 稳定候选只接受 main 分支。
func TestPickNewestCNBReleaseIgnoresOtherBranches(t *testing.T) {
	rels := []cnbRelease{
		{TagName: "v1.2.0", TagCommitish: "main"},
		{TagName: "v9.0.0", TagCommitish: "dev"},
		{TagName: "v9.1.0-beta.1", TagCommitish: "feature/x", Prerelease: true},
	}
	rel, ok := pickNewestCNBRelease(rels, "1.0.0", true)
	if !ok || rel.TagName != "v1.2.0" {
		t.Fatalf("only main should be picked, got %#v, %v", rel, ok)
	}
}

// TestCheckCNBStableIgnoresOtherBranches 验证 CNB 预发布通道也不会选中非 main 分支的高版本。
func TestCheckCNBStableIgnoresOtherBranches(t *testing.T) {
	withRepoSource(t, "cnb")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v9.0.0","tag_commitish":"dev","assets":[]},
			{"tag_name":"v9.1.0","tag_commitish":"feature/x","assets":[]}
		]`), nil
	}))
	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel != nil {
		t.Fatalf("只有非 main 分支的 Release 不应提示更新: %#v", rel)
	}
}
