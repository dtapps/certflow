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
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func testHTTPResponse(status int, body string) *http.Response {
	header := make(http.Header)
	// Gitee SDK（go-swagger）按 Content-Type 选择 consumer，缺少 JSON 头会退化成 TextConsumer。
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: status,
		Header:     header,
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
	return newTestMirrorProviderWithTokens(t, cnbToken, "", "", prerelease, transport)
}

func newTestMirrorProviderWithTokens(t *testing.T, cnbToken, gitlabToken, giteeToken string, prerelease bool, transport roundTripFunc) *mirrorProvider {
	t.Helper()
	client := &http.Client{Transport: transport}
	provider, err := newMirrorProvider(providerOptions{
		checkClient:    client,
		downloadClient: client,
		prerelease:     prerelease,
		assetMatcher:   matchUpdaterAsset,
		cnbToken:       cnbToken,
		gitlabToken:    gitlabToken,
		giteeToken:     giteeToken,
	})
	if err != nil {
		t.Fatalf("newMirrorProvider: %v", err)
	}
	// 测试二进制不注入版本号，IsDev 恒为真；显式关闭开发版拦截，让 Download 用例走完整下载路径。
	provider.blockInstall = false
	return provider
}

// fakeCNBCompareTransport 生成 CNB compare(main...sha) 的假响应：
// mainSHAs 中的提交视为属于 main 分支历史，其余视为未合并到 main 的分支提交。
func fakeCNBCompareTransport(mainSHAs ...string) roundTripFunc {
	onMain := make(map[string]bool, len(mainSHAs))
	for _, sha := range mainSHAs {
		onMain[sha] = true
	}
	const marker = "main..."
	return func(req *http.Request) (*http.Response, error) {
		idx := strings.Index(req.URL.Path, marker)
		if idx < 0 {
			return nil, fmt.Errorf("unexpected compare request: %s", req.URL)
		}
		head := req.URL.Path[idx+len(marker):]
		if onMain[head] {
			return testHTTPResponse(http.StatusOK, fmt.Sprintf(`{"total_commits":0,"head_commit":{"sha":%q},"merge_base_commit":{"sha":%q}}`, head, head)), nil
		}
		return testHTTPResponse(http.StatusOK, fmt.Sprintf(`{"total_commits":1,"head_commit":{"sha":%q},"merge_base_commit":{"sha":"merge-base"}}`, head)), nil
	}
}

func assertTags(t *testing.T, rels []*sourceRelease, want ...string) {
	t.Helper()
	got := make([]string, 0, len(rels))
	for _, rel := range rels {
		got = append(got, rel.tag)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tags = %v, want %v", got, want)
	}
}

func TestCheckFallsBackToGitHubWhenRepoSourceEmpty(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.github.com":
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
	compare := fakeCNBCompareTransport("sha200")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.cnb.cool" {
			t.Fatalf("CNB check requested another source: %s", req.URL)
		}
		if got := req.Header.Get("Authorization"); got != "token cnb-token" {
			t.Fatalf("Authorization = %q", got)
		}
		if strings.Contains(req.URL.Path, "/-/git/compare/") {
			return compare.RoundTrip(req)
		}
		if strings.Contains(req.URL.Path, "/-/releases/tags/v2.0.0") {
			return testHTTPResponse(http.StatusOK, `{
				"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[
					{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}
				]
			}`), nil
		}
		if strings.HasSuffix(req.URL.Path, "/releases") {
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v1.5.0","tag_commitish":"sha150","assets":[]},
				{"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[]},
				{"tag_name":"v3.0.0","tag_commitish":"sha300","prerelease":true,"assets":[]},
				{"tag_name":"v4.0.0-nightly.20260101","tag_commitish":"sha400","prerelease":true,"assets":[]}
			]`), nil
		}
		t.Fatalf("unexpected CNB request: %s", req.URL)
		return nil, nil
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
	compare := fakeCNBCompareTransport("sha200")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.cnb.cool":
			if strings.Contains(req.URL.Path, "/-/git/compare/") {
				return compare.RoundTrip(req)
			}
			if strings.Contains(req.URL.Path, "/-/releases/tags/v2.0.0") {
				return testHTTPResponse(http.StatusOK, `{
					"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[
						{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}
					]
				}`), nil
			}
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[]}]`), nil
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

