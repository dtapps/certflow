package updater

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cnb.cool/cnb/sdk/go-cnb/cnb"
	"cnb.cool/cnb/sdk/go-cnb/cnb/types/api"
	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	giteeClient "gitee.com/sdk/golang-sdk-v5/client"
	giteeRepositories "gitee.com/sdk/golang-sdk-v5/client/repositories"
	"github.com/go-openapi/runtime"
	ghSDK "github.com/google/go-github/v93/github"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"golang.org/x/mod/semver"
)

const (
	sourceGitHub = "github"
	sourceCNB    = "cnb"
	sourceGitLab = "gitlab"
	sourceGitee  = "gitee"
)

// 更新源完全由构建期注入的 RepoSource 决定（GitHub / CNB 产物各走自己的源，用户不可切换），
// 检测、下载与校验均固定使用同一源，不跨源回退。

const (
	// cnbDownloadTpl：CNB 的 release 资源下载地址模板（仓库 dtapp/certflow）。
	// 占位符：{tag} {file}
	cnbDownloadTpl = "https://cnb.cool/dtapp/certflow/-/releases/download/{tag}/{file}"

	// cnbRepo：CNB 上的仓库路径（SDK 接口以 repo 参数传入）。
	cnbRepo = "dtapp/certflow"

	// gitlabRepo：GitLab 上的仓库路径（dtapps/certflow）。
	gitlabRepo = "dtapps/certflow"

	// giteeOwner / giteeRepo：Gitee 上的仓库路径（dtapps/certflow）。
	giteeOwner = "dtapps"
	giteeRepo  = "certflow"

	// checksumURLMetadataKey：Release 中 SHA256SUMS 链接地址的元数据 key。
	checksumURLMetadataKey = "release.checksum.url"

	// dlStatsProxy：下载中转前缀（自建 dl-stats 服务），GitHub / CNB / GitLab 统一使用。
	// 规则：原始下载链接原样拼接其后（中间一个斜杠），GET 会被计数并跳转源站；
	// HEAD 与直接访问源站不计数。中转失败即回退到未拼接前缀的原始源站地址。
	dlStatsProxy = "https://dl-stats.dtapp.net/"

	updateSourceMetadataKey = "certflow.update.source"

	// updaterBranch 只接受以 main 分支为发布目标的 Release。
	// GitHub target_commitish 可能是分支名也可能是提交 SHA，CNB tag_commitish 始终是 SHA，
	// 因此不能直接比较字段值，需通过 compare 接口校验提交是否属于该分支。
	updaterBranch = "main"
)

// mirrorProvider 包装 wailsGithub.Provider，并按构建来源选择 GitHub 或 CNB。
type mirrorProvider struct {
	*wailsGithub.Provider
	checkClient  *http.Client
	client       *http.Client
	cnbToken     string
	ghClient     *ghSDK.Client
	cnbClient    *cnb.Client
	gitlabToken  string
	gitlabClient *gitlab.Client
	giteeToken   string
	giteeClient  *giteeClient.Gitee

	// prerelease 控制是否包含预发布版本（对应设置项 Prerelease）。
	prerelease bool
	// repo 用于 GitHub Release 列表接口与拼出资产下载地址。
	repo string
	// assetMatcher 复用 github provider 的平台匹配逻辑。
	assetMatcher wailsGithub.AssetMatcher
	// blockInstall 为 true 时 Download 在整包下载完成后自检 SHA256 并返回错误，流程停在安装之前。
	// 【临时】仅开发版本（buildinfo.IsDev，Version 为 0.0.0）置为 true：检查更新、下载、
	// 摘要校验照常执行，只是不进入安装，避免本地测试时把开发版替换成发布版。
	// 测试完成后连同 Download 里的判断与 devBlockInstall 一并删除。
	blockInstall bool
}

// newMirrorProvider 基于 wailsGithub.Config 创建按构建来源（RepoSource）选源的 Provider。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
// cnbToken 由构建期 -ldflags 注入，不从运行时设置读取。
func newMirrorProvider(cfg wailsGithub.Config, checkClient, downloadClient *http.Client, cnbToken, gitlabToken, giteeToken string) (*mirrorProvider, error) {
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

	// GitLab API 走官方 SDK（go-gitlab），Token 可为空（公开仓库匿名可读）。
	gitlabHTTP := *checkClient
	gitlabClient, err := gitlab.NewClient(strings.TrimSpace(gitlabToken), gitlab.WithHTTPClient(&gitlabHTTP))
	if err != nil {
		return nil, err
	}

	return &mirrorProvider{
		Provider:     gh,
		checkClient:  checkClient,
		client:       downloadClient,
		cnbToken:     strings.TrimSpace(cnbToken),
		ghClient:     ghClient,
		cnbClient:    cnbClient,
		gitlabToken:  strings.TrimSpace(gitlabToken),
		gitlabClient: gitlabClient,
		giteeToken:   strings.TrimSpace(giteeToken),
		giteeClient:  giteeClient.NewHTTPClient(nil),
		prerelease:   cfg.Prerelease,
		repo:         cfg.Repository,
		assetMatcher: matcher,
		blockInstall: buildinfo.IsDev(),
	}, nil
}

