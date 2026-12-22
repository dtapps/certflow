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

	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	"golang.org/x/mod/semver"
)

// 更新源完全由构建期注入的 RepoSource 决定（GitHub / CNB / GitLab / Gitee 产物各走自己的源，
// 用户不可切换），检测、下载与校验均固定使用同一源，不跨源回退。

// mirrorProvider 实现 Wails 的 updater.Provider，负责统一的检测、下载与校验流程，
// 各更新源的差异由 releaseSource 封装。
type mirrorProvider struct {
	checkClient *http.Client
	client      *http.Client

	// prerelease 控制是否包含预发布版本（对应设置项 Prerelease）。
	prerelease bool
	// assetMatcher 复用 github provider 的平台匹配逻辑。
	assetMatcher wailsGithub.AssetMatcher
	// blockInstall 为 true 时 Download 在整包下载完成后自检 SHA256 并返回错误，流程停在安装之前。
	// 【临时】仅开发版本（buildinfo.IsDev，Version 为 0.0.0）置为 true：检查更新、下载、
	// 摘要校验照常执行，只是不进入安装，避免本地测试时把开发版替换成发布版。
	// 测试完成后连同 Download 里的判断与 devBlockInstall 一并删除。
	blockInstall bool

	src releaseSource
}

// providerOptions 是创建 mirrorProvider 所需的参数。
type providerOptions struct {
	checkClient    *http.Client
	downloadClient *http.Client
	prerelease     bool
	assetMatcher   wailsGithub.AssetMatcher
	githubToken    string
	cnbToken       string
	gitlabToken    string
	giteeToken     string
}

// sourceDeps 是创建具体更新源所需的依赖。
type sourceDeps struct {
	checkClient *http.Client
	githubToken string
	cnbToken    string
	gitlabToken string
	giteeToken  string
}

// newReleaseSource 按构建期 RepoSource 选择具体更新源。
func newReleaseSource(deps sourceDeps) (releaseSource, error) {
	switch {
	case buildinfo.IsCNB():
		return newCNBSource(deps.checkClient, deps.cnbToken), nil
	case buildinfo.IsGitLab():
		return newGitLabSource(deps.checkClient, deps.gitlabToken)
	case buildinfo.IsGitee():
		return newGiteeSource(deps.checkClient, deps.giteeToken), nil
	default:
		return newGitHubSource(deps.checkClient, deps.githubToken)
	}
}

// newMirrorProvider 创建公共层 Provider：先按构建来源选源，再组装检测、下载与校验流程。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
func newMirrorProvider(opts providerOptions) (*mirrorProvider, error) {
	matcher := opts.assetMatcher
	if matcher == nil {
		matcher = wailsGithub.DefaultAssetMatcher
	}
	src, err := newReleaseSource(sourceDeps{
		checkClient: opts.checkClient,
		githubToken: opts.githubToken,
		cnbToken:    opts.cnbToken,
		gitlabToken: opts.gitlabToken,
		giteeToken:  opts.giteeToken,
	})
	if err != nil {
		return nil, err
	}
	return &mirrorProvider{
		checkClient:  opts.checkClient,
		client:       opts.downloadClient,
		prerelease:   opts.prerelease,
		assetMatcher: matcher,
		blockInstall: buildinfo.IsDev(),
		src:          src,
	}, nil
}