func TestFilterSourceReleases(t *testing.T) {
	rels := []*sourceRelease{
		{tag: "1.9.0", ref: "sha190"},
		{tag: "2.0.0", ref: "sha200"},
		{tag: "v2.1.0", ref: "sha210", draft: true},
		{tag: "v3.0.0-rc.1", ref: "sha300", prerelease: true},
		{tag: "v4.0.0-nightly.20260101", ref: "sha400", prerelease: true},
		{tag: "invalid", ref: "sha500"},
	}
	assertTags(t, filterSourceReleases(rels, "1.0.0", false), "2.0.0", "1.9.0")
	assertTags(t, filterSourceReleases(rels, "1.0.0", true), "v4.0.0-nightly.20260101", "v3.0.0-rc.1", "2.0.0", "1.9.0")
	assertTags(t, filterSourceReleases(rels, "3.0.0", false))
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

// TestCheckGitHubPrereleaseIncludesNightly 预发布开关打开时 nightly 与其他预发布一起
// 按 SemVer 参与比较，不设单独的 nightly 通道；同基版本下 nightly 高于 beta。
func TestCheckGitHubPrereleaseIncludesNightly(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" {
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
	if rel == nil || rel.Version != "2.0.0-nightly.20260101" || rel.Channel != "prerelease" {
		t.Fatalf("预发布开关应统一按 SemVer 选最高版本: %#v", rel)
	}
}

// TestCheckGitHubDoesNotDowngradeToNightly 当前版本已高于 nightly 时不得提示更新。
func TestCheckGitHubDoesNotDowngradeToNightly(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" {
			return testHTTPResponse(http.StatusNotFound, ""), nil
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v2.0.0-nightly.20260101","target_commitish":"main","prerelease":true,"assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
		]`), nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "2.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel != nil {
		t.Fatalf("低于当前稳定版的 nightly 不应提示更新: %#v", rel)
	}
}

// TestCheckGitHubIgnoresOtherBranches 稳定通道与预发布通道都只接受属于 main 分支的 Release：
// 分支名或提交 SHA 指向其他分支时，compare 校验会判定不属于 main，不得提示更新。
func TestCheckGitHubIgnoresOtherBranches(t *testing.T) {
	compareJSON := func(head string) string {
		// 非 main 分支提交：相对 main 分叉，不属于 main 历史。
		return fmt.Sprintf(`{"status":"diverged","ahead_by":0,"behind_by":2,"total_commits":2,"head_commit":{"sha":%q}}`, head)
	}
	t.Run("stable", func(t *testing.T) {
		withRepoSource(t, "")
		provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/compare/") {
				return testHTTPResponse(http.StatusOK, compareJSON("deadbeef")), nil
			}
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
			if req.URL.Host != "api.github.com" {
				return testHTTPResponse(http.StatusNotFound, ""), nil
			}
			if strings.Contains(req.URL.Path, "/compare/") {
				return testHTTPResponse(http.StatusOK, compareJSON("deadbeef")), nil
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

	t.Run("commit-sha", func(t *testing.T) {
		withRepoSource(t, "")
		provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/compare/") {
				// compare(<sha>...main)：abcdef... 是 main 历史的祖先（main 领先，status=ahead）；
				// deadbeef... 未合入 main（diverged）。
				if strings.Contains(req.URL.Path, "abcdefabcdefabcdefabcdefabcdefabcdefabcd") {
					return testHTTPResponse(http.StatusOK, `{"status":"ahead","ahead_by":3,"behind_by":0,"total_commits":3}`), nil
				}
				return testHTTPResponse(http.StatusOK, compareJSON("deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")), nil
			}
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v9.0.0","target_commitish":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]},
				{"tag_name":"v3.0.0","target_commitish":"abcdefabcdefabcdefabcdefabcdefabcdefabcd",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]}
			]`), nil
		}))
		rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if rel == nil || rel.Version != "3.0.0" {
			t.Fatalf("SHA 形式 commitish 应通过 compare 校验只选 main 历史内的提交: %#v", rel)
		}
	})
}