// New 创建自更新 Provider。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
// prerelease 为预发布版本开关，由调用方在每次检测时传入最新用户设置。
// 仓库、Token 与 CNB Token 均取自构建期注入（internal/buildinfo），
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
	}, checkClient, downloadClient, buildinfo.CnbToken, buildinfo.GitlabToken, buildinfo.GiteeToken)
}

// joinTagsForLog 汇总 tag 列表用于日志输出，空列表显示 "-"。
func joinTagsForLog(tags []string) string {
	if len(tags) == 0 {
		return "-"
	}
	return strings.Join(tags, ", ")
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
		return sourceCNB
	}
	if buildinfo.IsGitLab() {
		return sourceGitLab
	}
	if buildinfo.IsGitee() {
		return sourceGitee
	}
	return sourceGitHub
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
	logging.Debug("%s", i18n.T("log.updater_source_selected", "RepoSource", buildinfo.RepoSource, "Source", source))
	if source == sourceCNB && m.cnbToken == "" {
		return nil, fmt.Errorf("%s", i18n.T("error.updater_cnb_token_required"))
	}

	var rel *wailsUpdater.Release
	var err error
	switch source {
	case sourceCNB:
		rel, err = m.checkCNB(ctx, req)
	case sourceGitLab:
		rel, err = m.checkGitLab(ctx, req)
	case sourceGitee:
		rel, err = m.checkGitee(ctx, req)
	default:
		rel, err = m.checkGitHub(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	setReleaseSource(rel, source)
	return rel, nil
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

// checkGitHub 通过 go-github SDK 取 Release 列表并挑选升级载荷。
// 只接受提交属于 main 分支的 Release（通过 compare 接口校验，不直接比较 commitish），
// 其他分支一律不参与候选；
// 预发布开关关闭时仅稳定版参与，打开时 rc/beta/alpha/nightly 等 semver 预发布也参与，
// 统一按 SemVer 取高于当前版本的最高版本，不设单独的 nightly 通道。
// 稳定版也走 releases 列表而非 releases/latest：后者按 GitHub 标记的 latest 返回，
// 若该 Release 非 main 分支会直接漏选更低的 main 版本，违反「只用 main」的约束。
// 没有匹配载荷时报错会带上本次实际资产清单，而不是只说「没有资产」。
func (m *mirrorProvider) checkGitHub(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	owner, repo, ok := splitRepo(m.repo)
	if !ok {
		return nil, nil
	}

	rels, resp, err := m.ghClient.Repositories.ListReleases(ctx, owner, repo, &ghSDK.ListOptions{PerPage: 30})
	if err != nil {
		if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, githubAPIError(resp, err)
	}
	rawTags := make([]string, 0, len(rels))
	for _, r := range rels {
		if r == nil {
			continue
		}
		rawTags = append(rawTags, r.GetTagName())
	}
	logging.Debug("%s", i18n.T("log.updater_release_list", "Count", len(rawTags), "Tags", joinTagsForLog(rawTags)))
	// 候选取 semver 最高且大于当前版本的非草稿项，且提交必须属于 main 分支。
	var rel *ghSDK.RepositoryRelease
	filteredTags := make([]string, 0, len(rels))
	for _, r := range rels {
		if r == nil || r.GetDraft() {
			continue
		}
		if !m.prerelease && r.GetPrerelease() {
			continue
		}
		tag := canonicalSemver(r.GetTagName())
		if !semver.IsValid(tag) || semver.Compare(tag, canonicalSemver(req.CurrentVersion)) <= 0 {
			continue
		}
		filteredTags = append(filteredTags, r.GetTagName())
		// 仅当候选版本更高时才请求 compare，避免为列表里每个 Release 都发一次校验请求。
		if rel != nil && semver.Compare(tag, canonicalSemver(rel.GetTagName())) <= 0 {
			continue
		}
		if !m.isReleaseOnUpdaterBranchGitHub(ctx, owner, repo, r.GetTargetCommitish()) {
			continue
		}
		rel = r
	}
	logging.Debug("%s", i18n.T("log.updater_release_filtered", "Count", len(filteredTags), "Tags", joinTagsForLog(filteredTags)))
	// 没有任何可用 Release（或都不高于当前版本）→ 无更新。
	if rel == nil {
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
			updateSourceMetadataKey:    sourceGitHub,
			"github.asset.contentType": picked.ContentType,
			"github.release.tag":       tag,
			"github.release.htmlURL":   rel.GetHTMLURL(),
			"github.asset.url":         picked.URL,
		},
	}
	// 与 wails 提供程序一致：从 SHA256SUMS 侧车取摘要用于安装前校验；取不到则降级跳过。
	if digest, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", sourceGitHub); ok {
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

// isReleaseOnUpdaterBranchGitHub 校验 Release 的目标提交是否属于 main 分支。
// GitHub 的 target_commitish 可能是分支名也可能是提交 SHA，不能直接比较字段值；
// 这里用 compare(main...<commitish>) 校验：head 相对 main 落后或相同（ahead_by == 0）
// 说明该提交是 main 的祖先或就是 main 本身；未合并到 main 的分支提交一律拒绝。
func (m *mirrorProvider) isReleaseOnUpdaterBranchGitHub(ctx context.Context, owner, repo, commitish string) bool {
	commitish = strings.TrimSpace(commitish)
	if commitish == "" {
		return false
	}
	if commitish == updaterBranch {
		return true
	}
	cmp, resp, err := m.ghClient.Repositories.CompareCommits(ctx, owner, repo, updaterBranch, commitish, nil)
	if err != nil {
		logging.Warn("%s", i18n.T("log.updater_branch_check_failed", "Branch", updaterBranch, "Commitish", commitish, "Error", githubAPIError(resp, err)))
		return false
	}
	if cmp == nil {
		return false
	}
	status := cmp.GetStatus()
	if status != "behind" && status != "identical" {
		return false
	}
	return cmp.GetAheadBy() == 0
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
			TagName:      rel.TagName,
			TagCommitish: rel.TagCommitish,
			Name:         rel.Name,
			Body:         rel.Body,
			Prerelease:   rel.Prerelease,
			Draft:        rel.Draft,
			PublishedAt:  parseCNBTime(rel.PublishedAt),
			Assets:       assets,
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

// checkCNB 通过 go-cnb SDK 取 Release 列表并挑选升级载荷。
// 只接受提交属于 main 分支的 Release（通过 compare 接口校验）；
// 预发布开关关闭时仅稳定版参与，打开时包含 nightly 在内的 semver 预发布也参与，
// 统一按 SemVer 取高于当前版本的最高版本。
func (m *mirrorProvider) checkCNB(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	rels, err := m.fetchCNBReleases(ctx)
	if unauth, ok := errors.AsType[*cnbUnauthorizedError](err); ok {
		return nil, fmt.Errorf("%s", i18n.T("error.updater_cnb_unauthorized", "Status", http.StatusUnauthorized, "Body", unauth.detail))
	}
	if err != nil {
		return nil, err
	}
	rawTags := make([]string, 0, len(rels))
	for _, rel := range rels {
		rawTags = append(rawTags, rel.TagName)
	}
	logging.Debug("%s", i18n.T("log.updater_release_list", "Count", len(rawTags), "Tags", joinTagsForLog(rawTags)))
	rel, ok := m.pickNewestCNBRelease(ctx, rels, req.CurrentVersion, m.prerelease)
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
			updateSourceMetadataKey:    sourceCNB,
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
		if digest, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", sourceCNB); ok {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		} else {
			logging.Warn("%s", i18n.T("log.updater_checksum_fetch_failed"))
		}
	}
	return out, nil
}

// checkGitLab 通过 go-gitlab SDK 取 Release 列表并挑选升级载荷。
// 只接受提交属于 main 分支的 Release（通过 compare 接口校验）；
// 预发布开关关闭时仅稳定版参与，打开时包含 nightly 在内的 semver 预发布也参与，
// 统一按 SemVer 取高于当前版本的最高版本。
func (m *mirrorProvider) checkGitLab(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	rels, resp, err := m.gitlabClient.Releases.ListReleases(gitlabRepo, &gitlab.ListReleasesOptions{
		ListOptions: gitlab.ListOptions{Page: 1, PerPage: 30},
	}, gitlab.WithContext(ctx))
	if err != nil {
		status := 0
		if resp != nil && resp.Response != nil {
			status = resp.StatusCode
		}
		if status == http.StatusNotFound {
			return nil, nil
		}
		if status == 0 {
			return nil, fmt.Errorf("%s", i18n.T("log.updater_gitlab_api_unreachable", "Error", err))
		}
		return nil, fmt.Errorf("%s", i18n.T("log.updater_gitlab_api_error", "Status", status, "Body", err.Error()))
	}
	rawTags := make([]string, 0, len(rels))
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		rawTags = append(rawTags, rel.TagName)
	}
	logging.Debug("%s", i18n.T("log.updater_release_list", "Count", len(rawTags), "Tags", joinTagsForLog(rawTags)))

	// 候选取 semver 最高且大于当前版本、未标记为即将发布的项，且提交必须属于 main 分支。
	var rel *gitlab.Release
	filteredTags := make([]string, 0, len(rels))
	for _, r := range rels {
		if r == nil || r.UpcomingRelease {
			continue
		}
		tag := canonicalSemver(r.TagName)
		if !semver.IsValid(tag) {
			continue
		}
		if !m.prerelease && semver.Prerelease(tag) != "" {
			continue
		}
		if semver.Compare(tag, canonicalSemver(req.CurrentVersion)) <= 0 {
			continue
		}
		filteredTags = append(filteredTags, r.TagName)
		// 仅当候选版本更高时才请求 compare，避免为列表里每个 Release 都发一次校验请求。
		if rel != nil && semver.Compare(tag, canonicalSemver(rel.TagName)) <= 0 {
			continue
		}
		if !m.isReleaseOnUpdaterBranchGitLab(ctx, r.Commit.ID) {
			continue
		}
		rel = r
	}
	logging.Debug("%s", i18n.T("log.updater_release_filtered", "Count", len(filteredTags), "Tags", joinTagsForLog(filteredTags)))
	if rel == nil {
		return nil, nil
	}

	tag := rel.TagName
	assets, checksumURL := asReleaseAssetsGitLab(rel)
	idx := m.assetMatcher(req, assets)
	if idx < 0 || idx >= len(assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", tag, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(assets)))
	}
	picked := assets[idx]
	prerelease := semver.Prerelease(canonicalSemver(tag)) != ""
	htmlURL := "https://gitlab.com/" + gitlabRepo + "/-/releases/" + tag
	metadata := map[string]any{
		updateSourceMetadataKey:    sourceGitLab,
		"github.asset.contentType": "",
		"github.release.tag":       tag,
		"github.release.htmlURL":   htmlURL,
		"github.asset.url":         picked.URL,
	}
	if checksumURL != "" {
		metadata[checksumURLMetadataKey] = checksumURL
	}
	out := &wailsUpdater.Release{
		Version:     strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V"),
		Channel:     releaseChannel(prerelease),
		Name:        rel.Name,
		Notes:       rel.Description,
		PublishedAt: gitlabReleasePublishedAt(rel),
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: metadata,
	}
	if digest, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", sourceGitLab); ok {
		out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
	}
	return out, nil
}