// New 创建自更新 Provider。
// checkClient 用于版本检测（带总超时，避免检测请求挂死）；
// downloadClient 用于下载升级包（不设总超时，避免大文件被中途掐断）。
// prerelease 为预发布版本开关，由调用方在每次检测时传入最新用户设置。
// 仓库、Token 与各源 Token 均取自构建期注入（internal/buildinfo），
// 更新源由 RepoSource 决定，用户不可切换。
func New(checkClient, downloadClient *http.Client, prerelease bool) (wailsUpdater.Provider, error) {
	return newMirrorProvider(providerOptions{
		checkClient:    checkClient,
		downloadClient: downloadClient,
		prerelease:     prerelease,
		// 自定义资源匹配：仅匹配「升级专用文件」（文件名以 updater- 开头）。
		// 打包/安装文件（Windows -installer.exe、macOS .app.zip、Linux
		// AppImage/deb/rpm/pkg.tar.zst）只用于首次安装，不用于自更新；
		// 升级文件统一压缩（Windows/macOS 为 .zip，Linux 为 .tar.gz），内
		// 含单一二进制，由 updater 下载、校验（SHA256SUMS）后替换自身。
		assetMatcher: matchUpdaterAsset,
		githubToken:  buildinfo.GithubToken,
		cnbToken:     buildinfo.CnbToken,
		gitlabToken:  buildinfo.GitlabToken,
		giteeToken:   buildinfo.GiteeToken,
	})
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

// Check 按构建来源（RepoSource）选定的更新源检测版本，不跨源回退。
func (m *mirrorProvider) Check(ctx context.Context, req wailsUpdater.CheckRequest) (*wailsUpdater.Release, error) {
	logging.Debug("%s", i18n.T("log.updater_source_selected", "RepoSource", buildinfo.RepoSource, "Source", m.src.Name()))

	rels, err := m.src.List(ctx)
	if err != nil {
		return nil, err
	}
	rawTags := make([]string, 0, len(rels))
	for _, rel := range rels {
		if rel != nil {
			rawTags = append(rawTags, rel.tag)
		}
	}
	logging.Debug("%s", i18n.T("log.updater_release_list", "Count", len(rawTags), "Tags", joinTagsForLog(rawTags)))

	// 统一过滤和排序：排除 draft、预发布开关关闭时排除 prerelease、
	// 只保留合法 semver 且高于当前版本的版本，按 semver 从高到低排序。
	candidates := filterSourceReleases(rels, req.CurrentVersion, m.prerelease)
	filteredTags := make([]string, 0, len(candidates))
	for _, rel := range candidates {
		filteredTags = append(filteredTags, rel.tag)
	}
	logging.Debug("%s", i18n.T("log.updater_release_filtered", "Count", len(filteredTags), "Tags", joinTagsForLog(filteredTags)))

	// 依次校验候选是否属于 main 分支，遇到第一个属于 main 的即结果。
	cache := make(map[string]bool)
	var picked *sourceRelease
	for _, rel := range candidates {
		ok, err := commitOnBranchCached(ctx, m.src, rel.ref, cache)
		if err != nil {
			logging.Warn("%s", i18n.T("log.updater_branch_check_failed", "Branch", updaterBranch, "Commitish", rel.ref, "Error", err))
			continue
		}
		if ok {
			picked = rel
			break
		}
	}
	if picked == nil {
		logging.Debug("%s", i18n.T("log.updater_no_update", "Current", req.CurrentVersion))
		return nil, nil
	}

	rel, err := m.src.Resolve(ctx, req, picked, cache)
	if err != nil {
		return nil, err
	}
	if rel == nil {
		logging.Debug("%s", i18n.T("log.updater_no_update", "Current", req.CurrentVersion))
		return nil, nil
	}
	return m.buildRelease(ctx, req, rel)
}

// filterSourceReleases 统一过滤并按 SemVer 从高到低排序候选。
func filterSourceReleases(rels []*sourceRelease, currentVersion string, includePrerelease bool) []*sourceRelease {
	cur := canonicalSemver(currentVersion)
	out := make([]*sourceRelease, 0, len(rels))
	for _, rel := range rels {
		if rel == nil || rel.draft {
			continue
		}
		if !includePrerelease && rel.prerelease {
			continue
		}
		tag := canonicalSemver(rel.tag)
		if !semver.IsValid(tag) || semver.Compare(tag, cur) <= 0 {
			continue
		}
		out = append(out, rel)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return semver.Compare(canonicalSemver(out[i].tag), canonicalSemver(out[j].tag)) > 0
	})
	return out
}

// buildRelease 把统一候选转为 wails Release：匹配平台资产、组装下载地址元数据，
// 并优先使用资产自带摘要，否则拉取 SHA256SUMS 侧车解析摘要。
func (m *mirrorProvider) buildRelease(ctx context.Context, req wailsUpdater.CheckRequest, rel *sourceRelease) (*wailsUpdater.Release, error) {
	idx := m.assetMatcher(req, rel.assets)
	if idx < 0 || idx >= len(rel.assets) {
		return nil, fmt.Errorf("%s", i18n.T("log.updater_release_no_asset", "Tag", rel.tag, "Platform", req.Platform, "Arch", req.Arch, "Assets", assetNamesForError(rel.assets)))
	}
	picked := rel.assets[idx]

	metadata := map[string]any{
		updateSourceMetadataKey:    m.src.Name(),
		"github.asset.contentType": picked.ContentType,
		"github.release.tag":       rel.tag,
		"github.release.htmlURL":   rel.htmlURL,
		"github.asset.url":         picked.URL,
	}
	for k, v := range rel.extraMeta {
		metadata[k] = v
	}

	out := &wailsUpdater.Release{
		Version:     strings.TrimPrefix(strings.TrimPrefix(rel.tag, "v"), "V"),
		Channel:     releaseChannel(rel.prerelease),
		Name:        rel.name,
		Notes:       rel.body,
		PublishedAt: rel.publishedAt,
		Artifact: wailsUpdater.Artifact{
			Filename: picked.Name,
			Filetype: ftypeOfLocal(picked.Name),
			Size:     picked.Size,
			Platform: req.Platform,
			Arch:     req.Arch,
		},
		Metadata: metadata,
	}

	// 资产自带 hash（如 CNB）优先用于校验。
	if idx < len(rel.assetHashes) && rel.assetHashes[idx] != "" {
		if digest, err := hex.DecodeString(rel.assetHashes[idx]); err == nil {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		}
	}
	// 其他源从 SHA256SUMS 侧车取摘要；取不到则降级跳过。
	if out.Verification == nil {
		if digest, ok := m.fetchChecksum(ctx, out, "SHA256SUMS"); ok {
			out.Verification = &wailsUpdater.Verification{DigestAlgo: "sha256", Digest: digest}
		}
	}
	return out, nil
}

// Download 实现 wails 框架的 updater.Provider：使用构建来源对应的更新源，
// 具体候选地址（是否走中转、是否回退源站）由各源 DownloadCandidates 决定。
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
	candidates, err := m.src.DownloadCandidates(rel, tag, file)
	if err != nil {
		return err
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
func (m *mirrorProvider) fetchChecksum(ctx context.Context, rel *wailsUpdater.Release, sidecar string) ([]byte, bool) {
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

	urls := m.src.ChecksumURLs(rel, tag, sidecar)
	if len(urls) == 0 {
		// 既无 tag 也无资产 URL，无法拼出任何校验地址，明确记录原因而非静默失败。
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
