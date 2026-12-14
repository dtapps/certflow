package updater

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cnb.cool/cnb/sdk/go-cnb/cnb"
	"cnb.cool/cnb/sdk/go-cnb/cnb/types/api"
	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	ghSDK "github.com/google/go-github/v93/github"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	"golang.org/x/mod/semver"
)

// 更新源完全由构建期注入的 RepoSource 决定（GitHub / CNB 产物各走自己的源，用户不可切换），
// 检测、下载与校验均固定使用同一源，不跨源回退。

const (
	// cnbDownloadTpl：CNB 的 release 资源下载地址模板（仓库 dtapp/certflow）。
	// 占位符：{tag} {file}
	cnbDownloadTpl = "https://cnb.cool/dtapp/certflow/-/releases/download/{tag}/{file}"

	// cnbRepo：CNB 上的仓库路径（SDK 接口以 repo 参数传入）。
	cnbRepo = "dtapp/certflow"

	// dlStatsGitHubProxy：GitHub 下载中转前缀（自建 dl-stats 服务）。
	// 规则：原始下载链接原样拼接其后（中间一个斜杠），GET 会被计数并跳转源站；
	// HEAD 与直接访问源站不计数。中转失败即回退到未拼接前缀的原始源站地址。
	dlStatsGitHubProxy = "https://dl-stats.dtapp.top/"

	// dlStatsCNBProxy：CNB 下载中转前缀，规则同 dlStatsGitHubProxy。
	dlStatsCNBProxy = "https://dl-stats.dtapp.net/"

	updateSourceMetadataKey = "certflow.update.source"

	// nightlyTagMarker 是 nightly 预发布 tag 的固定片段，如 v1.2.4-nightly.20260101。
	// nightly 每天一个新 tag，没有固定名字，更新器按这个片段从 Release 列表里挑最新的。
	nightlyTagMarker = "-nightly."
)

// mirrorProvider 包装 wailsGithub.Provider，并按构建来源选择 GitHub 或 CNB。
type mirrorProvider struct {
	*wailsGithub.Provider
	client    *http.Client
	cnbToken  string
	ghClient  *ghSDK.Client
	cnbClient *cnb.Client

	// prerelease 控制是否提供 nightly 预发布更新（对应设置项 Prerelease）。
	prerelease bool
	// repo 用于拼出 GitHub 资产下载地址；nightly 元数据改由 go-github SDK 拉取。
	// nightly 是合法 semver（v1.2.4-nightly.20260101），但每天一个新 tag，
	// 需要按 `-nightly.` 片段从列表里挑，而不是按固定 tag 取。
	repo string
	// assetMatcher 复用 github provider 的平台匹配逻辑。
	assetMatcher wailsGithub.AssetMatcher
	// installedBuildTime 为本机已安装二进制的构建时间（ldflags 注入）。
	// nightly 时间对比直接用它对比「远端 SHA256SUMS 的 build_time」：
	// 远端 build_time 不晚于本机 installedBuildTime 即视为已是最新（跳过）。
	// 为空时（本地 dev 构建 / 未注入 ldflags）无法比对，nightly 检测直接跳过，避免循环更新。
	installedBuildTime string
	// installedGitCommit 为本机已安装二进制的 Git 提交（ldflags 注入，短 sha）。
	// nightly 优先用它对比「远端 SHA256SUMS 的 git_commit」：两者相等即同一份代码，
	// 直接跳过更新（每日重打同一 commit 不再频繁提示）；不等再退回到 build_time 对比。
	// 为空时（本地 dev 构建 / 未注入 ldflags）跳过 commit 比对，退化回时间对比。
	installedGitCommit string
}

// newMirrorProvider 基于 wailsGithub.Config 创建按构建来源（RepoSource）选源的 Provider。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
// installedBuildTime / installedGitCommit / cnbToken 均由构建期 -ldflags 注入，不从运行时设置读取。
func newMirrorProvider(cfg wailsGithub.Config, checkClient, downloadClient *http.Client, installedBuildTime string, installedGitCommit string, cnbToken string) (*mirrorProvider, error) {
	cfg.HTTPClient = checkClient
	gh, err := wailsGithub.New(cfg)
	if err != nil {
		return nil, err
	}
	matcher := cfg.AssetMatcher
	if matcher == nil {
		matcher = wailsGithub.DefaultAssetMatcher
	}

	// GitHub API 走官方 SDK（go-github）。SDK 会就地改写传入 http.Client 的 Transport
	// 以注入鉴权头，这里复制一份客户端，避免污染共用的检测客户端。
	ghHTTP := *checkClient
	ghOpts := []ghSDK.ClientOptionsFunc{ghSDK.WithHTTPClient(&ghHTTP)}
	if base := strings.TrimRight(cfg.BaseURL, "/"); base != "" {
		ghOpts = append(ghOpts, ghSDK.WithURLs(&base, nil))
	}
	if token := strings.TrimSpace(cfg.Token); token != "" {
		ghOpts = append(ghOpts, ghSDK.WithAuthToken(token))
	}
	ghClient, err := ghSDK.NewClient(ghOpts...)
	if err != nil {
		return nil, err
	}

	// CNB API 走官方 SDK（go-cnb），未注入 Token 时保持匿名客户端，由 Check 提前拦截。
	cnbHTTP := *checkClient
	cnbClient := cnb.NewClient(&cnbHTTP)
	if token := strings.TrimSpace(cnbToken); token != "" {
		cnbClient = cnbClient.WithAuthToken(token)
	}

	return &mirrorProvider{
		Provider:           gh,
		client:             downloadClient,
		cnbToken:           strings.TrimSpace(cnbToken),
		ghClient:           ghClient,
		cnbClient:          cnbClient,
		prerelease:         cfg.Prerelease,
		repo:               cfg.Repository,
		assetMatcher:       matcher,
		installedBuildTime: installedBuildTime,
		installedGitCommit: installedGitCommit,
	}, nil
}

