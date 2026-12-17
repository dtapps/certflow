package buildinfo

import (
	"runtime"
	"runtime/debug"
)

// wailsModulePath Wails v3 模块路径，用于从构建信息中读取实际链接的版本。
const wailsModulePath = "github.com/wailsapp/wails/v3"

// vcsInfo 从 Go 自动嵌入的构建信息中读取 Git 提交与提交时间。
// 用于未通过 ldflags 注入 GitCommit / BuildTime 时的兜底（如本地直接构建）。
func vcsInfo() (revision, commitTime string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", ""
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.time":
			commitTime = setting.Value
		}
	}
	return revision, commitTime
}

// ResolvedGitCommit 返回构建提交：优先 ldflags 注入值，否则退回 VCS 信息。
func ResolvedGitCommit() string {
	if GitCommit != "" {
		return GitCommit
	}
	revision, _ := vcsInfo()
	return revision
}

// ResolvedBuildTime 返回构建时间：优先 ldflags 注入值，否则退回 VCS 提交时间。
func ResolvedBuildTime() string {
	if BuildTime != "" {
		return BuildTime
	}
	_, commitTime := vcsInfo()
	return commitTime
}

// GoVersion 返回当前 Go 运行时版本（如 go1.27.5）。
func GoVersion() string {
	return runtime.Version()
}

// WailsVersion 返回当前二进制链接的 Wails v3 模块版本。
func WailsVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, dep := range info.Deps {
		if dep.Path != wailsModulePath {
			continue
		}
		if dep.Replace != nil && dep.Replace.Version != "" {
			return dep.Replace.Version
		}
		return dep.Version
	}
	return ""
}
