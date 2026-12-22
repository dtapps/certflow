package updater

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"cnb.cool/dtapp/certflow/internal/i18n"
	giteeadapter "gitee.com/sdk/golang-sdk-v5/adapter"
	giteeClient "gitee.com/sdk/golang-sdk-v5/client"
	giteeRepositories "gitee.com/sdk/golang-sdk-v5/client/repositories"
	"github.com/go-openapi/runtime"
	wailsUpdater "github.com/wailsapp/wails/v3/pkg/updater"
	wailsGithub "github.com/wailsapp/wails/v3/pkg/updater/providers/github"
	"golang.org/x/mod/semver"
)

const (
	// giteeOwner / giteeRepo：Gitee 上的仓库路径（dtapps/certflow）。
	giteeOwner = "dtapps"
	giteeRepo  = "certflow"
	giteeBase  = "https://gitee.com/"

	// giteeChecksumURLMetadataKey：Release 中 SHA256SUMS 附件地址的元数据 key。
	giteeChecksumURLMetadataKey = "gitee.checksum.url"
)

type giteeSource struct {
	client      *giteeClient.Gitee
	checkClient *http.Client
	token       string
}

func newGiteeSource(checkClient *http.Client, token string) *giteeSource {
	return &giteeSource{
		client:      giteeClient.NewHTTPClient(nil),
		checkClient: checkClient,
		token:       strings.TrimSpace(token),
	}
}

func (s *giteeSource) Name() string { return sourceGitee }

// giteeRelease 是 Gitee Release 列表的自定义解码结构。
// SDK 生成的 models.Release 将 assets 定义为 []string，与实际返回的对象数组不符，
// 因此列表只解码元数据，附件在 Resolve 阶段通过 attach_files 接口补齐。
type giteeRelease struct {
	ID         int32     `json:"id"`
	TagName    string    `json:"tag_name"`
	Prerelease bool      `json:"prerelease"`
	Name       string    `json:"name"`
	Body       string    `json:"body"`
	CreatedAt  time.Time `json:"created_at"`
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

func (s *giteeSource) List(ctx context.Context) ([]*sourceRelease, error) {
	page := int32(1)
	perPage := int32(20)
	direction := "desc"
	params := giteeRepositories.NewGetReleasesParamsWithContext(ctx)
	params.Owner = giteeOwner
	params.Repo = giteeRepo
	params.Page = &page
	params.PerPage = &perPage
	params.Direction = &direction
	params.HTTPClient = s.checkClient
	if s.token != "" {
		params.AccessToken = &s.token
	}
	op := &runtime.ClientOperation{
		ID:                 "getReleases",
		Method:             http.MethodGet,
		PathPattern:        "/v5/repos/{owner}/{repo}/releases",
		ProducesMediaTypes: []string{"application/json"},
		ConsumesMediaTypes: []string{"application/json"},
		Schemes:            []string{"https"},
		Params:             params,
		Reader:             giteeReleaseListReader{},
		Client:             s.checkClient,
	}
	var res any
	var err error
	if transport, ok := s.client.Transport.(runtime.ContextualTransport); ok {
		res, err = transport.SubmitContext(ctx, op)
	} else {
		res, err = s.client.Transport.Submit(op)
	}
	if err != nil {
		if giteeadapter.GetErrorCode(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, giteeAPIError(err)
	}
	rels, _ := res.([]giteeRelease)
	out := make([]*sourceRelease, 0, len(rels))
	for _, r := range rels {
		out = append(out, asGiteeRelease(r))
	}
	return out, nil
}

// Resolve Gitee 选中后调附件接口补齐资产列表，并记录 SHA256SUMS 附件地址。
func (s *giteeSource) Resolve(ctx context.Context, _ wailsUpdater.CheckRequest, rel *sourceRelease, cache map[string]bool) (*sourceRelease, error) {
	if rel == nil {
		return nil, nil
	}
	ok, err := commitOnBranchCached(ctx, s, rel.ref, cache)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if rel.id == 0 {
		return rel, nil
	}

	page := int32(1)
	perPage := int32(100)
	params := giteeRepositories.NewGetReleasesReleaseIDAttachFilesParamsWithContext(ctx)
	params.Owner = giteeOwner
	params.Repo = giteeRepo
	params.ReleaseID = rel.id
	params.Page = &page
	params.PerPage = &perPage
	params.HTTPClient = s.checkClient
	if s.token != "" {
		params.AccessToken = &s.token
	}
	res, err := s.client.Repositories.GetReleasesReleaseIDAttachFiles(params)
	if err != nil {
		if giteeadapter.GetErrorCode(err) == http.StatusNotFound {
			return nil, nil
		}
		return nil, giteeAPIError(err)
	}
	if res == nil {
		return nil, nil
	}

	assets := make([]wailsGithub.ReleaseAsset, 0, len(res.Payload))
	checksumURL := ""
	for _, a := range res.Payload {
		if a == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a.Name), "SHA256SUMS") && checksumURL == "" {
			checksumURL = a.BrowserDownloadURL
		}
		assets = append(assets, wailsGithub.ReleaseAsset{
			Name: a.Name,
			Size: int64(a.Size),
			URL:  a.BrowserDownloadURL,
		})
	}
	out := *rel
	out.assets = assets
	if checksumURL != "" {
		if out.extraMeta == nil {
			out.extraMeta = make(map[string]any)
		}
		out.extraMeta[giteeChecksumURLMetadataKey] = checksumURL
	}
	return &out, nil
}