// New 创建自更新 Provider。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
// prerelease 为预发布通道开关，由调用方在每次检测时传入最新用户设置。
// 仓库、Token、构建时间、Git 提交与 CNB Token 均取自构建期注入（internal/buildinfo），
// 更新源由 RepoSource 决定，用户不可切换。
func New(checkClient, downloadClient *http.Client, prerelease bool) (wailsUpdater.Provider, error) {
	return newMirrorProvider(wailsGithub.Config{
		Repository:    "dtapps/certflow",
		Token:         buildinfo.GithubToken,
		Prerelease:    prerelease,
		ChecksumAsset: "SHA256SUMS",
		// 自定义资源匹配：仅匹配「升级专用文件」（文件名以 updater- 开头）。
		// 打包/安装文件（Windows -installer.exe、macOS .app.zip、Linux
		// AppImage/deb/rpm/pkg.tar.zst）只用于首次安装，不用于自更新；
		// 升级文件统一压缩（Windows/macOS 为 .zip，Linux 为 .tar.gz），内
		// 含单一二进制，由 updater 下载、校验（SHA256SUMS）后替换自身。
		AssetMatcher: matchUpdaterAsset,
	}, checkClient, downloadClient, buildinfo.BuildTime, buildinfo.GitCommit, buildinfo.CnbToken)
}

// assetNamesForError 汇总资产名，用于「没有匹配资产」的错误提示里直接展示本次实际产出了什么。
func assetNamesForError(assets []wailsGithub.ReleaseAsset) string {
	if len(assets) == 0 {
		return "-"
	}
	names := make([]string, 0, len(assets))
	for _, a := range assets {
		names = append(names, a.Name)
	}
	return strings.Join(names, ", ")
}

// matchUpdaterAsset 在 Release 资产里挑出当前平台的升级载荷：
// 只认 `updater-` 前缀的压缩归档（排除签名与 zsync 文件），并按 `-<os>-<arch>.`
// 分段匹配，避免 <APP> 或 <RawVersion> 里恰好出现 os / arch 字样时误选到另一个架构。
func matchUpdaterAsset(req wailsUpdater.CheckRequest, assets []wailsGithub.ReleaseAsset) int {
	plat := strings.ToLower(req.Platform)
	arch := strings.ToLower(req.Arch)
	logging.Debug(i18n.T("log.updater_matcher_start", "Plat", plat, "Arch", arch, "Count", len(assets)))
	for i, a := range assets {
		name := strings.ToLower(a.Name)
		logging.Debug(i18n.T("log.updater_matcher_check", "Index", i, "Name", a.Name))
		// 仅升级专用文件（updater- 前缀）参与自更新
		if !strings.HasPrefix(name, "updater-") {
			logging.Debug(i18n.T("log.updater_matcher_skip_not_updater"))
			continue
		}
		if strings.HasSuffix(name, ".sig") || strings.HasSuffix(name, ".asc") || strings.HasSuffix(name, ".zsync") {
			logging.Debug(i18n.T("log.updater_matcher_skip_sig"))
			continue
		}
		// 升级文件必须是压缩归档（.zip / .tar.gz / .tgz）
		if !strings.HasSuffix(name, ".zip") &&
			!strings.HasSuffix(name, ".tar.gz") &&
			!strings.HasSuffix(name, ".tgz") {
			logging.Debug(i18n.T("log.updater_matcher_skip_format"))
			continue
		}
		// 按 `-<os>-<arch>.` 分段匹配，而不是裸子串：避免 <APP> 或 <RawVersion>
		// 里恰好出现 os / arch 字样时误选到另一个架构的包。
		if plat != "" && arch != "" {
			if !strings.Contains(name, "-"+plat+"-"+arch+".") {
				logging.Debug(i18n.T("log.updater_matcher_skip_plat", "Plat", plat))
				continue
			}
		} else {
			if plat != "" && !strings.Contains(name, "-"+plat+"-") {
				logging.Debug(i18n.T("log.updater_matcher_skip_plat", "Plat", plat))
				continue
			}
			if arch != "" && !strings.Contains(name, "-"+arch+".") {
				logging.Debug(i18n.T("log.updater_matcher_skip_arch", "Arch", arch))
				continue
			}
		}
		logging.Debug(i18n.T("log.updater_matcher_hit", "Index", i, "Name", a.Name))
		return i
	}
	logging.Debug(i18n.T("log.updater_matcher_none"))
	return -1
}

// Name 实现 wails 框架的 updater.Provider 接口。
func (m *mirrorProvider) Name() string { return "github-mirror" }

// selectedSource 返回本次检测与下载使用的更新源。
//
// 渠道完全由构建期注入的 RepoSource 决定：CNB 产物只走 CNB 源，
// 其余（GitHub 产物 / 本地 dev 未注入）走 GitHub 源，不做跨源回退，用户不可切换。
func (m *mirrorProvider) selectedSource() string {
	if buildinfo.IsCNB() {
		return "cnb"
	}
	return "github"
}

func setReleaseSource(rel *wailsUpdater.Release, source string) {
	if rel == nil {
		return
	}
	if rel.Metadata == nil {
		rel.Metadata = make(map[string]any)
	}
	rel.Metadata[updateSourceMetadataKey] = source
}