// TestCheckCNBIgnoresOtherBranches 验证 CNB 候选只接受属于 main 分支的提交。
func TestCheckCNBIgnoresOtherBranches(t *testing.T) {
	withRepoSource(t, "cnb")
	compare := fakeCNBCompareTransport("sha-main")
	provider := newTestMirrorProvider(t, "cnb-token", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.cnb.cool" {
			t.Fatalf("unexpected CNB host: %s", req.URL)
		}
		if strings.Contains(req.URL.Path, "/-/git/compare/") {
			return compare.RoundTrip(req)
		}
		if strings.Contains(req.URL.Path, "/-/releases/tags/v1.2.0") {
			return testHTTPResponse(http.StatusOK, `{
				"tag_name":"v1.2.0","tag_commitish":"sha-main","assets":[
					{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/x.zip","hash_value":"61626364"}
				]
			}`), nil
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v1.2.0","tag_commitish":"sha-main","assets":[]},
			{"tag_name":"v9.0.0","tag_commitish":"sha-dev","assets":[]},
			{"tag_name":"v9.1.0-beta.1","tag_commitish":"sha-feature","prerelease":true,"assets":[]}
		]`), nil
	}))
	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "1.2.0" {
		t.Fatalf("only main should be picked, got %#v", rel)
	}
}

// TestCheckCNBStableIgnoresOtherBranches 验证 CNB 稳定通道不会选中非 main 分支的高版本：
// tag_commitish 为 SHA，通过 compare(main...sha) 判定提交不属于 main。
func TestCheckCNBStableIgnoresOtherBranches(t *testing.T) {
	withRepoSource(t, "cnb")
	compare := fakeCNBCompareTransport()
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.cnb.cool" {
			t.Fatalf("unexpected CNB host: %s", req.URL)
		}
		if strings.Contains(req.URL.Path, "/-/git/compare/") {
			return compare.RoundTrip(req)
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v9.0.0","tag_commitish":"sha-dev","assets":[]},
			{"tag_name":"v9.1.0","tag_commitish":"sha-feature","assets":[]}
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

func TestCheckGitee(t *testing.T) {
	withRepoSource(t, "gitee")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "gitee.com" {
			t.Fatalf("Gitee check requested unexpected host: %s", req.URL)
		}
		switch {
		case strings.Contains(req.URL.Path, "/compare/"):
			if !strings.Contains(req.URL.Path, "/compare/main...") {
				t.Fatalf("compare path = %q", req.URL.Path)
			}
			if strings.HasSuffix(req.URL.Path, "v2.0.0") {
				return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"sha200"},"commits":[]}`), nil
			}
			return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"other"},"commits":[{"sha":"x"}]}`), nil
		case strings.Contains(req.URL.Path, "/releases/2/attach_files"):
			return testHTTPResponse(http.StatusOK, `[
				{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://gitee.com/dtapps/certflow/releases/download/v2.0.0/updater-darwin-arm64.zip"},
				{"name":"SHA256SUMS","size":10,"browser_download_url":"https://gitee.com/dtapps/certflow/releases/download/v2.0.0/SHA256SUMS"}
			]`), nil
		case strings.HasSuffix(req.URL.Path, "/releases"):
			if req.URL.Query().Get("page") != "1" || req.URL.Query().Get("per_page") != "20" {
				t.Fatalf("page/per_page = %q/%q", req.URL.Query().Get("page"), req.URL.Query().Get("per_page"))
			}
			return testHTTPResponse(http.StatusOK, `[
				{"id":1,"tag_name":"v1.5.0","target_commitish":"sha150","assets":[]},
				{"id":2,"tag_name":"v2.0.0","target_commitish":"sha200","assets":[
					{"name":"x","browser_download_url":"https://gitee.com/x"}
				]},
				{"id":3,"tag_name":"v3.0.0","target_commitish":"sha300","prerelease":true,"assets":[]},
				{"id":4,"tag_name":"v4.0.0-rc.1","target_commitish":"sha400","prerelease":true,"assets":[]}
			]`), nil
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS"):
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		t.Fatalf("unexpected Gitee request: %s", req.URL)
		return nil, nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "2.0.0" || rel.Metadata[updateSourceMetadataKey] != sourceGitee {
		t.Fatalf("unexpected release: %#v", rel)
	}
	if rel.Verification == nil || string(rel.Verification.Digest) != "abcd" {
		t.Fatalf("unexpected verification: %#v", rel.Verification)
	}
}

func TestCheckGiteeIgnoresOtherBranchesAndPrerelease(t *testing.T) {
	withRepoSource(t, "gitee")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "gitee.com" {
			t.Fatalf("unexpected host: %s", req.URL)
		}
		if strings.Contains(req.URL.Path, "/compare/") {
			return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"other"},"commits":[{"sha":"x"}]}`), nil
		}
		return testHTTPResponse(http.StatusOK, `[
			{"id":1,"tag_name":"v9.0.0","target_commitish":"sha-dev","assets":[]},
			{"id":2,"tag_name":"v9.1.0-rc.1","target_commitish":"sha-rc","prerelease":true,"assets":[]}
		]`), nil
	}))
	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel != nil {
		t.Fatalf("非 main 分支与预发布版本不应提示更新: %#v", rel)
	}
}