// CommitOnBranch 校验 Release 的 tag 是否属于 main 分支。
// 使用 compare(base=main, head=tag)：返回的 commits 为空说明该 tag 已被 main 包含。
func (s *giteeSource) CommitOnBranch(ctx context.Context, ref string) (bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false, nil
	}
	if ref == updaterBranch {
		return true, nil
	}
	params := giteeRepositories.NewGetCompareBaseHeadParamsWithContext(ctx)
	params.Owner = giteeOwner
	params.Repo = giteeRepo
	params.Base = updaterBranch
	params.Head = ref
	params.HTTPClient = s.checkClient
	if s.token != "" {
		params.AccessToken = &s.token
	}
	res, err := s.client.Repositories.GetCompareBaseHead(params)
	if err != nil {
		if giteeadapter.GetErrorCode(err) == http.StatusNotFound {
			return false, nil
		}
		return false, giteeAPIError(err)
	}
	if res == nil || res.Payload == nil {
		return false, nil
	}
	return len(res.Payload.Commits) == 0, nil
}

// DownloadCandidates Gitee：只走 dl-stats 中转，不直连源站。
func (s *giteeSource) DownloadCandidates(rel *wailsUpdater.Release, tag, file string) ([]downloadCandidate, error) {
	u, _ := rel.Metadata["github.asset.url"].(string)
	if u == "" && tag != "" && file != "" {
		u = giteeBase + giteeOwner + "/" + giteeRepo + "/releases/download/" + tag + "/" + file
	}
	if u == "" {
		return nil, nil
	}
	if _, ok := parseHTTPURL(u); !ok {
		return nil, nil
	}
	return []downloadCandidate{
		{source: "dl-stats(gitee)", url: dlStatsProxy + u},
	}, nil
}

// ChecksumURLs Gitee：优先 SHA256SUMS 附件地址，否则按模板拼接。
func (s *giteeSource) ChecksumURLs(rel *wailsUpdater.Release, tag, sidecar string) []string {
	var urls []string
	if u, _ := rel.Metadata[giteeChecksumURLMetadataKey].(string); u != "" {
		urls = append(urls, u)
	}
	if tag != "" {
		derived := giteeBase + giteeOwner + "/" + giteeRepo + "/releases/download/" + tag + "/" + sidecar
		if len(urls) == 0 || urls[0] != derived {
			urls = append(urls, derived)
		}
	}
	return urls
}

// giteeAPIError 将 Gitee API 失败映射成统一错误：401/403 鉴权失败、0 网络不可达、其他带状态与响应。
func giteeAPIError(err error) error {
	code := giteeadapter.GetErrorCode(err)
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s", i18n.T("log.updater_gitee_unauthorized", "Status", code, "Body", err.Error()))
	case 0:
		return fmt.Errorf("%s", i18n.T("log.updater_gitee_api_unreachable", "Error", err))
	default:
		return fmt.Errorf("%s", i18n.T("log.updater_gitee_api_error", "Status", code, "Body", err.Error()))
	}
}

// asGiteeRelease 将 Gitee Release 列表项转为统一候选模型。
func asGiteeRelease(r giteeRelease) *sourceRelease {
	tag := r.TagName
	return &sourceRelease{
		id:          r.ID,
		ref:         tag,
		tag:         tag,
		name:        r.Name,
		body:        r.Body,
		htmlURL:     giteeBase + giteeOwner + "/" + giteeRepo + "/releases/tag/" + tag,
		prerelease:  r.Prerelease || semver.Prerelease(canonicalSemver(tag)) != "",
		publishedAt: r.CreatedAt,
	}
}