// Check 按构建来源（RepoSource）选定的更新源检测版本，不跨源回退。
func (m *mirrorProvider) Check(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	source := m.selectedSource()
	if source == "cnb" && m.cnbToken == "" {
		return nil, fmt.Errorf("%s", i18n.T("error.updater_cnb_token_required"))
	}

	var rel *wailsUpdater.Release
	var err error
	if m.prerelease {
		rel, err = m.checkNightly(ctx, req, source)
		if err != nil {
			logging.Warn("%s", i18n.T("log.updater_nightly_failed", "Error", err))
		}
	}
	if rel == nil {
		if source == "cnb" {
			rel, err = m.checkStableCNB(ctx, req)
		} else {
			rel, err = m.checkStableGitHub(ctx, req)
		}
	}
	if err != nil {
		return nil, err
	}
	setReleaseSource(rel, source)
	return rel, nil
}

// checkNightly 仅在构建来源选定的源中检测 nightly。
func (m *mirrorProvider) checkNightly(ctx context.Context, req wailsUpdater.CheckRequest, source string) (*wailsUpdater.Release, error) {
	if source == "cnb" {
		return m.checkNightlyCNB(ctx, req)
	}
	return m.checkNightlyGitHub(ctx, req)
}

// checkNightlyGitHub 通过 go-github SDK 列出最近的 Release，挑出最新的 nightly 预发布。
// nightly 每天一个新 tag（如 v1.2.4-nightly.20260101），没有固定 tag 可取，
// 因此走 releases 列表并按 `-nightly.` 片段筛选。
// 仅在 Prerelease=true 时调用。无可用 nightly 返回 (nil, nil)；网络错误返回 err。
func (m *mirrorProvider) checkNightlyGitHub(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	owner, repo, ok := splitRepo(m.repo)
	if !ok {
		return nil, nil
	}

	rels, resp, err := m.ghClient.Repositories.ListReleases(ctx, owner, repo, &ghSDK.ListOptions{PerPage: 30})
	if err != nil {
		// 尚无 nightly 预发布，回退稳定版。
		if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, githubAPIError(resp, err)
	}

	rel, ok := pickNewestNightlyGitHub(rels)
	if !ok {
		return nil, nil
	}
	return m.buildNightlyRelease(ctx, req, rel.GetTagName(), rel.GetName(), rel.GetBody(), rel.GetHTMLURL(), rel.GetDraft(), releasePublishedAt(rel), asReleaseAssetsGitHub(rel.Assets), nil, "github")
}

// githubAPIError 把 GitHub API 失败转成可读错误：网络类失败与 HTTP 错误分开描述，
// 避免出现「GitHub API 返回 0」这种看不出原因的提示。
func githubAPIError(resp *ghSDK.Response, err error) error {
	status := 0
	if resp != nil && resp.Response != nil {
		status = resp.StatusCode
	}
	if status == 0 {
		return fmt.Errorf("%s", i18n.T("log.updater_github_api_unreachable", "Error", err))
	}
	return fmt.Errorf("%s", i18n.T("log.updater_github_api_error", "Status", status, "Body", err.Error()))
}

// checkStableGitHub 通过 go-github SDK 取稳定版 Release 并挑选升级载荷。
// 预发布开关打开时取 releases 列表首个非草稿项（与 wails 提供程序语义一致），否则取
// releases/latest；没有匹配载荷时报错会带上本次实际资产清单，而不是只说「没有资产」。
func (m *mirrorProvider) checkStableGitHub(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	owner, repo, ok := splitRepo(m.repo)
	if !ok {
		return nil, nil
	}

	var rel *ghSDK.RepositoryRelease
	if m.prerelease {
		rels, resp, err := m.ghClient.Repositories.ListReleases(ctx, owner, repo, &ghSDK.ListOptions{PerPage: 30})
		if err != nil {
			if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
				return nil, nil
			}
			return nil, githubAPIError(resp, err)
		}
		// 预发布通道按 semver 取最高的非草稿、非 nightly 项：nightly 已在 checkNightly 里按
		// build_time / commit 判定过，这里跳过它，避免 nightly 判定为「已是最新」后又在此被选中。
		for _, r := range rels {
			if r == nil || r.GetDraft() || isNightlyTag(r.GetTagName()) {
				continue
			}
			tag := canonicalSemver(r.GetTagName())
			if !semver.IsValid(tag) || semver.Compare(tag, canonicalSemver(req.CurrentVersion)) <= 0 {
				continue
			}
			if rel == nil || semver.Compare(tag, canonicalSemver(rel.GetTagName())) > 0 {
				rel = r
			}
		}
	} else {
		latest, resp, err := m.ghClient.Repositories.GetLatestRelease(ctx, owner, repo)
		if err != nil {
			if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
				return nil, nil
			}
			return nil, githubAPIError(resp, err)
		}
		rel = latest
	}
	// 没有任何可用 Release（或都不高于当前版本）→ 无更新。
	if rel == nil || rel.GetDraft() {
		return nil, nil
	}

	tag := rel.GetTagName()
	if semver.Compare(canonicalSemver(tag), canonicalSemver(req.CurrentVersion)) <= 0 {
		logging.Debug("%s", i18n.T("log.updater_no_update", "Current", req.CurrentVersion))
		return nil, nil
	}

	assets := asReleaseAssetsGitHub(rel.Assets)
	idx := m.assetMatcher(req, assets)
	if idx < 0 || idx >= len(assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", tag, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(assets)))
	}
	picked := assets[idx]

	out := &wailsUpdater.Release{
		Version:     strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V"),
		Channel:     releaseChannel(rel.GetPrerelease()),
		Name:        rel.GetName(),
		Notes:       rel.GetBody(),
		PublishedAt: releasePublishedAt(rel),
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: map[string]any{
			updateSourceMetadataKey:    "github",
			"github.asset.contentType": picked.ContentType,
			"github.release.tag":       tag,
			"github.release.htmlURL":   rel.GetHTMLURL(),
			"github.asset.url":         picked.URL,
		},
	}
	// 与 wails 提供程序一致：从 SHA256SUMS 侧车取摘要用于安装前校验；取不到则降级跳过。
	if digest, _, _, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", "github"); ok {
		out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
	}
	return out, nil
}