func TestDownloadGiteeUsesProxy(t *testing.T) {
	withRepoSource(t, "gitee")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "dl-stats.dtapp.net" {
			return testHTTPResponse(http.StatusOK, "test"), nil
		}
		if req.URL.Host != "gitee.com" {
			t.Fatalf("unexpected download host: %s", req.URL)
		}
		switch {
		case strings.Contains(req.URL.Path, "/compare/"):
			return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"sha200"},"commits":[]}`), nil
		case strings.Contains(req.URL.Path, "/releases/2/attach_files"):
			return testHTTPResponse(http.StatusOK, `[
				{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://gitee.com/dl/updater-darwin-arm64.zip"},
				{"name":"SHA256SUMS","size":10,"browser_download_url":"https://gitee.com/dl/SHA256SUMS"}
			]`), nil
		case strings.HasSuffix(req.URL.Path, "/releases"):
			return testHTTPResponse(http.StatusOK, `[{"id":2,"tag_name":"v2.0.0","target_commitish":"sha200","assets":[]}]`), nil
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS"):
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		t.Fatalf("unexpected Gitee request: %s", req.URL)
		return nil, nil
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

func TestCheckGitLab(t *testing.T) {
	withRepoSource(t, "gitlab")
	provider := newTestMirrorProviderWithTokens(t, "", "gl-token", "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "gitlab.com" {
			t.Fatalf("GitLab check requested unexpected host: %s", req.URL)
		}
		if strings.HasSuffix(req.URL.Path, "/SHA256SUMS") {
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		if got := req.Header.Get("PRIVATE-TOKEN"); got != "gl-token" {
			t.Fatalf("PRIVATE-TOKEN = %q", got)
		}
		switch {
		case strings.Contains(req.URL.Path, "/repository/compare"):
			if req.URL.Query().Get("from") != "main" {
				t.Fatalf("compare from = %q", req.URL.Query().Get("from"))
			}
			if req.URL.Query().Get("to") == "v2.0.0" {
				return testHTTPResponse(http.StatusOK, `{"commits":[]}`), nil
			}
			return testHTTPResponse(http.StatusOK, `{"commits":[{"id":"x"}]}`), nil
		case strings.Contains(req.URL.Path, "/releases"):
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v1.5.0","commit":{"id":"sha150"},"assets":{"links":[]}},
				{"tag_name":"v2.0.0","commit":{"id":"sha200"},"assets":{"links":[
					{"name":"updater-darwin-arm64.zip","url":"https://gitlab.com/dtapps/certflow/-/releases/v2.0.0/downloads/updater-darwin-arm64.zip","direct_asset_url":"https://gitlab.com/dtapps/certflow/-/releases/v2.0.0/downloads/updater-darwin-arm64.zip"}
				]}},
				{"tag_name":"v3.0.0","commit":{"id":"sha300"},"upcoming_release":true,"assets":{"links":[]}},
				{"tag_name":"v4.0.0-rc.1","commit":{"id":"sha400"},"assets":{"links":[]}}
			]`), nil
		}
		t.Fatalf("unexpected GitLab request: %s", req.URL)
		return nil, nil
	}))

	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel == nil || rel.Version != "2.0.0" || rel.Metadata[updateSourceMetadataKey] != sourceGitLab {
		t.Fatalf("unexpected release: %#v", rel)
	}
	if rel.Verification == nil || string(rel.Verification.Digest) != "abcd" {
		t.Fatalf("unexpected verification: %#v", rel.Verification)
	}
}