// gitlabReleasePublishedAt 取 GitLab Release 发布时间，缺失时回退到创建时间。
func gitlabReleasePublishedAt(rel *gitlab.Release) time.Time {
	if rel == nil {
		return time.Time{}
	}
	if rel.ReleasedAt != nil {
		return *rel.ReleasedAt
	}
	if rel.CreatedAt != nil {
		return *rel.CreatedAt
	}
	return time.Time{}
}

// asReleaseAssetsGitLab 将 GitLab Release 的资产链接转为 wailsGithub.ReleaseAsset，
// URL 优先取 direct_asset_url；同时返回 SHA256SUMS 链接的下载地址（如有）。
func asReleaseAssetsGitLab(rel *gitlab.Release) ([]wailsGithub.ReleaseAsset, string) {
	if rel == nil {
		return nil, ""
	}
	assets := make([]wailsGithub.ReleaseAsset, 0, len(rel.Assets.Links))
	checksumURL := ""
	for _, link := range rel.Assets.Links {
		if link == nil {
			continue
		}
		u := link.DirectAssetURL
		if u == "" {
			u = link.URL
		}
		if strings.EqualFold(strings.TrimSpace(link.Name), "SHA256SUMS") && checksumURL == "" {
			checksumURL = u
		}
		assets = append(assets, wailsGithub.ReleaseAsset{
			Name: link.Name,
			URL:  u,
		})
	}
	return assets, checksumURL
}

