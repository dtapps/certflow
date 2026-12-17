package main

import (
	"context"
	"fmt"
	"runtime"

	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	"cnb.cool/dtapp/certflow/internal/useragent"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// BuildInfo 应用构建与运行时信息（设置页「关于」展示用）。
type BuildInfo struct {
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	GitCommit    string `json:"git_commit"`
	BuildTime    string `json:"build_time"`
	GoVersion    string `json:"go_version"`
	WailsVersion string `json:"wails_version"`
}

// SystemServiceWrapper 提供系统信息（主题等）
type SystemServiceWrapper struct {
	app        *application.App
	mainWindow application.Window
	// envInfo 缓存环境信息（运行期极少变化），避免每次 RPC 重算 EnvironmentInfo。
	envInfo *application.EnvironmentInfo
}

// NewSystemServiceWrapper 创建系统服务
func NewSystemServiceWrapper() *SystemServiceWrapper {
	return &SystemServiceWrapper{}
}

// SetApp 设置 app 引用（用于获取应用生命周期）
func (s *SystemServiceWrapper) SetApp(app *application.App) {
	s.app = app
}

// setMainWindow 设置主窗口引用（内部初始化用，不暴露给前端 RPC）
func (s *SystemServiceWrapper) setMainWindow(w application.Window) {
	s.mainWindow = w
}

// IsDarkMode 检测系统是否深色模式
func (s *SystemServiceWrapper) IsDarkMode() bool {
	if s.app == nil {
		return false
	}
	return s.app.Env.IsDarkMode()
}

// GetEnvironmentInfo 获取系统环境信息（OS/Arch/Debug/OSInfo/PlatformInfo）。
// 按 Wails v3 官方最佳实践缓存到 envInfo：首次调用 app.Env.Info() 并缓存，
// 之后直接返回，因为环境信息在运行时极少发生变化（避免每次 RPC 都重算）。
// 若 app 尚未初始化则返回零值。
func (s *SystemServiceWrapper) GetEnvironmentInfo() application.EnvironmentInfo {
	if s.envInfo == nil {
		if s.app == nil {
			return application.EnvironmentInfo{}
		}
		info := s.app.Env.Info()
		s.envInfo = &info
	}
	return *s.envInfo
}

// GetVersion 获取应用版本号
func (s *SystemServiceWrapper) GetVersion() string {
	return buildinfo.Version
}

// GetBuildInfo 获取运行平台、构建与运行时版本信息。
func (s *SystemServiceWrapper) GetBuildInfo() BuildInfo {
	return BuildInfo{
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		GitCommit:    buildinfo.ResolvedGitCommit(),
		BuildTime:    buildinfo.ResolvedBuildTime(),
		GoVersion:    buildinfo.GoVersion(),
		WailsVersion: buildinfo.WailsVersion(),
	}
}

// SetUserAgent 设置全局 User-Agent（前端启动时传入 WebView 的 navigator.userAgent）。
// 写入 internal/useragent 全局状态，所有经全局 transport（httplog 包裹）发出的
// HTTP 请求在未显式设置 UA 时自动带上；monitor 检查请求也从该全局状态读取。
func (s *SystemServiceWrapper) SetUserAgent(ua string) {
	logging.Info(i18n.T("log.system.set_user_agent", "UA", ua))
	useragent.Set(ua)
}

// ReportFrontendError 接收前端运行时的错误并写入独立的 frontend.log（logging 包，
// 等价于 slog，不混入 certflow.log）。用于在生产版本中定位前端问题：开发版可通过
// 浏览器控制台查看报错，但发布版 esbuild 会 drop 掉 console，错误被静默吞噬，
// 故由前端统一拦截后上报到后端落盘。
// 参数：
//   - level：错误级别（error/warn/info），直接进对应级别日志。
//   - message：错误描述。
//   - stack：错误堆栈或上下文（可为空）。
//   - url：触发错误的页面/路由（可为空）。
func (s *SystemServiceWrapper) ReportFrontendError(level, message, stack, url string) {
	if level == "" {
		level = "error"
	}
	// 限制单条长度，避免超长堆栈撑爆日志行（保留尾部最有价值的部分）。
	const maxLen = 4000
	if len(stack) > maxLen {
		stack = stack[len(stack)-maxLen:]
	}
	if len(message) > maxLen {
		message = message[:maxLen]
	}
	loc := url
	if loc == "" {
		loc = "frontend"
	}
	fl := logging.Frontend()
	switch level {
	case "warn":
		fl.Warn("[%s] %s | stack: %s", loc, message, stack)
	case "info":
		fl.Info("[%s] %s | stack: %s", loc, message, stack)
	case "debug":
		fl.Debug("[%s] %s | stack: %s", loc, message, stack)
	default:
		fl.Error("[%s] %s | stack: %s", loc, message, stack)
	}
}

// Quit 退出应用。Wails v3（beta.3）未提供内建重启 API（无 Restart/Relaunch），
// 数据导入等场景需要重启才能生效，但自写「先起新进程再退出」在 SingleInstance
// 锁释放时序上存在跨平台风险。故采用更稳妥的「退出应用」方式：导入成功后提示
// 用户，由用户手动重新打开应用（重新打开即触发 db.Init 读入导入数据）。
func (s *SystemServiceWrapper) Quit() error {
	if s.app == nil {
		return fmt.Errorf("%s", i18n.T("error.app_not_initialized"))
	}
	s.app.Quit()
	return nil
}

// SetWindowAppearance 设置主窗口系统标题栏外观，使其跟随应用明暗主题。
// isAuto 为 true 表示当前为跟随系统主题模式，此时不固定标题栏外观，交由系统自动切换。
func (s *SystemServiceWrapper) SetWindowAppearance(isDark bool, isAuto bool) {
	logging.Debug("%s: isDark=%v isAuto=%v", i18n.T("log.set_window_appearance"), isDark, isAuto)
	appDarkMode.Store(isDark)
	appThemeAuto.Store(isAuto)
	if s.mainWindow == nil {
		logging.Warn("%s", i18n.T("log.main_window_nil"))
		return
	}
	applyWindowAppearance(s.mainWindow.NativeWindow())
}

// ShowMessage 显示原生对话框（前端调用）
func (s *SystemServiceWrapper) ShowMessage(title, message, msgType string) {
	if s.app == nil {
		return
	}
	switch msgType {
	case "warning":
		s.app.Dialog.Warning().SetTitle(title).SetMessage(message).Show()
	case "error":
		s.app.Dialog.Error().SetTitle(title).SetMessage(message).Show()
	default:
		s.app.Dialog.Info().SetTitle(title).SetMessage(message).Show()
	}
}

// ServiceStartup 实现 Wails 服务接口
func (s *SystemServiceWrapper) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	return nil
}

// ServiceShutdown 实现 Wails 服务接口
func (s *SystemServiceWrapper) ServiceShutdown() error {
	return nil
}

// ServiceName 实现 Wails 服务接口
func (s *SystemServiceWrapper) ServiceName() string {
	return "SystemService"
}
