package updater

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cnb.cool/cnb/sdk/go-cnb/cnb"
	"cnb.cool/cnb/sdk/go-cnb/cnb/types/api"
	"cnb.cool/dtapp/certflow/internal/i18n"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	"golang.org/x/mod/semver"
)

const (
	// cnbDownloadTpl：CNB 的 release 资源下载地址模板（仓库 dtapp/certflow）。
	// 占位符：{tag} {file}
	cnbDownloadTpl = "https://cnb.cool/dtapp/certflow/-/releases/download/{tag}/{file}"

	// cnbRepo：CNB 上的仓库路径（SDK 接口以 repo 参数传入）。
	cnbRepo = "dtapp/certflow"
)

type cnbSource struct {
	client *cnb.Client
	token  string
}

func newCNBSource(checkClient *http.Client, token string) *cnbSource {
	// CNB API 走官方 SDK（go-cnb），未注入 Token 时保持匿名客户端，由 List 提前拦截。
	cnbHTTP := *checkClient
	client := cnb.NewClient(&cnbHTTP)
	token = strings.TrimSpace(token)
	if token != "" {
		client = client.WithAuthToken(token)
	}
	return &cnbSource{client: client, token: token}
}

func (s *cnbSource) Name() string { return sourceCNB }

func (s *cnbSource) List(ctx context.Context) ([]*sourceRelease, error) {
	if s.token == "" {
		return nil, fmt.Errorf("%s", i18n.T("error.updater_cnb_token_required"))
	}
	rels, resp, err := s.client.Releases.ListReleases(ctx, cnbRepo, &cnb.ListReleasesOptions{Page: 1, PageSize: 20})
	if err != nil {
		if cnbStatus(resp) == http.StatusNotFound {
			return nil, nil
		}
		return nil, cnbAPIError(resp, err)
	}
	out := make([]*sourceRelease, 0, len(rels))
	for _, rel := range rels {
		if rel == nil {
			continue
		}
		out = append(out, asCNBRelease(rel))
	}
	return out, nil
}

// Resolve CNB 列表不包含资产与 hash，选中后调详情接口补齐，
// 并再次确认版本仍高于当前版本、提交仍属于 main 分支。
func (s *cnbSource) Resolve(ctx context.Context, req wailsUpdater.CheckRequest, rel *sourceRelease, cache map[string]bool) (*sourceRelease, error) {
	if rel == nil {
		return nil, nil
	}
	detail, resp, err := s.client.Releases.GetReleaseByTag(ctx, cnbRepo, rel.tag)
	if err != nil {
		if cnbStatus(resp) == http.StatusNotFound {
			return nil, nil
		}
		return nil, cnbAPIError(resp, err)
	}
	if detail == nil {
		return nil, nil
	}
	out := asCNBRelease(detail)
	tag := canonicalSemver(out.tag)
	if !semver.IsValid(tag) || semver.Compare(tag, canonicalSemver(req.CurrentVersion)) <= 0 {
		return nil, nil
	}
	ok, err := commitOnBranchCached(ctx, s, out.ref, cache)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return out, nil
}

// CommitOnBranch 校验 Release 的目标提交是否属于 main 分支。
// CNB 的 tag_commitish 始终是提交 SHA，不能直接与分支名比较，需用
// compare(main...<sha>) 校验该提交是否已被 main 包含：head 相对 main 没有独有提交
// （TotalCommits == 0）且 merge base 即 head 本身。
func (s *cnbSource) CommitOnBranch(ctx context.Context, ref string) (bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false, nil
	}
	if ref == updaterBranch {
		return true, nil
	}
	cmp, resp, err := s.client.Git.GetCompareCommits(ctx, cnbRepo, updaterBranch+"..."+ref)
	if err != nil {
		if cnbStatus(resp) == http.StatusNotFound {
			return false, nil
		}
		return false, cnbAPIError(resp, err)
	}
	if cmp == nil || cmp.TotalCommits != 0 {
		return false, nil
	}
	if cmp.HeadCommit != nil && cmp.MergeBaseCommit != nil {
		return strings.EqualFold(cmp.HeadCommit.Sha, cmp.MergeBaseCommit.Sha), nil
	}
	return true, nil
}

// DownloadCandidates CNB：按模板拼接地址，先走中转，失败回退源站直链。
func (s *cnbSource) DownloadCandidates(_ *wailsUpdater.Release, tag, file string) ([]downloadCandidate, error) {
	u := buildURL(cnbDownloadTpl, tag, file)
	if u == "" {
		return nil, nil
	}
	return []downloadCandidate{
		{source: "dl-stats(cnb)", url: dlStatsProxy + u},
		{source: sourceCNB, url: u},
	}, nil
}

// ChecksumURLs CNB：按模板拼接 SHA256SUMS 地址。
func (s *cnbSource) ChecksumURLs(_ *wailsUpdater.Release, tag, sidecar string) []string {
	u := buildURL(cnbDownloadTpl, tag, sidecar)
	if u == "" {
		return nil
	}
	return []string{u}
}

// cnbStatus 提取 CNB SDK 响应状态码。
func cnbStatus(resp *cnb.Response) int {
	if resp != nil && resp.Response != nil {
		return resp.StatusCode
	}
	return 0
}

// cnbAPIError 将 CNB API 失败映射成统一错误：401 鉴权失败、0 网络不可达、其他带状态与响应。
func cnbAPIError(resp *cnb.Response, err error) error {
	status := cnbStatus(resp)
	switch status {
	case http.StatusUnauthorized:
		// SDK 的错误串含请求方法/URL/httpcode/errcode/errmsg/traceid，压成一行便于在提示里阅读。
		detail := strings.Join(strings.Fields(err.Error()), " ")
		return fmt.Errorf("%s", i18n.T("error.updater_cnb_unauthorized", "Status", status, "Body", detail))
	case 0:
		return fmt.Errorf("%s", i18n.T("log.updater_cnb_api_unreachable", "Error", err))
	default:
		return fmt.Errorf("%s", i18n.T("log.updater_cnb_api_error", "Status", status, "Body", err.Error()))
	}
}

// asCNBRelease 将 go-cnb SDK 的 Release 转为统一候选模型（含时间与资产字段归一化）。
func asCNBRelease(rel *api.Release) *sourceRelease {
	if rel == nil {
		return nil
	}
	assets := make([]wailsGithub.ReleaseAsset, 0, len(rel.Assets))
	hashes := make([]string, 0, len(rel.Assets))
	for _, a := range rel.Assets {
		if a == nil {
			continue
		}
		downloadURL := a.BrowserDownloadUrl
		if downloadURL == "" {
			downloadURL = a.BrowerDownloadUrl
		}
		assets = append(assets, wailsGithub.ReleaseAsset{
			Name:        a.Name,
			ContentType: a.ContentType,
			Size:        int64(a.Size),
			URL:         downloadURL,
		})
		hashes = append(hashes, a.HashValue)
	}
	return &sourceRelease{
		ref:         rel.TagCommitish,
		tag:         rel.TagName,
		name:        rel.Name,
		body:        rel.Body,
		htmlURL:     "https://cnb.cool/" + cnbRepo + "/-/releases/tag/" + rel.TagName,
		draft:       rel.Draft,
		prerelease:  rel.Prerelease,
		publishedAt: parseCNBTime(rel.PublishedAt),
		assets:      assets,
		assetHashes: hashes,
	}
}

// parseCNBTime 解析 CNB 返回的时间字符串（RFC3339），失败返回零值。
func parseCNBTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}
