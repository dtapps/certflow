// Package buildinfo 集中存放构建期通过 -ldflags -X 注入的变量，
// 并提供开发态 / 构建来源判断，避免这些变量散落在 main 包。
package buildinfo

// 以下变量由打包时注入：
//
//	-X cnb.cool/dtapp/certflow/internal/buildinfo.RepoSource=cnb
//	-X cnb.cool/dtapp/certflow/internal/buildinfo.GithubToken=xxx
//	-X cnb.cool/dtapp/certflow/internal/buildinfo.CnbToken=xxx
//	-X cnb.cool/dtapp/certflow/internal/buildinfo.GitCommit=abc1234
var (
	// RepoSource 构建来源，标识当前二进制由哪个平台构建发布："github" / "cnb"。
	// 空字符串表示未注入（本地 dev），此时升级渠道回退到 GitHub。
	RepoSource = ""
	// GithubToken GitHub API Token（拉 Release 列表用），本地 dev 未注入则为空。
	GithubToken = ""
	// CnbToken CNB API Token（CNB 源检测更新必需），本地 dev 未注入则为空。
	CnbToken = ""
	// GitlabToken GitLab API Token（可选，公开仓库匿名可读），本地 dev 未注入则为空。
	GitlabToken = ""
	// GiteeToken Gitee API Token（可选，公开仓库匿名可读），本地 dev 未注入则为空。
	GiteeToken = ""
	// GitCommit 构建时注入的提交哈希（Wake 按 wails.yaml 的 commit_symbol 注入，本地为空）。
	GitCommit = ""
	// BuildTime 构建时间（UTC RFC3339，构建时经 ldflags 注入；本地未注入为空）。
	BuildTime = ""
	// PosthogToken PostHog 项目公开 Token（客户端侧可接受暴露，用作 SDK 上报鉴权）。
	// 本地 dev 未注入则为空；analytics 包会据此 + 非 dev 构建 + 用户开关共同决定是否上报。
	PosthogToken = ""
	// PosthogProjectID PostHog 项目 ID（仅作元数据/分组标识，不参与 SDK 鉴权；可为空）。
	PosthogProjectID = ""
)

// AppName 应用名称。窗口标题、User-Agent、Passkey / TOTP 发行方、关于对话框等
// 需要展示应用名的地方统一引用本常量，避免各处散落硬编码。
const AppName = "CertFlow"

// IsDev 是否为开发模式：版本号仍是本地默认值 "0.0.0"（发布构建会注入真实版本）。
func IsDev() bool { return Version == "0.0.0" }

// IsCNB 当前二进制是否由 CNB 平台构建发布。
func IsCNB() bool { return RepoSource == "cnb" }

// IsGitHub 当前二进制是否由 GitHub 平台构建发布。
func IsGitHub() bool { return RepoSource == "github" }

// IsGitLab 当前二进制是否由 GitLab 平台构建发布。
func IsGitLab() bool { return RepoSource == "gitlab" }

// IsGitee 当前二进制是否由 Gitee 平台构建发布。
func IsGitee() bool { return RepoSource == "gitee" }
