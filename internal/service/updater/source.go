package updater

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

const (
	sourceGitHub = "github"
	sourceCNB    = "cnb"
	sourceGitLab = "gitlab"
	sourceGitee  = "gitee"
)

const (
	// dlStatsProxy：下载中转前缀（自建 dl-stats 服务），所有更新源统一使用。
	// 规则：原始下载链接原样拼接其后（中间一个斜杠），GET 会被计数并跳转源站；
	// HEAD 与直接访问源站不计数。
	dlStatsProxy = "https://dl-stats.dtapp.net/"

	updateSourceMetadataKey = "certflow.update.source"

	// updaterBranch 只接受以 main 分支为发布目标的 Release。
	// GitHub target_commitish 可能是分支名也可能是提交 SHA，CNB tag_commitish 始终是 SHA，
	// GitLab / Gitee 用 tag 作为分支校验引用，因此统一通过 compare 接口校验。
	updaterBranch = "main"
)

// releaseSource 是各更新源的统一接口。公共层只负责过滤、排序、资产匹配、
// 下载重试与校验解析；源之间的差异（API、资产结构、下载策略）都在各自实现里。
type releaseSource interface {
	Name() string

	// List 拉取原始发布列表并转换成统一候选模型。
	List(ctx context.Context) ([]*sourceRelease, error)

	// Resolve 选中候选后补齐详情（CNB 详情接口、Gitee 附件接口等）。
	// 返回 nil 表示该发布已失效（不存在、非更高版本、不属于 main）。
	Resolve(ctx context.Context, req wailsUpdater.CheckRequest, rel *sourceRelease, cache map[string]bool) (*sourceRelease, error)

	// CommitOnBranch 校验 ref 是否属于 main 分支。
	CommitOnBranch(ctx context.Context, ref string) (bool, error)

	// DownloadCandidates 返回下载候选地址（含 dl-stats 中转）。
	DownloadCandidates(rel *wailsUpdater.Release, tag, file string) ([]downloadCandidate, error)

	// ChecksumURLs 返回 SHA256SUMS 等校验文件的候选地址。
	ChecksumURLs(rel *wailsUpdater.Release, tag, sidecar string) []string
}

// sourceRelease 是各更新源归一化后的候选模型。
type sourceRelease struct {
	id          int32
	ref         string // 分支校验引用：GitHub/CNB 是 commitish，GitLab/Gitee 是 tag
	tag         string
	name        string
	body        string
	htmlURL     string
	draft       bool
	prerelease  bool
	publishedAt time.Time
	assets      []wailsGithub.ReleaseAsset
	assetHashes []string
	extraMeta   map[string]any
}

// downloadCandidate 是一个下载候选（中转或源站直链）。
type downloadCandidate struct {
	source string
	url    string
}

// commitSHAPattern 匹配合法的 commit SHA（短 SHA 也接受）。
var commitSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

func isCommitSHA(ref string) bool {
	return commitSHAPattern.MatchString(ref)
}

// parseHTTPURL 校验并解析 http/https 地址。
func parseHTTPURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, false
	}
	return u, true
}

// commitOnBranchCached 在同一次检测内缓存分支校验结果，避免为同一提交重复请求。
func commitOnBranchCached(ctx context.Context, src releaseSource, ref string, cache map[string]bool) (bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false, nil
	}
	if cache == nil {
		cache = make(map[string]bool)
	}
	if ok, exists := cache[ref]; exists {
		return ok, nil
	}
	ok, err := src.CommitOnBranch(ctx, ref)
	if err != nil {
		return false, err
	}
	cache[ref] = ok
	return ok, nil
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

// buildURL 将模板中的占位符替换为实际值。
func buildURL(tpl, tag, file string) string {
	if tag == "" || file == "" {
		return ""
	}
	u := strings.ReplaceAll(tpl, "{tag}", tag)
	u = strings.ReplaceAll(u, "{file}", file)
	return u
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

func ftypeOfLocal(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return strings.ToLower(name[i+1:])
	}
	return ""
}