// splitRepo 拆分 "owner/repo" 形式的仓库路径（go-github 接口需要分开传入）。
func splitRepo(full string) (string, string, bool) {
	owner, repo, ok := strings.Cut(full, "/")
	if !ok || owner == "" || repo == "" {
		return "", "", false
	}
	return owner, repo, true
}

// releasePublishedAt 取 Release 发布时间（SDK 中为可空字段）。
func releasePublishedAt(rel *ghSDK.RepositoryRelease) time.Time {
	if rel == nil || rel.PublishedAt == nil {
		return time.Time{}
	}
	return rel.PublishedAt.Time
}

// pickNewestNightlyGitHub 返回列表中最新的非草稿 nightly。
// GitHub 的 releases 列表按发布时间倒序，遇到第一个匹配项即最新。
func pickNewestNightlyGitHub(rels []*ghSDK.RepositoryRelease) (*ghSDK.RepositoryRelease, bool) {
	for _, rel := range rels {
		if rel == nil || rel.GetDraft() {
			continue
		}
		if isNightlyTag(rel.GetTagName()) {
			return rel, true
		}
	}
	return nil, false
}

// checkNightlyCNB 通过 go-cnb SDK 列出 Release，挑出最新的 nightly 预发布。
func (m *mirrorProvider) checkNightlyCNB(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	rels, err := m.fetchCNBReleases(ctx)
	if _, ok := errors.AsType[*cnbUnauthorizedError](err); ok {
		logging.Warn("%s", i18n.T("log.updater_nightly_cnb_unauthorized"))
		return nil, nil
	}
	if err != nil {
		logging.Warn("%s", i18n.T("log.updater_nightly_cnb_unreachable", "Error", err))
		return nil, nil
	}
	rel, ok := pickNewestNightlyCNB(rels)
	if !ok {
		return nil, nil
	}

	hashes := make([]string, len(rel.Assets))
	for i, a := range rel.Assets {
		hashes[i] = a.HashValue
	}
	htmlURL := "https://cnb.cool/dtapp/certflow/-/releases/tag/" + rel.TagName
	return m.buildNightlyRelease(ctx, req, rel.TagName, rel.Name, rel.Body, htmlURL, rel.Draft, rel.PublishedAt, asReleaseAssetsCNB(rel.Assets), hashes, "cnb")
}

// cnbUnauthorizedError 表示 CNB 明确返回 HTTP 401（Token 无效 / 无权读取 Releases），
// detail 为 CNB 响应原文，用于把真实原因带进提示，而不是笼统地断言 Token 无效。
type cnbUnauthorizedError struct{ detail string }

func (e *cnbUnauthorizedError) Error() string { return e.detail }

// fetchCNBReleases 通过 go-cnb SDK 拉取 CNB Release 列表（固定第一页 30 条）。
func (m *mirrorProvider) fetchCNBReleases(ctx context.Context) ([]cnbRelease, error) {
	rels, resp, err := m.cnbClient.Releases.ListReleases(ctx, cnbRepo, &cnb.ListReleasesOptions{Page: 1, PageSize: 30})
	if err != nil {
		status := 0
		if resp != nil && resp.Response != nil {
			status = resp.StatusCode
		}
		switch status {
		case http.StatusNotFound:
			return nil, nil
		case http.StatusUnauthorized:
			// SDK 的错误串含请求方法/URL/httpcode/errcode/errmsg/traceid，压成一行便于在提示里阅读。
			return nil, &cnbUnauthorizedError{detail: strings.Join(strings.Fields(err.Error()), " ")}
		}
		if status == 0 {
			return nil, fmt.Errorf("%s", i18n.T("log.updater_cnb_api_unreachable", "Error", err))
		}
		return nil, fmt.Errorf("%s", i18n.T("log.updater_cnb_api_error", "Status", status, "Body", err.Error()))
	}
	return asCNBReleases(rels), nil
}

// asCNBReleases 将 go-cnb SDK 的 Release 转为更新器内部结构（含时间与资产字段归一化）。
func asCNBReleases(rels []*api.Release) []cnbRelease {
	out := make([]cnbRelease, 0, len(rels))
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		assets := make([]cnbReleaseAsset, 0, len(rel.Assets))
		for _, a := range rel.Assets {
			if a == nil {
				continue
			}
			downloadURL := a.BrowserDownloadUrl
			if downloadURL == "" {
				downloadURL = a.BrowerDownloadUrl
			}
			assets = append(assets, cnbReleaseAsset{
				ID:                 a.Id,
				Name:               a.Name,
				ContentType:        a.ContentType,
				Size:               int64(a.Size),
				BrowserDownloadURL: downloadURL,
				HashAlgo:           a.HashAlgo,
				HashValue:          a.HashValue,
			})
		}
		out = append(out, cnbRelease{
			TagName:     rel.TagName,
			Name:        rel.Name,
			Body:        rel.Body,
			Prerelease:  rel.Prerelease,
			Draft:       rel.Draft,
			PublishedAt: parseCNBTime(rel.PublishedAt),
			Assets:      assets,
		})
	}
	return out
}

