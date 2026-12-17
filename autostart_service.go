package main

import (
	"context"
	"errors"
	"fmt"

	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// errAutostartFallbackUnsupported 表示当前平台没有 LaunchAgent 回退机制。
var errAutostartFallbackUnsupported = errors.New("autostart fallback unsupported")

// AutostartServiceWrapper 自动启动服务包装器
type AutostartServiceWrapper struct {
	app *application.App
}

// NewAutostartServiceWrapper 创建自动启动服务
// https://v3.wails.io/features/autostart/basics/
func NewAutostartServiceWrapper() *AutostartServiceWrapper {
	return &AutostartServiceWrapper{}
}

// SetApp 设置 app 引用（用于获取应用生命周期）
func (s *AutostartServiceWrapper) SetApp(app *application.App) {
	s.app = app
}

// Enable 启用开机自启
func (s *AutostartServiceWrapper) Enable() error {
	if s.app == nil {
		return nil
	}
	err := s.app.Autostart.Enable()
	if err == nil {
		return nil
	}
	// macOS 13+ 的 .app 包默认尝试 SMAppService，未有效签名时会失败；
	// 回退到 LaunchAgent plist（不依赖代码签名）保证自启动可用。
	fallbackErr := enableAutostartFallback()
	if fallbackErr == nil {
		logging.Warn("%s", i18n.T("log.autostart_fallback_launchagent", "Error", err))
		return nil
	}
	if errors.Is(fallbackErr, errAutostartFallbackUnsupported) {
		return err
	}
	return fmt.Errorf("%w; %v", err, fallbackErr)
}

// Disable 禁用开机自启
func (s *AutostartServiceWrapper) Disable() error {
	if s.app == nil {
		return nil
	}
	wailsErr := s.app.Autostart.Disable()
	fallbackErr := disableAutostartFallback()
	if errors.Is(fallbackErr, errAutostartFallbackUnsupported) {
		return wailsErr
	}
	if fallbackErr != nil {
		if wailsErr != nil {
			return fmt.Errorf("%w; %v", wailsErr, fallbackErr)
		}
		return fallbackErr
	}
	return wailsErr
}

// IsEnabled 检查是否启用开机自启
func (s *AutostartServiceWrapper) IsEnabled() bool {
	if s.app == nil {
		return false
	}
	enabled, _ := s.app.Autostart.IsEnabled()
	return enabled || autostartFallbackEnabled()
}

// ServiceStartup 实现 Wails 服务接口
func (s *AutostartServiceWrapper) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	return nil
}

// ServiceShutdown 实现 Wails 服务接口
func (s *AutostartServiceWrapper) ServiceShutdown() error {
	return nil
}

// ServiceName 实现 Wails 服务接口
func (s *AutostartServiceWrapper) ServiceName() string {
	return "AutostartService"
}
