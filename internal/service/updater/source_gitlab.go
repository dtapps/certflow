package updater

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cnb.cool/dtapp/certflow/internal/i18n"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"golang.org/x/mod/semver"
)

const (
	// gitlabRepo：GitLab 上的仓库路径（dtapps/certflow）。
	gitlabRepo = "dtapps/certflow"
	gitlabBase = "https://gitlab.com/"

	// gitlabChecksumURLMetadataKey：Release 中 SHA256SUMS 链接地址的元数据 key。
	gitlabChecksumURLMetadataKey = "gitlab.checksum.url"
)

type gitlabSource struct {
	client *gitlab.Client
}

func newGitLabSource(checkClient *http.Client, token string) (*gitlabSource, error) {
	// GitLab API 走官方 SDK（go-gitlab），Token 可为空（公开仓库匿名可读）。
	gitlabHTTP := *checkClient
	client, err := gitlab.NewClient(strings.TrimSpace(token), gitlab.WithHTTPClient(&gitlabHTTP))
	if err != nil {
		return nil, err
	}
	return &gitlabSource{client: client}, nil
}

func (s *gitlabSource) Name() string { return sourceGitLab }

func (s *gitlabSource) List(ctx context.Context) ([]*sourceRelease, error) {
	rels, resp, err := s.client.Releases.ListReleases(gitlabRepo, &gitlab.ListReleasesOptions{
		ListOptions: gitlab.ListOptions{Page: 1, PerPage: 20},
	}, gitlab.WithContext(ctx))
	if err != nil {
		if gitlabStatus(resp) == http.StatusNotFound {
			return nil, nil
		}
		return nil, gitlabAPIError(resp, err)
	}
	out := make([]*sourceRelease, 0, len(rels))
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		out = append(out, asGitLabRelease(rel))
	}
	return out, nil
}

// Resolve GitLab 列表已包含完整资产链接，直接返回。
func (s *gitlabSource) Resolve(_ context.Context, _ wailsUpdater.CheckRequest, rel *sourceRelease, _ map[string]bool) (*sourceRelease, error) {
	return rel, nil
}

// CommitOnBranch 校验 Release 的 tag 是否属于 main 分支。
// 使用 compare(from=main, to=tag)：返回的 commits 是 tag 相对 main 独有的提交，
// 为空说明该 tag 已被 main 包含（或是 main 本身）。
func (s *gitlabSource) CommitOnBranch(ctx context.Context, ref string) (bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false, nil
	}
	if ref == updaterBranch {
		return true, nil
	}
	from := updaterBranch
	to := ref
	cmp, resp, err := s.client.Repositories.Compare(gitlabRepo, &gitlab.CompareOptions{From: &from, To: &to}, gitlab.WithContext(ctx))
	if err != nil {
		if gitlabStatus(resp) == http.StatusNotFound {
			return false, nil
		}
		return false, gitlabAPIError(resp, err)
	}
	if cmp == nil || cmp.CompareTimeout {
		return false, nil
	}
	return cmp.CompareSameRef || len(cmp.Commits) == 0, nil
}

// DownloadCandidates GitLab：只走 dl-stats 中转，不直连源站。
func (s *gitlabSource) DownloadCandidates(rel *wailsUpdater.Release, tag, file string) ([]downloadCandidate, error) {
	u, _ := rel.Metadata["github.asset.url"].(string)
	if u == "" && tag != "" && file != "" {
		u = gitlabBase + gitlabRepo + "/-/releases/" + tag + "/downloads/" + file
	}
	if u == "" {
		return nil, nil
	}
	if _, ok := parseHTTPURL(u); !ok {
		return nil, nil
	}
	return []downloadCandidate{
		{source: "dl-stats(gitlab)", url: dlStatsProxy + u},
	}, nil
}

// ChecksumURLs GitLab：优先 Release 中的 SHA256SUMS 链接，否则按模板拼接。
func (s *gitlabSource) ChecksumURLs(rel *wailsUpdater.Release, tag, sidecar string) []string {
	var urls []string
	if u, _ := rel.Metadata[gitlabChecksumURLMetadataKey].(string); u != "" {
		urls = append(urls, u)
	}
	if tag != "" {
		derived := gitlabBase + gitlabRepo + "/-/releases/" + tag + "/downloads/" + sidecar
		if len(urls) == 0 || urls[0] != derived {
			urls = append(urls, derived)
		}
	}
	return urls
}

// gitlabStatus 提取 GitLab SDK 响应状态码。
func gitlabStatus(resp *gitlab.Response) int {
	if resp != nil && resp.Response != nil {
		return resp.StatusCode
	}
	return 0
}

// gitlabAPIError 将 GitLab API 失败映射成统一错误：401/403 鉴权失败、0 网络不可达、其他带状态与响应。
func gitlabAPIError(resp *gitlab.Response, err error) error {
	status := gitlabStatus(resp)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s", i18n.T("log.updater_gitlab_unauthorized", "Status", status, "Body", err.Error()))
	case 0:
		return fmt.Errorf("%s", i18n.T("log.updater_gitlab_api_unreachable", "Error", err))
	default:
		return fmt.Errorf("%s", i18n.T("log.updater_gitlab_api_error", "Status", status, "Body", err.Error()))
	}
}

// asGitLabRelease 将 go-gitlab Release 转为统一候选模型。
func asGitLabRelease(rel *gitlab.Release) *sourceRelease {
	assets, checksumURL := asReleaseAssetsGitLab(rel)
	extraMeta := map[string]any{}
	if checksumURL != "" {
		extraMeta[gitlabChecksumURLMetadataKey] = checksumURL
	}
	tag := rel.TagName
	return &sourceRelease{
		ref:         tag,
		tag:         tag,
		name:        rel.Name,
		body:        rel.Description,
		htmlURL:     gitlabBase + gitlabRepo + "/-/releases/" + tag,
		draft:       rel.UpcomingRelease,
		prerelease:  semver.Prerelease(canonicalSemver(tag)) != "",
		publishedAt: gitlabReleasePublishedAt(rel),
		assets:      assets,
		extraMeta:   extraMeta,
	}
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