// parseCNBTime 解析 CNB 返回的时间字符串（RFC3339），失败返回零值。
func parseCNBTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}

func (m *mirrorProvider) checkStableCNB(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	rels, err := m.fetchCNBReleases(ctx)
	if unauth, ok := errors.AsType[*cnbUnauthorizedError](err); ok {
		return nil, fmt.Errorf("%s", i18n.T("error.updater_cnb_unauthorized", "Status", http.StatusUnauthorized, "Body", unauth.detail))
	}
	if err != nil {
		return nil, err
	}
	rel, ok := pickNewestCNBRelease(rels, req.CurrentVersion, m.prerelease)
	if !ok {
		logging.Debug("%s", i18n.T("log.updater_no_update", "Current", req.CurrentVersion))
		return nil, nil
	}

	assets := asReleaseAssetsCNB(rel.Assets)
	idx := m.assetMatcher(req, assets)
	if idx < 0 || idx >= len(assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", rel.TagName, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(assets)))
	}
	picked := assets[idx]
	htmlURL := "https://cnb.cool/dtapp/certflow/-/releases/tag/" + rel.TagName
	out := &wailsUpdater.Release{
		Version:     strings.TrimPrefix(strings.TrimPrefix(rel.TagName, "v"), "V"),
		Channel:     releaseChannel(rel.Prerelease),
		Name:        rel.Name,
		Notes:       rel.Body,
		PublishedAt: rel.PublishedAt,
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: map[string]any{
			updateSourceMetadataKey:    "cnb",
			"github.asset.contentType": picked.ContentType,
			"github.release.tag":       rel.TagName,
			"github.release.htmlURL":   htmlURL,
			"github.asset.url":         picked.URL,
		},
	}
	if idx < len(rel.Assets) {
		if digest, err := hex.DecodeString(rel.Assets[idx].HashValue); err == nil {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		}
	}
	if out.Verification == nil {
		if digest, _, _, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", "cnb"); ok {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		} else {
			logging.Warn("%s", i18n.T("log.updater_checksum_fetch_failed"))
		}
	}
	return out, nil
}

func canonicalSemver(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimPrefix(version, "v"), "V")
}

func releaseChannel(prerelease bool) string {
	if prerelease {
		return "prerelease"
	}
	return "stable"
}

func pickNewestCNBRelease(rels []cnbRelease, currentVersion string, includePrerelease bool) (cnbRelease, bool) {
	var best cnbRelease
	found := false
	for _, rel := range rels {
		tag := canonicalSemver(rel.TagName)
		if rel.Draft || (!includePrerelease && rel.Prerelease) || isNightlyTag(rel.TagName) || !semver.IsValid(tag) {
			continue
		}
		if semver.Compare(tag, canonicalSemver(currentVersion)) <= 0 {
			continue
		}
		if !found || semver.Compare(tag, canonicalSemver(best.TagName)) > 0 {
			best = rel
			found = true
		}
	}
	return best, found
}

// pickNewestNightlyCNB 返回列表中发布时间最新的非草稿 nightly。
// 不依赖 API 返回顺序：CNB 列表排序未在文档中约定，按 published_at 取最大更稳妥。
func pickNewestNightlyCNB(rels []cnbRelease) (cnbRelease, bool) {
	var best cnbRelease
	found := false
	for _, rel := range rels {
		if rel.Draft || !isNightlyTag(rel.TagName) {
			continue
		}
		if !found || rel.PublishedAt.After(best.PublishedAt) {
			best = rel
			found = true
		}
	}
	return best, found
}

// isNightlyTag 判断 tag 是否为 nightly 预发布（如 v1.2.4-nightly.20260101）。
func isNightlyTag(tag string) bool {
	return strings.Contains(strings.ToLower(tag), nightlyTagMarker)
}

