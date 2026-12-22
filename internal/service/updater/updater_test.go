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
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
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
	}, client, client, cnbToken, "", "")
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
		return testHTTPResponse(http.StatusOK, `[
			{"tag_name":"v1.5.0","tag_commitish":"sha150","assets":[]},
			{"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]},
			{"tag_name":"v3.0.0","tag_commitish":"sha300","prerelease":true,"assets":[]},
			{"tag_name":"v4.0.0-nightly.20260101","tag_commitish":"sha400","prerelease":true,"assets":[]}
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
	compare := fakeCNBCompareTransport("sha200")
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "api.cnb.cool":
			if strings.Contains(req.URL.Path, "/-/git/compare/") {
				return compare.RoundTrip(req)
			}
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","tag_commitish":"sha200","assets":[{"name":"updater-darwin-arm64.zip","size":4,"browser_download_url":"https://cnb.cool/dtapp/certflow/download/updater-darwin-arm64.zip","hash_value":"61626364"}]}]`), nil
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
	compare := fakeCNBCompareTransport("sha190", "sha200", "sha210", "sha300", "sha400", "sha500")
	provider := newTestMirrorProvider(t, "cnb-token", false, compare)
	rels := []cnbRelease{
		{TagName: "1.9.0", TagCommitish: "sha190"},
		{TagName: "2.0.0", TagCommitish: "sha200"},
		{TagName: "v2.1.0", TagCommitish: "sha210", Draft: true},
		{TagName: "v3.0.0-rc.1", TagCommitish: "sha300", Prerelease: true},
		{TagName: "v4.0.0-nightly.20260101", TagCommitish: "sha400", Prerelease: true},
		{TagName: "invalid", TagCommitish: "sha500"},
		{TagName: "v9.0.0", TagCommitish: "sha900"},
	}
	rel, ok := provider.pickNewestCNBRelease(context.Background(), rels, "1.0.0", false)
	if !ok || rel.TagName != "2.0.0" {
		t.Fatalf("pickNewestCNBRelease = %#v, %v", rel, ok)
	}
	rel, ok = provider.pickNewestCNBRelease(context.Background(), rels, "1.0.0", true)
	if !ok || rel.TagName != "v4.0.0-nightly.20260101" {
		t.Fatalf("pickNewestCNBRelease prerelease = %#v, %v", rel, ok)
	}
	if _, ok := provider.pickNewestCNBRelease(context.Background(), rels, "3.0.0", false); ok {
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

// TestCheckGitHubPrereleaseIncludesNightly 预发布开关打开时 nightly 与其他预发布一起
// 按 SemVer 参与比较，不设单独的 nightly 通道；同基版本下 nightly 高于 beta。
func TestCheckGitHubPrereleaseIncludesNightly(t *testing.T) {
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
	if rel == nil || rel.Version != "2.0.0-nightly.20260101" || rel.Channel != "prerelease" {
		t.Fatalf("预发布开关应统一按 SemVer 选最高版本: %#v", rel)
	}
}

// TestCheckGitHubDoesNotDowngradeToNightly 当前版本已高于 nightly 时不得提示更新。
func TestCheckGitHubDoesNotDowngradeToNightly(t *testing.T) {
	withRepoSource(t, "")
	provider := newTestMirrorProvider(t, "", true, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.test" {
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
		// dev/feature/x 相对 main 有未合并提交：ahead/diverged，ahead_by > 0。
		return fmt.Sprintf(`{"status":"ahead","ahead_by":2,"behind_by":0,"total_commits":2,"head_commit":{"sha":%q}}`, head)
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
			if req.URL.Host != "api.github.test" {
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
				// sha-on-main 是 main 历史的祖先（behind、ahead_by=0）；sha-off-main 未合入 main。
				if strings.Contains(req.URL.Path, "sha-on-main") {
					return testHTTPResponse(http.StatusOK, `{"status":"behind","ahead_by":0,"behind_by":3,"total_commits":0}`), nil
				}
				return testHTTPResponse(http.StatusOK, compareJSON("sha-off-main")), nil
			}
			return testHTTPResponse(http.StatusOK, `[
				{"tag_name":"v9.0.0","target_commitish":"sha-off-main",
				 "assets":[{"name":"updater-darwin-arm64.zip","size":4}]},
				{"tag_name":"v3.0.0","target_commitish":"sha-on-main",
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

// TestPickNewestCNBReleaseIgnoresOtherBranches 验证 CNB 稳定候选只接受属于 main 分支的提交。
func TestPickNewestCNBReleaseIgnoresOtherBranches(t *testing.T) {
	provider := newTestMirrorProvider(t, "cnb-token", false, fakeCNBCompareTransport("sha-main"))
	rels := []cnbRelease{
		{TagName: "v1.2.0", TagCommitish: "sha-main"},
		{TagName: "v9.0.0", TagCommitish: "sha-dev"},
		{TagName: "v9.1.0-beta.1", TagCommitish: "sha-feature", Prerelease: true},
	}
	rel, ok := provider.pickNewestCNBRelease(context.Background(), rels, "1.0.0", true)
	if !ok || rel.TagName != "v1.2.0" {
		t.Fatalf("only main should be picked, got %#v, %v", rel, ok)
	}
}

// TestCheckCNBStableIgnoresOtherBranches 验证 CNB 稳定通道不会选中非 main 分支的高版本：
// tag_commitish 为 SHA，通过 compare(main...sha) 判定提交不属于 main。
func TestCheckCNBStableIgnoresOtherBranches(t *testing.T) {
	withRepoSource(t, "cnb")
	compare := fakeCNBCompareTransport()
	provider := newTestMirrorProvider(t, "cnb-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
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
			if strings.HasSuffix(req.URL.Path, "sha200") {
				return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"sha200"},"commits":[]}`), nil
			}
			return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"other"},"commits":[{"sha":"x"}]}`), nil
		case strings.HasSuffix(req.URL.Path, "/releases"):
			if req.URL.Query().Get("per_page") != "30" {
				t.Fatalf("per_page = %q", req.URL.Query().Get("per_page"))
			}
			return testHTTPResponse(http.StatusOK, `[
				{"id":1,"tag_name":"v1.5.0","target_commitish":"sha150","assets":[]},
				{"id":2,"tag_name":"v2.0.0","target_commitish":"sha200","assets":[
					{"name":"updater-darwin-arm64.zip","browser_download_url":"https://gitee.com/dtapps/certflow/releases/download/v2.0.0/updater-darwin-arm64.zip"}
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
			{"tag_name":"v9.0.0","target_commitish":"sha-dev","assets":[{"name":"updater-darwin-arm64.zip","browser_download_url":"https://gitee.com/x.zip"}]},
			{"tag_name":"v9.1.0-rc.1","target_commitish":"sha-rc","prerelease":true,"assets":[{"name":"updater-darwin-arm64.zip","browser_download_url":"https://gitee.com/x.zip"}]}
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

func TestDownloadGiteeUsesReleaseAsset(t *testing.T) {
	withRepoSource(t, "gitee")
	provider := newTestMirrorProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "dl-stats.dtapp.net" {
			return testHTTPResponse(http.StatusBadGateway, "proxy unavailable"), nil
		}
		if req.URL.Host != "gitee.com" {
			t.Fatalf("unexpected download host: %s", req.URL)
		}
		switch {
		case strings.Contains(req.URL.Path, "/compare/"):
			return testHTTPResponse(http.StatusOK, `{"merge_base_commit":{"sha":"sha200"},"commits":[]}`), nil
		case strings.HasSuffix(req.URL.Path, "/releases"):
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","target_commitish":"sha200","assets":[
				{"name":"updater-darwin-arm64.zip","browser_download_url":"https://gitee.com/dl/updater-darwin-arm64.zip"}
			]}]`), nil
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS"):
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		case req.URL.String() == "https://gitee.com/dl/updater-darwin-arm64.zip":
			return testHTTPResponse(http.StatusOK, "test"), nil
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

func newTestGitLabProvider(t *testing.T, token string, prerelease bool, transport roundTripFunc) *mirrorProvider {
	t.Helper()
	provider := newTestMirrorProvider(t, "", prerelease, transport)
	client, err := gitlab.NewClient(token, gitlab.WithHTTPClient(&http.Client{Transport: transport}), gitlab.WithBaseURL("https://gitlab.test/api/v4/"))
	if err != nil {
		t.Fatalf("gitlab.NewClient: %v", err)
	}
	provider.gitlabToken = token
	provider.gitlabClient = client
	return provider
}

func TestCheckGitLab(t *testing.T) {
	withRepoSource(t, "gitlab")
	provider := newTestGitLabProvider(t, "gl-token", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "gitlab.com" {
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		if req.URL.Host != "gitlab.test" {
			t.Fatalf("GitLab check requested unexpected host: %s", req.URL)
		}
		if got := req.Header.Get("PRIVATE-TOKEN"); got != "gl-token" {
			t.Fatalf("PRIVATE-TOKEN = %q", got)
		}
		switch {
		case strings.Contains(req.URL.Path, "/repository/compare"):
			if req.URL.Query().Get("from") != "main" {
				t.Fatalf("compare from = %q", req.URL.Query().Get("from"))
			}
			if req.URL.Query().Get("to") == "sha200" {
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
	provider := newTestGitLabProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "gitlab.test" {
			t.Fatalf("unexpected host: %s", req.URL)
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

func TestDownloadGitLabUsesDirectLink(t *testing.T) {
	withRepoSource(t, "gitlab")
	provider := newTestGitLabProvider(t, "", false, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "gitlab.test" {
			if strings.Contains(req.URL.Path, "/repository/compare") {
				return testHTTPResponse(http.StatusOK, `{"commits":[]}`), nil
			}
			return testHTTPResponse(http.StatusOK, `[{"tag_name":"v2.0.0","commit":{"id":"sha200"},"assets":{"links":[
				{"name":"updater-darwin-arm64.zip","url":"https://gitlab.com/dl/updater-darwin-arm64.zip"}
			]}}]`), nil
		}
		if req.URL.Host == "dl-stats.dtapp.net" {
			return testHTTPResponse(http.StatusBadGateway, "proxy unavailable"), nil
		}
		if req.URL.Host == "gitlab.com" && strings.HasSuffix(req.URL.Path, "SHA256SUMS") {
			return testHTTPResponse(http.StatusOK, "61626364  updater-darwin-arm64.zip\n"), nil
		}
		if req.URL.String() == "https://gitlab.com/dl/updater-darwin-arm64.zip" {
			return testHTTPResponse(http.StatusOK, "test"), nil
		}
		t.Fatalf("unexpected download request: %s", req.URL)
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
