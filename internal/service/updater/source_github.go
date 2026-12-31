package updater

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cnb.cool/dtapp/certflow/internal/i18n"
	ghSDK "github.com/google/go-github/v94/github"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
)

// githubRepo：GitHub 上的仓库路径（dtapps/certflow）。
const githubRepo = "dtapps/certflow"

type githubSource struct {
	client *ghSDK.Client
	owner  string
	repo   string
}

func newGitHubSource(checkClient *http.Client, token string) (*githubSource, error) {
	owner, repo, ok := splitRepo(githubRepo)
	if !ok {
		return nil, fmt.Errorf("invalid GitHub repository: %s", githubRepo)
	}

	// GitHub API 走官方 SDK（go-github）。SDK 内部自建 http.Client，这里通过
	// WithTransport / WithTimeout 复用检测客户端的 Transport 与超时；鉴权头由 SDK
	// 在内部 transport 上注入，不改写原客户端。
	ghTransport := checkClient.Transport
	if ghTransport == nil {
		ghTransport = http.DefaultTransport
	}
	opts := []ghSDK.ClientOptionsFunc{
		ghSDK.WithTransport(ghTransport),
		ghSDK.WithTimeout(checkClient.Timeout),
	}
	if token := strings.TrimSpace(token); token != "" {
		opts = append(opts, ghSDK.WithAuthToken(token))
	}
	client, err := ghSDK.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &githubSource{client: client, owner: owner, repo: repo}, nil
}

func (s *githubSource) Name() string { return sourceGitHub }

func (s *githubSource) List(ctx context.Context) ([]*sourceRelease, error) {
	rels, resp, err := s.client.Repositories.ListReleases(ctx, s.owner, s.repo, &ghSDK.ListOptions{PerPage: 30})
	if err != nil {
		if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, githubAPIError(resp, err)
	}
	out := make([]*sourceRelease, 0, len(rels))
	for _, r := range rels {
		if r == nil {
			continue
		}
		out = append(out, &sourceRelease{
			ref:         r.GetTargetCommitish(),
			tag:         r.GetTagName(),
			name:        r.GetName(),
			body:        r.GetBody(),
			htmlURL:     r.GetHTMLURL(),
			draft:       r.GetDraft(),
			prerelease:  r.GetPrerelease(),
			publishedAt: releasePublishedAt(r),
			assets:      asReleaseAssetsGitHub(r.Assets),
		})
	}
	return out, nil
}

// Resolve GitHub 列表已包含完整资产，直接返回。
func (s *githubSource) Resolve(_ context.Context, _ wailsUpdater.CheckRequest, rel *sourceRelease, _ map[string]bool) (*sourceRelease, error) {
	return rel, nil
}

// CommitOnBranch 校验 Release 的目标提交是否属于 main 分支。
// GitHub 的 target_commitish 可能是分支名也可能是提交 SHA：
// 分支名只有 main / refs/heads/main 直接视为属于 main，其余必须用
// compare(<commitish>...main) 校验，ahead / identical 说明 main 领先或等于该提交，
// 即该提交属于 main 历史。
func (s *githubSource) CommitOnBranch(ctx context.Context, ref string) (bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false, nil
	}
	if ref == updaterBranch || ref == "refs/heads/"+updaterBranch {
		return true, nil
	}
	if !isCommitSHA(ref) {
		return false, nil
	}
	cmp, resp, err := s.client.Repositories.CompareCommits(ctx, s.owner, s.repo, ref, updaterBranch, nil)
	if err != nil {
		if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, githubAPIError(resp, err)
	}
	if cmp == nil {
		return false, nil
	}
	status := cmp.GetStatus()
	if status == "ahead" || status == "identical" {
		return true, nil
	}
	if mb := cmp.GetMergeBaseCommit(); mb != nil && strings.EqualFold(mb.GetSHA(), ref) {
		return true, nil
	}
	return false, nil
}

// DownloadCandidates GitHub：优先模板地址，再回退 metadata 里的资产地址；
// 中转失败后回退源站直链。
func (s *githubSource) DownloadCandidates(rel *wailsUpdater.Release, tag, file string) ([]downloadCandidate, error) {
	u, _ := rel.Metadata["github.asset.url"].(string)
	if u == "" && tag != "" && file != "" {
		u = fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", s.owner, s.repo, tag, file)
	}
	if u == "" {
		return nil, nil
	}
	parsed, ok := parseHTTPURL(u)
	if !ok || !strings.EqualFold(parsed.Host, "github.com") {
		return nil, nil
	}
	return []downloadCandidate{
		{source: "dl-stats(github)", url: dlStatsProxy + u},
		{source: sourceGitHub, url: u},
	}, nil
}

// ChecksumURLs GitHub：资产 URL 所在目录替换成 SHA256SUMS，或标准仓库地址。
func (s *githubSource) ChecksumURLs(rel *wailsUpdater.Release, tag, sidecar string) []string {
	var urls []string
	if ghURL, _ := rel.Metadata["github.asset.url"].(string); ghURL != "" {
		if idx := strings.LastIndex(ghURL, "/"); idx >= 0 {
			urls = append(urls, ghURL[:idx+1]+sidecar)
		}
	}
	if tag != "" {
		urls = append(urls, fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/%s", s.owner, s.repo, tag, sidecar))
	}
	return urls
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