// buildNightlyRelease 将解析出的 nightly 元数据组装为 wailsUpdater.Release，挑选匹配
// 当前平台的资产。assetHashes 与 assets 平行（按索引对应），为各资产自带的
// sha256 摘要（CNB 提供；GitHub 路径传 nil），非空时优先用于校验，避免依赖
// SHA256SUMS 侧车文件。
func (m *mirrorProvider) buildNightlyRelease(ctx context.Context, req wailsUpdater.CheckRequest, tag, name, body, htmlURL string, draft bool, publishedAt time.Time, assets []wailsGithub.ReleaseAsset, assetHashes []string, source string) (*wailsUpdater.Release, error) {
	if draft {
		return nil, nil
	}

	idx := m.assetMatcher(req, assets)
	if idx < 0 || idx >= len(assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", tag, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(assets)))
	}
	picked := assets[idx]

	out := &wailsUpdater.Release{
		// 版本号取 tag 去掉 v 前缀（如 1.2.4-nightly.20260101），更新窗口会拼成
		// v1.2.4-nightly.20260101 展示，不再是过去的裸 "vnightly"。
		Version:     strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V"),
		Channel:     "prerelease",
		Name:        name,
		Notes:       body,
		PublishedAt: publishedAt,
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: map[string]any{
			updateSourceMetadataKey:    source,
			"github.asset.contentType": picked.ContentType,
			"github.release.tag":       tag,
			"github.release.htmlURL":   htmlURL,
			"github.asset.url":         picked.URL,
		},
	}
	// 校验摘要：优先使用选中资产自带的 sha256 摘要（CNB 提供）；
	// 否则从 CNB 拉 SHA256SUMS 侧车文件，全失败则降级跳过校验。
	var inlineHash string
	if idx >= 0 && idx < len(assetHashes) {
		inlineHash = assetHashes[idx]
	}
	if inlineHash != "" {
		if digest, err := hex.DecodeString(inlineHash); err == nil {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		}
	}
	// 从 SHA256SUMS 注释行读取 build_time 与 git_commit：发布时写入的、带校验保障的基准，
	// 作为 nightly 对比的权威依据（与 releases API 的 published_at 无关）。
	// 旧版 SHA256SUMS 无这些行 → 对应零值 → commit 跳过比对、build_time 兜底。
	_, bt, remoteCommit, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", source)
	if !ok && out.Verification == nil {
		logging.Warn("%s", i18n.T("log.updater_checksum_fetch_failed"))
	}

	// 优先比对 Git 提交：仅当远端 commit 与本机已装 commit 都存在且相等时，
	// 判定为同一份代码直接跳过（每日重打同一 commit 不再频繁提示）。
	// 其余情况（commit 不等 / commit 缺失）一律退化到 build_time 对比，
	// 不在此处因 commit 缺失而短路跳过——避免 dev 构建或旧格式 SHA256SUMS 误判。
	localCommit := strings.TrimSpace(m.installedGitCommit)
	if remoteCommit != "" && localCommit != "" && remoteCommit == localCommit {
		logging.Debug("%s", i18n.T("log.updater_nightly_same_commit", "Commit", localCommit))
		return nil, nil
	}

	// 本机已安装二进制的构建时间（ldflags 注入）。为空（dev 构建 / 未注入）则无法比对，
	// 直接跳过，避免「每次都当新版本」的循环更新。
	localBuildTime := m.parseInstalled()
	if localBuildTime.IsZero() {
		logging.Debug("%s", i18n.T("log.updater_nightly_no_local_build_time"))
		return nil, nil
	}
	// 远端 nightly 的 build_time 不晚于本机已装 build_time → 已是最新，跳过。
	if bt.IsZero() {
		// 旧格式 / 解析失败：无法获得可靠 build_time，nightly 不提示更新，避免误判或循环。
		logging.Debug("%s", i18n.T("log.updater_nightly_no_build_time"))
		return nil, nil
	}
	if !bt.After(localBuildTime) {
		logging.Debug("%s", i18n.T("log.updater_nightly_skipped", "PublishedAt", bt.Format(time.RFC3339), "BuildTime", localBuildTime.Format(time.RFC3339)))
		return nil, nil
	}

	// 以 SHA256SUMS 的 build_time 作为发布时间（前端展示 / 日志统一语义）。
	out.PublishedAt = bt
	return out, nil
}

// cnbRelease / cnbReleaseAsset 是 CNB Release 的更新器内部结构（由 go-cnb SDK 转换而来）。
// 与 GitHub 结构基本一致，但 asset.id 为字符串、且资产自带 hash_value（sha256）。
type cnbRelease struct {
	TagName     string
	Name        string
	Body        string
	Prerelease  bool
	Draft       bool
	PublishedAt time.Time
	Assets      []cnbReleaseAsset
}

type cnbReleaseAsset struct {
	ID                 string
	Name               string
	ContentType        string
	Size               int64
	BrowserDownloadURL string
	HashAlgo           string
	HashValue          string
}

// asReleaseAssetsCNB 将 CNB 资产列表转为 wailsGithub.ReleaseAsset（字段兼容）。
func asReleaseAssetsCNB(assets []cnbReleaseAsset) []wailsGithub.ReleaseAsset {
	out := make([]wailsGithub.ReleaseAsset, len(assets))
	for i, a := range assets {
		out[i] = wailsGithub.ReleaseAsset{
			Name:        a.Name,
			ContentType: a.ContentType,
			Size:        a.Size,
			URL:         a.BrowserDownloadURL,
		}
	}
	return out
}

// parseInstalled 解析本机构建时间（ldflags 注入的 ISO 8601 字符串）。
func (m *mirrorProvider) parseInstalled() time.Time {
	s := strings.TrimSpace(m.installedBuildTime)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// asReleaseAssetsGitHub 将 go-github SDK 的资产列表转为 wailsGithub.ReleaseAsset，
// URL 取 browser_download_url（公开直链，下载客户端无需再带鉴权头）。
func asReleaseAssetsGitHub(assets []*ghSDK.ReleaseAsset) []wailsGithub.ReleaseAsset {
	out := make([]wailsGithub.ReleaseAsset, 0, len(assets))
	for _, a := range assets {
		if a == nil {
			continue
		}
		out = append(out, wailsGithub.ReleaseAsset{
			Name:        a.GetName(),
			ContentType: a.GetContentType(),
			Size:        int64(a.GetSize()),
			URL:         a.GetBrowserDownloadURL(),
		})
	}
	return out
}

func ftypeOfLocal(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return strings.ToLower(name[i+1:])
	}
	return ""
}