func TestCheckGitLabIgnoresOtherBranchesAndPrerelease(t *testing.T) {
	withRepoSource(t, "gitlab")
	provider := newTestMirrorProviderWithTokens(t, "", "", "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "gitlab.com" {
			t.Fatalf("unexpected GitLab host: %s", req.URL)
		}
		if strings.Contains(req.URL.Path, "/repository/compare") {
			return testHTTPResponse(http.StatusOK, `{"commits":[{"id":"x"}]}`), nil
		}
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v9.0.0","commit":{"id":"sha-dev"},"assets":{"links":[{"name":"updater-darwin-arm64.zip","url":"https://gitlab.com/x.zip"}]}},
			{"tag_name":"v9.1.0-rc.1","commit":{"id":"sha-rc"},"assets":{"links":[{"name":"updater-darwin-arm64.zip","url":"https://gitlab.com/x.zip"}]}}
		]`), nil
	}))
	rel, err := provider.Check(context.Background(), updater.CheckRequest{CurrentVersion: "1.0.0", Platform: "darwin", Arch: "arm64"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if rel != nil {
		t.Fatalf("非 main 分支与预发布版本不应提示更新: %#v", rel)
	}
}

func TestDownloadGitLabUsesProxy(t *testing.T) {
	withRepoSource(t, "gitlab")
	provider := newTestMirrorProviderWithTokens(t, "", "", "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "dl-stats.dtapp.net" {
			return testHTTPResponse(http.StatusOK, "test"), nil
		}
		if req.URL.Host != "gitlab.com" {
			t.Fatalf("unexpected download request: %s", req.URL)
		}
		if strings.Contains(req.URL.Path, "/repository/compare") {
			return testHTTPResponse(http.StatusOK, `{"commits":[]}`), nil
		}
		if strings.HasSuffix(req.URL.Path, "/SHA256SUMS") {
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		if strings.Contains(req.URL.Path, "/releases") {
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","commit":{"id":"sha200"},"assets":{"links":[
				{"name":"updater-darwin-arm64.zip","url":"https://gitlab.com/dl/updater-darwin-arm64.zip"}
			]}}]`), nil
		}
		t.Fatalf("unexpected GitLab request: %s", req.URL)
		return nil, nil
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