// isReleaseOnUpdaterBranchGitLab 校验 Release 的提交是否属于 main 分支。
// 使用 compare(main...<sha>)：返回的 commits 是从 main 到 sha 独有的提交，
// 为空说明该提交已被 main 包含（或是 main 本身）。
func (m *mirrorProvider) isReleaseOnUpdaterBranchGitLab(ctx context.Context, commitish string) bool {
	commitish = strings.TrimSpace(commitish)
	if commitish == "" {
		return false
	}
	if commitish == updaterBranch {
		return true
	}
	from := updaterBranch
	to := commitish
	cmp, _, err := m.gitlabClient.Repositories.Compare(gitlabRepo, &gitlab.CompareOptions{From: &from, To: &to}, gitlab.WithContext(ctx))
	if err != nil {
		logging.Warn("%s", i18n.T("log.updater_branch_check_failed", "Branch", updaterBranch, "Commitish", commitish, "Error", err))
		return false
	}
	if cmp == nil || cmp.CompareTimeout {
		return false
	}
	return len(cmp.Commits) == 0
}

// giteeRelease / giteeReleaseAsset 是 Gitee Release 的更新器内部结构。
// SDK 生成的 models.Release 将 assets 定义为 []string，与实际返回的对象数组不符，
// 因此通过 SDK 的 transport 使用自定义响应解码。
type giteeRelease struct {
	ID              int32               `json:"id"`
	TagName         string              `json:"tag_name"`
	TargetCommitish string              `json:"target_commitish"`
	Prerelease      bool                `json:"prerelease"`
	Name            string              `json:"name"`
	Body            string              `json:"body"`
	CreatedAt       time.Time           `json:"created_at"`
	Assets          []giteeReleaseAsset `json:"assets"`
}

type giteeReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type giteeCompare struct {
	MergeBaseCommit *giteeCommit  `json:"merge_base_commit"`
	Commits         []giteeCommit `json:"commits"`
}

type giteeCommit struct {
	SHA string `json:"sha"`
}

type giteeReleaseListReader struct{}

func (giteeReleaseListReader) ReadResponse(response runtime.ClientResponse, consumer runtime.Consumer) (any, error) {
	if response.Code() != http.StatusOK {
		return nil, runtime.NewAPIError("[GET /v5/repos/{owner}/{repo}/releases] getReleases", response, response.Code())
	}
	var payload []giteeRelease
	if err := consumer.Consume(response.Body(), &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

type giteeCompareReader struct{}

func (giteeCompareReader) ReadResponse(response runtime.ClientResponse, consumer runtime.Consumer) (any, error) {
	if response.Code() != http.StatusOK {
		return nil, runtime.NewAPIError("[GET /v5/repos/{owner}/{repo}/compare/{base}...{head}] getCompareBaseHead", response, response.Code())
	}
	payload := &giteeCompare{}
	if err := consumer.Consume(response.Body(), payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func giteeAPIStatus(err error) int {
	var apiErr *runtime.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return 0
}

// fetchGiteeReleases 通过 Gitee SDK 拉取 Release 列表（固定第一页 30 条，按创建时间倒序）。
func (m *mirrorProvider) fetchGiteeReleases(ctx context.Context) ([]giteeRelease, error) {
	perPage := int32(30)
	direction := "desc"
	params := giteeRepositories.NewGetReleasesParamsWithContext(ctx)
	params.Owner = giteeOwner
	params.Repo = giteeRepo
	params.PerPage = &perPage
	params.Direction = &direction
	params.HTTPClient = m.checkClient
	if m.giteeToken != "" {
		params.AccessToken = &m.giteeToken
	}
	res, err := m.giteeClient.Transport.Submit(&runtime.ClientOperation{
		ID:                 "getReleases",
		Method:             http.MethodGet,
		PathPattern:        "/v5/repos/{owner}/{repo}/releases",
		ProducesMediaTypes: []string{"application/json"},
		ConsumesMediaTypes: []string{"application/json"},
		Schemes:            []string{"https"},
		Params:             params,
		Reader:             giteeReleaseListReader{},
		Client:             m.checkClient,
		Context:            ctx,
	})
	if err != nil {
		return nil, err
	}
	rels, _ := res.([]giteeRelease)
	return rels, nil
}

// checkGitee 通过 Gitee SDK 取 Release 列表并挑选升级载荷。
// 只接受提交属于 main 分支的 Release（通过 compare 接口校验）；
// 预发布开关关闭时仅稳定版参与，打开时包含 nightly 在内的 semver 预发布也参与，
// 统一按 SemVer 取高于当前版本的最高版本。
func (m *mirrorProvider) checkGitee(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	rels, err := m.fetchGiteeReleases(ctx)
	if err != nil {
		status := giteeAPIStatus(err)
		if status == http.StatusNotFound {
			return nil, nil
		}
		if status == 0 {
			return nil, fmt.Errorf("%s", i18n.T("log.updater_gitee_api_unreachable", "Error", err))
		}
		return nil, fmt.Errorf("%s", i18n.T("log.updater_gitee_api_error", "Status", status, "Body", err.Error()))
	}
	rawTags := make([]string, 0, len(rels))
	for i := range rels {
		rawTags = append(rawTags, rels[i].TagName)
	}
	logging.Debug("%s", i18n.T("log.updater_release_list", "Count", len(rawTags), "Tags", joinTagsForLog(rawTags)))

	// 候选取 semver 最高且大于当前版本、非预发布的项，且提交必须属于 main 分支。
	var rel *giteeRelease
	filteredTags := make([]string, 0, len(rels))
	for i := range rels {
		r := &rels[i]
		tag := canonicalSemver(r.TagName)
		if !semver.IsValid(tag) {
			continue
		}
		isPre := r.Prerelease || semver.Prerelease(tag) != ""
		if !m.prerelease && isPre {
			continue
		}
		if semver.Compare(tag, canonicalSemver(req.CurrentVersion)) <= 0 {
			continue
		}
		filteredTags = append(filteredTags, r.TagName)
		// 仅当候选版本更高时才请求 compare，避免为列表里每个 Release 都发一次校验请求。
		if rel != nil && semver.Compare(tag, canonicalSemver(rel.TagName)) <= 0 {
			continue
		}
		if !m.isReleaseOnUpdaterBranchGitee(ctx, r.TargetCommitish) {
			continue
		}
		rel = r
	}
	logging.Debug("%s", i18n.T("log.updater_release_filtered", "Count", len(filteredTags), "Tags", joinTagsForLog(filteredTags)))
	if rel == nil {
		return nil, nil
	}

	tag := rel.TagName
	assets, checksumURL := asReleaseAssetsGitee(rel)
	idx := m.assetMatcher(req, assets)
	if idx < 0 || idx >= len(assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", tag, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(assets)))
	}
	picked := assets[idx]
	isPre := rel.Prerelease || semver.Prerelease(canonicalSemver(tag)) != ""
	htmlURL := "https://gitee.com/" + giteeOwner + "/" + giteeRepo + "/releases/tag/" + tag
	metadata := map[string]any{
		updateSourceMetadataKey:    sourceGitee,
		"github.asset.contentType": "",
		"github.release.tag":       tag,
		"github.release.htmlURL":   htmlURL,
		"github.asset.url":         picked.URL,
	}
	if checksumURL != "" {
		metadata[checksumURLMetadataKey] = checksumURL
	}
	out := &wailsUpdater.Release{
		Version:     strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V"),
		Channel:     releaseChannel(isPre),
		Name:        rel.Name,
		Notes:       rel.Body,
		PublishedAt: rel.CreatedAt,
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: metadata,
	}
	if digest, ok := m.fetchChecksum(ctx, out, "SHA256SUMS", sourceGitee); ok {
		out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
	}
	return out, nil
}

// asReleaseAssetsGitee 将 Gitee Release 附件转为 wailsGithub.ReleaseAsset，
// 同时返回 SHA256SUMS 附件的下载地址（如有）。
func asReleaseAssetsGitee(rel *giteeRelease) ([]wailsGithub.ReleaseAsset, string) {
	if rel == nil {
		return nil, ""
	}
	assets := make([]wailsGithub.ReleaseAsset, 0, len(rel.Assets))
	checksumURL := ""
	for _, a := range rel.Assets {
		if strings.EqualFold(strings.TrimSpace(a.Name), "SHA256SUMS") && checksumURL == "" {
			checksumURL = a.BrowserDownloadURL
		}
		assets = append(assets, wailsGithub.ReleaseAsset{
			Name: a.Name,
			Size: a.Size,
			URL:  a.BrowserDownloadURL,
		})
	}
	return assets, checksumURL
}

// isReleaseOnUpdaterBranchGitee 校验 Release 的提交是否属于 main 分支。
// 使用 compare(main...<sha>)：merge_base_commit 等于该提交说明它已被 main 包含。
func (m *mirrorProvider) isReleaseOnUpdaterBranchGitee(ctx context.Context, commitish string) bool {
	commitish = strings.TrimSpace(commitish)
	if commitish == "" {
		return false
	}
	if commitish == updaterBranch {
		return true
	}
	params := giteeRepositories.NewGetCompareBaseHeadParamsWithContext(ctx)
	params.Owner = giteeOwner
	params.Repo = giteeRepo
	params.Base = updaterBranch
	params.Head = commitish
	params.HTTPClient = m.checkClient
	if m.giteeToken != "" {
		params.AccessToken = &m.giteeToken
	}
	res, err := m.giteeClient.Transport.Submit(&runtime.ClientOperation{
		ID:                 "getCompareBaseHead",
		Method:             http.MethodGet,
		PathPattern:        "/v5/repos/{owner}/{repo}/compare/{base}...{head}",
		ProducesMediaTypes: []string{"application/json"},
		ConsumesMediaTypes: []string{"application/json"},
		Schemes:            []string{"https"},
		Params:             params,
		Reader:             giteeCompareReader{},
		Client:             m.checkClient,
		Context:            ctx,
	})
	if err != nil {
		logging.Warn("%s", i18n.T("log.updater_branch_check_failed", "Branch", updaterBranch, "Commitish", commitish, "Error", err))
		return false
	}
	cmp, _ := res.(*giteeCompare)
	if cmp == nil || cmp.MergeBaseCommit == nil {
		return false
	}
	return strings.EqualFold(cmp.MergeBaseCommit.SHA, commitish)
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

// pickNewestCNBRelease 从 CNB Release 列表中挑选版本号最高的稳定/预发布候选，
// 只接受提交属于 main 分支的项（通过 compare 接口校验）。
func (m *mirrorProvider) pickNewestCNBRelease(ctx context.Context, rels []cnbRelease, currentVersion string, includePrerelease bool) (cnbRelease, bool) {
	candidates := make([]cnbRelease, 0, len(rels))
	for _, rel := range rels {
		tag := canonicalSemver(rel.TagName)
		if rel.Draft || (!includePrerelease && rel.Prerelease) || !semver.IsValid(tag) {
			continue
		}
		if semver.Compare(tag, canonicalSemver(currentVersion)) <= 0 {
			continue
		}
		candidates = append(candidates, rel)
	}
	// 按版本从高到低依次校验，遇到第一个属于 main 分支的即结果，避免为列表里每个
	// Release 都发一次 compare 请求。
	sort.SliceStable(candidates, func(i, j int) bool {
		return semver.Compare(canonicalSemver(candidates[i].TagName), canonicalSemver(candidates[j].TagName)) > 0
	})
	filteredTags := make([]string, 0, len(candidates))
	for _, rel := range candidates {
		filteredTags = append(filteredTags, rel.TagName)
	}
	logging.Debug("%s", i18n.T("log.updater_release_filtered", "Count", len(filteredTags), "Tags", joinTagsForLog(filteredTags)))
	for _, rel := range candidates {
		if m.isReleaseOnUpdaterBranchCNB(ctx, rel.TagCommitish) {
			return rel, true
		}
	}
	return cnbRelease{}, false
}

// isReleaseOnUpdaterBranchCNB 校验 Release 的目标提交是否属于 main 分支。
// CNB 的 tag_commitish 始终是提交 SHA，不能直接与分支名比较，需用
// compare(main...<sha>) 校验该提交是否已被 main 包含：head 相对 main 没有独有提交
// （TotalCommits == 0）且 merge base 即 head 本身。
func (m *mirrorProvider) isReleaseOnUpdaterBranchCNB(ctx context.Context, commitish string) bool {
	commitish = strings.TrimSpace(commitish)
	if commitish == "" {
		return false
	}
	if commitish == updaterBranch {
		return true
	}
	cmp, _, err := m.cnbClient.Git.GetCompareCommits(ctx, cnbRepo, updaterBranch+"..."+commitish)
	if err != nil {
		logging.Warn("%s", i18n.T("log.updater_branch_check_failed", "Branch", updaterBranch, "Commitish", commitish, "Error", err))
		return false
	}
	if cmp == nil || cmp.TotalCommits != 0 {
		return false
	}
	if cmp.HeadCommit != nil && cmp.MergeBaseCommit != nil {
		return strings.EqualFold(cmp.HeadCommit.Sha, cmp.MergeBaseCommit.Sha)
	}
	return true
}

// cnbRelease / cnbReleaseAsset 是 CNB Release 的更新器内部结构（由 go-cnb SDK 转换而来）。
// 与 GitHub 结构基本一致，但 asset.id 为字符串、且资产自带 hash_value（sha256）。
type cnbRelease struct {
	TagName      string
	TagCommitish string
	Name         string
	Body         string
	Prerelease   bool
	Draft        bool
	PublishedAt  time.Time
	Assets       []cnbReleaseAsset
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
	if source != sourceCNB && source != sourceGitLab && source != sourceGitee {
		source = sourceGitHub
	}

	// 候选下载地址：先试 dl-stats 中转（计数），失败回退未拼接前缀的原始源站。
	type candidate struct {
		source string
		url    string
	}
	var candidates []candidate

	switch source {
	case sourceGitHub:
		// GitHub 原始资产地址。
		ghURL, _ := rel.Metadata["github.asset.url"].(string)
		if ghURL == "" && tag != "" && m.repo != "" {
			ghURL = fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", m.repo, tag, file)
		}
		if ghURL != "" {
			candidates = append(candidates,
				candidate{"dl-stats(github)", dlStatsProxy + ghURL},
				candidate{sourceGitHub, ghURL},
			)
		}
	case sourceGitLab:
		// GitLab Release 资产链接地址。
		if glURL, _ := rel.Metadata["github.asset.url"].(string); glURL != "" {
			candidates = append(candidates,
				candidate{"dl-stats(gitlab)", dlStatsProxy + glURL},
				candidate{sourceGitLab, glURL},
			)
		}
	case sourceGitee:
		// Gitee Release 资产链接地址。
		if giteeURL, _ := rel.Metadata["github.asset.url"].(string); giteeURL != "" {
			candidates = append(candidates,
				candidate{"dl-stats(gitee)", dlStatsProxy + giteeURL},
				candidate{sourceGitee, giteeURL},
			)
		}
	default:
		// CNB 原始资产地址。
		if u := m.buildURL(cnbDownloadTpl, tag, file); u != "" {
			candidates = append(candidates,
				candidate{"dl-stats(cnb)", dlStatsProxy + u},
				candidate{sourceCNB, u},
			)
		}
	}

	// 【临时】开发版本：下载照常进行，这里对写入框架的同一份字节同步计算 sha256，供下载完成后自检。
	var devHash hash.Hash
	if m.blockInstall {
		devHash = sha256.New()
		dst = io.MultiWriter(dst, devHash)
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
		// 【临时】开发版本只检查不更新：整包已下载，自检摘要后报错，流程停在安装之前。
		// 返回的 error 由 updater 框架以 EventError 展示在升级窗口，作为给开发者的提示。
		if m.blockInstall {
			return m.devBlockInstall(rel, devHash.Sum(nil))
		}
		return nil
	}
	if len(candidates) == 0 {
		return fmt.Errorf("%s", i18n.T("log.updater_no_download_url", "Version", rel.Version, "File", file))
	}
	// 所有下载源均失败：带上尝试过的源与最后一次错误，便于定位是网络、鉴权还是资产缺失。
	return fmt.Errorf("%s", i18n.T("log.updater_download_all_failed", "Sources", strings.Join(tried, ", "), "LastError", lastErr))
}

// devBlockInstall 【临时】开发版本只检查不更新：整包已下载完成，这里用检测时记录的摘要（SHA256）
// 比对下载结果，然后返回错误让流程停在安装之前。
// 框架自己的校验在 Download 返回 nil 之后才执行，直接返回错误到不了那一步，所以由这里自检。
// 测试完成后连同 blockInstall 一并删除。
func (m *mirrorProvider) devBlockInstall(rel *wailsUpdater.Release, sum []byte) error {
	v := rel.Verification
	if v == nil || len(v.Digest) == 0 {
		return errors.New(i18n.T("log.updater_dev_no_checksum", "Version", buildinfo.Version))
	}
	if subtle.ConstantTimeCompare(sum, v.Digest) != 1 {
		return errors.New(i18n.T("log.updater_dev_checksum_mismatch",
			"Version", buildinfo.Version,
			"Expected", hex.EncodeToString(v.Digest),
			"Actual", hex.EncodeToString(sum)))
	}
	return errors.New(i18n.T("log.updater_dev_skipped", "Version", buildinfo.Version))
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
// 解析出目标资产（rel.Artifact.Filename）的 sha256 摘要。
// 返回 (摘要, 是否成功)。
func (m *mirrorProvider) fetchChecksum(ctx context.Context, rel *wailsUpdater.Release, sidecar, source string) ([]byte, bool) {
	// 兜底：rel 缺失不应 panic（否则会拖垮主进程）。
	// 注意：不能因 rel.Metadata == nil 直接失败——部分 Provider 返回的 Release 不填 Metadata。
	// 这里统一用 Metadata["github.release.tag"]，取不到时再回退 rel.Version（稳定版 tag 即发布版本号）。
	if rel == nil {
		logging.Warn("%s", i18n.T("log.updater_checksum_fetch_failed"))
		return nil, false
	}
	tag, _ := rel.Metadata["github.release.tag"].(string)
	if tag == "" {
		tag = rel.Version
	}
	target := rel.Artifact.Filename

	var urls []string
	switch source {
	case sourceGitHub:
		// GitHub：资产 URL 目录替换 / 标准仓库地址。
		if ghURL, _ := rel.Metadata["github.asset.url"].(string); ghURL != "" {
			if idx := strings.LastIndex(ghURL, "/"); idx >= 0 {
				urls = append(urls, ghURL[:idx+1]+sidecar)
			}
		}
		if tag != "" && m.repo != "" {
			urls = append(urls, fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", m.repo, tag, sidecar))
		}
	case sourceGitLab, sourceGitee:
		// GitLab / Gitee：优先使用 Release 中同名校验链接，否则按资产 URL 同目录拼接。
		if u, _ := rel.Metadata[checksumURLMetadataKey].(string); u != "" {
			urls = append(urls, u)
		}
		if assetURL, _ := rel.Metadata["github.asset.url"].(string); assetURL != "" {
			if idx := strings.LastIndex(assetURL, "/"); idx >= 0 {
				derived := assetURL[:idx+1] + sidecar
				if len(urls) == 0 || urls[0] != derived {
					urls = append(urls, derived)
				}
			}
		}
	default:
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
		return nil, false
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
		return digest, true
	}
	return nil, false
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