// Download 实现 wails 框架的 updater.Provider：使用检测时记录的更新源（由构建期 RepoSource 决定），
// 下载前均先尝试对应的 dl-stats 下载中转，失败后回退同源原始地址。
func (m *mirrorProvider) Download(ctx context.Context, rel *wailsUpdater.Release, dst io.Writer, onProgress func(written, total int64)) error {
	if rel == nil || rel.Metadata == nil {
		version, file := "", ""
		if rel != nil {
			version = rel.Version
			file = rel.Artifact.Filename
		}
		return fmt.Errorf("%s", i18n.T("log.updater_release_missing_metadata", "Version", version, "File", file))
	}

	tag, _ := rel.Metadata["github.release.tag"].(string)
	file := rel.Artifact.Filename
	source, _ := rel.Metadata[updateSourceMetadataKey].(string)
	if source != "cnb" {
		source = "github"
	}

	// 候选下载地址：先试 dl-stats 中转（计数），失败回退未拼接前缀的原始源站。
	type candidate struct {
		source string
		url    string
	}
	var candidates []candidate

	if source == "github" {
		// GitHub 原始资产地址。
		ghURL, _ := rel.Metadata["github.asset.url"].(string)
		if ghURL == "" && tag != "" && m.repo != "" {
			ghURL = fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", m.repo, tag, file)
		}
		if ghURL != "" {
			candidates = append(candidates,
				candidate{"dl-stats(github)", dlStatsGitHubProxy + ghURL},
				candidate{"github", ghURL},
			)
		}
	} else {
		// CNB 原始资产地址。
		if u := m.buildURL(cnbDownloadTpl, tag, file); u != "" {
			candidates = append(candidates,
				candidate{"dl-stats(cnb)", dlStatsCNBProxy + u},
				candidate{"cnb", u},
			)
		}
	}

	// errUpdaterDstWrite 表示写入框架提供的目标流失败。此时 dst 中可能已有半包数据，
	// 且框架在同一条流上叠加了 sha256，无法回退，必须终止而不是切换到下一个源。
	var tried []string
	var lastErr error
	for _, c := range candidates {
		logging.Debug("%s", i18n.T("log.updater_source_download", "Source", c.source, "URL", c.url))
		if err := m.downloadFrom(ctx, c.url, rel, dst, onProgress); err != nil {
			logging.Warn("%s", i18n.T("log.updater_source_failed", "Source", c.source, "Error", err))
			if errors.Is(err, errUpdaterDstWrite) {
				return err
			}
			tried = append(tried, c.source)
			lastErr = err
			continue
		}
		return nil
	}
	if len(candidates) == 0 {
		return fmt.Errorf("%s", i18n.T("log.updater_no_download_url", "Version", rel.Version, "File", file))
	}
	// 所有下载源均失败：带上尝试过的源与最后一次错误，便于定位是网络、鉴权还是资产缺失。
	return fmt.Errorf("%s", i18n.T("log.updater_download_all_failed", "Sources", strings.Join(tried, ", "), "LastError", lastErr))
}

// buildURL 将模板中的占位符替换为实际值。
func (m *mirrorProvider) buildURL(tpl, tag, file string) string {
	if tag == "" || file == "" {
		return ""
	}
	u := strings.ReplaceAll(tpl, "{tag}", tag)
	u = strings.ReplaceAll(u, "{file}", file)
	return u
}

// errUpdaterDstWrite 表示写入框架目标流失败（不可重试，见 Download）。
var errUpdaterDstWrite = errors.New("write update artifact to destination")

// downloadFrom 从指定 URL 下载到临时文件，整包校验通过后再一次性写入 dst。
//
// 不能直接流式写 dst：框架传入的 dst 是同一条 MultiWriter（目标文件 + sha256），
// 写入后既不能 Seek 也无法回退哈希状态，一旦某个源中途失败，回退到下一个源
// 就会把所有字节追加在一起，最终文件损坏、摘要必然不符（甚至在校验信息缺失时
// 直接安装坏包）。先落临时文件可保证 dst 只会收到一份完整数据。
func (m *mirrorProvider) downloadFrom(ctx context.Context, urlStr string, rel *wailsUpdater.Release, dst io.Writer, onProgress func(written, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s", i18n.T("log.updater_http_status", "Status", resp.StatusCode, "URL", urlStr))
	}

	tmp, err := os.CreateTemp("", "certflow-update-*.part")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	expected := rel.Artifact.Size
	total := expected
	if total == 0 && resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	written, err := io.Copy(tmp, &countingReader{r: resp.Body, onRead: func(n int64) {
		if onProgress != nil {
			onProgress(n, total)
		}
	}})
	if err != nil {
		return err
	}
	// 大小校验：期望大小已知且不符（多半是错误页/重定向页），回退下一源。
	if expected > 0 && written != expected {
		return fmt.Errorf("%s", i18n.T("log.updater_download_size_mismatch", "Expected", expected, "Actual", written))
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// 只有整包下载成功后才写 dst，保证多源重试不会污染框架侧文件与哈希。
	if _, err := io.Copy(dst, tmp); err != nil {
		return fmt.Errorf("%w: %w", errUpdaterDstWrite, err)
	}
	return nil
}

// countingReader 统计已读字节并回调进度。
type countingReader struct {
	r      io.Reader
	read   int64
	onRead func(delta int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.read += int64(n)
		if c.onRead != nil {
			c.onRead(c.read)
		}
	}
	return n, err
}

// fetchChecksum 从检测时选定的单一源拉取校验侧车文件（如 SHA256SUMS）。
// 解析出目标资产（rel.Artifact.Filename）的 sha256 摘要，并同时读取 SHA256SUMS 注释行中
// 发布的 build_time 与 git_commit（均由 CI 写入，作为 nightly 对比的权威基准）。
// 返回 (摘要, build_time, git_commit, 是否成功)；build_time / git_commit 解析失败时为
// 零值（time.Time{} / 空串），调用方忽略。
func (m *mirrorProvider) fetchChecksum(ctx context.Context, rel *wailsUpdater.Release, sidecar, source string) ([]byte, time.Time, string, bool) {
	// 兜底：rel 缺失不应 panic（否则会拖垮主进程）。
	// 注意：不能因 rel.Metadata == nil 直接失败——部分 Provider 返回的 Release 不填 Metadata。
	// 这里统一用 Metadata["github.release.tag"]，取不到时再回退 rel.Version（稳定版 tag 即发布版本号）。
	if rel == nil {
		logging.Warn("%s", i18n.T("log.updater_checksum_fetch_failed"))
		return nil, time.Time{}, "", false
	}
	tag, _ := rel.Metadata["github.release.tag"].(string)
	if tag == "" {
		tag = rel.Version
	}
	target := rel.Artifact.Filename

	var urls []string
	if source == "github" {
		// GitHub：资产 URL 目录替换 / 标准仓库地址。
		if ghURL, _ := rel.Metadata["github.asset.url"].(string); ghURL != "" {
			if idx := strings.LastIndex(ghURL, "/"); idx >= 0 {
				urls = append(urls, ghURL[:idx+1]+sidecar)
			}
		}
		if tag != "" && m.repo != "" {
			urls = append(urls, fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", m.repo, tag, sidecar))
		}
	} else {
		// CNB：仅 CNB 原始地址。
		if tag != "" {
			if u := m.buildURL(cnbDownloadTpl, tag, sidecar); u != "" {
				urls = append(urls, u)
			}
		}
	}
	if len(urls) == 0 {
		// 既无 tag 也无资产 URL，无法拼出任何 CNB 地址，明确记录原因而非静默失败。
		logging.Warn("%s", i18n.T("log.updater_checksum_no_url", "Tag", tag))
		return nil, time.Time{}, "", false
	}

	for _, u := range urls {
		logging.Debug("%s", i18n.T("log.updater_checksum_download", "URL", u))
		body, err := m.fetchText(ctx, u)
		if err != nil {
			logging.Warn("%s", i18n.T("log.updater_checksum_source_failed", "URL", u, "Error", err))
			continue
		}
		digest, ok := parseChecksumLine(string(body), target)
		if !ok {
			logging.Warn("%s", i18n.T("log.updater_checksum_parse_failed", "URL", u, "Target", target))
			continue
		}
		// 同时从 SHA256SUMS 的注释行读取发布时写入的 build_time 与 git_commit，
		// 作为 nightly 对比的权威基准（带校验、可靠，不依赖 releases API）。
		bt := parseChecksumBuildTime(string(body))
		commit := parseChecksumGitCommit(string(body))
		return digest, bt, commit, true
	}
	return nil, time.Time{}, "", false
}

// fetchText 从指定 URL 拉取文本内容（用于校验侧车文件与 API 元数据）。
// 使用不设总超时的下载客户端，这里补一个默认 60s 超时，避免小请求挂死。
func (m *mirrorProvider) fetchText(ctx context.Context, urlStr string) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_http_status", "Status", resp.StatusCode, "URL", urlStr))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// parseChecksumLine 从 sha256sum 风格的清单中提取 target 的摘要。
// 每行格式为 "<hex-digest>  <filename>"，文件名按 base name 比较，
// 容忍 sha256sum --binary 在文件名前加的 "*" 标记。
func parseChecksumLine(body, target string) ([]byte, bool) {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		if filepath.Base(name) == target || name == target {
			if digest, err := hex.DecodeString(fields[0]); err == nil {
				return digest, true
			}
		}
	}
	return nil, false
}

// parseChecksumBuildTime 从 sha256sum 风格的清单注释行中读取发布时写入的 build_time。
// CI 生成 SHA256SUMS 时需追加一行：# build_time=2006-01-02T15:04:05Z（UTC，RFC3339）。
// 该时间作为 nightly 版本时间对比的权威基准（带校验保障，不依赖 releases API 的 published_at）。
// 未找到或解析失败返回 time.Time{}。
func parseChecksumBuildTime(body string) time.Time {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.TrimSpace(strings.TrimPrefix(line, "#"))
		// 容忍 "# build_time=xxx" 或 "#build_time=xxx"（= 前后可有空格）。
		if !strings.HasPrefix(kv, "build_time") {
			continue
		}
		rest := strings.TrimPrefix(kv, "build_time")
		rest = strings.TrimPrefix(rest, "=")
		rest = strings.TrimSpace(rest)
		if t, err := time.Parse(time.RFC3339, rest); err == nil {
			return t
		}
		// 容忍带空格/换行的其它写法，再试一次去引号。
		if t, err := time.Parse(time.RFC3339, strings.Trim(rest, `"`)); err == nil {
			return t
		}
	}
	return time.Time{}
}

// parseChecksumGitCommit 从 sha256sum 风格的清单注释行中读取发布时写入的 git_commit（短 sha）。
// CI 生成 SHA256SUMS 时需追加一行：# git_commit=abc1234。
// 该提交作为 nightly 版本对比的优先判据（与 build_time 相比，能精确区分「代码是否变化」，
// 避免每日重打同一 commit 时因时间单调递增而被反复提示更新）。
// 未找到或解析失败返回空串（调用方退化回 build_time 对比）。
func parseChecksumGitCommit(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.TrimSpace(strings.TrimPrefix(line, "#"))
		// 容忍 "# git_commit=xxx" 或 "#git_commit=xxx"（= 前后可有空格）。
		if !strings.HasPrefix(kv, "git_commit") {
			continue
		}
		rest := strings.TrimPrefix(kv, "git_commit")
		rest = strings.TrimPrefix(rest, "=")
		rest = strings.TrimSpace(rest)
		// 只保留合法的十六进制提交串（短 sha，≤40 位），其它写法视为无效。
		rest = strings.Trim(rest, `"`)
		if rest != "" && len(rest) <= 40 && isHex(rest) {
			return rest
		}
	}
	return ""
}

// isHex 判断字符串是否全为十六进制字符。
func isHex(s string) bool {
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}
