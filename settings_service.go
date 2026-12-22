package main

import (
	"context"
	"fmt"

	"cnb.cool/dtapp/certflow/internal/buildinfo"
	"cnb.cool/dtapp/certflow/internal/i18n"
	"cnb.cool/dtapp/certflow/internal/logging"
	"cnb.cool/dtapp/certflow/internal/settings"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/updater"
)

// SettingsServiceWrapper 包装 settings.Service 以适配 Wails v3 服务接口
type SettingsServiceWrapper struct {
	settingsService *settings.Service
	updater         *updater.Updater
	// onLocaleChanged 在界面语言真正变化时回调，用于重建文案为静态值的托盘菜单。
	onLocaleChanged func()
}

// NewSettingsServiceWrapper 创建新的设置服务包装器
func NewSettingsServiceWrapper(settingsService *settings.Service) *SettingsServiceWrapper {
	return &SettingsServiceWrapper{settingsService: settingsService}
}

// SetLocaleChangedCallback 注册语言变化回调（main.go 注入托盘菜单重建）。
func (s *SettingsServiceWrapper) SetLocaleChangedCallback(fn func()) {
	s.onLocaleChanged = fn
}

// GetSettings 获取当前设置
func (s *SettingsServiceWrapper) GetSettings() settings.Settings {
	return s.settingsService.Get()
}

func (s *SettingsServiceWrapper) SetUpdater(u *updater.Updater) {
	s.updater = u
}

// CheckForUpdates 使用构建来源（RepoSource）对应的更新源检查版本，返回可更新版本号。
func (s *SettingsServiceWrapper) CheckForUpdates() (string, error) {
	if s.updater == nil {
		return "", fmt.Errorf("%s", i18n.T("error.app_not_initialized"))
	}
	rel, err := s.updater.Check(context.Background())
	if err != nil {
		logging.Warn("%s: %v", i18n.T("log.updater_check_failed"), err)
		return "", err
	}
	if rel == nil {
		return "", nil
	}
	return rel.Version, nil
}

// CheckAndInstallUpdates 打开内置更新窗口，检查并下载安装更新（与菜单/托盘「检查更新」一致）。
func (s *SettingsServiceWrapper) CheckAndInstallUpdates() error {
	if s.updater == nil {
		return fmt.Errorf("%s", i18n.T("error.app_not_initialized"))
	}
	if err := s.updater.CheckAndInstall(context.Background()); err != nil {
		logging.Warn("%s: %v", i18n.T("log.updater_check_failed"), err)
		return err
	}
	logging.Info("%s", i18n.T("log.updater_check_done"))
	return nil
}

// GetReleaseURL 返回当前构建来源（RepoSource）对应的发布页面地址（CNB / GitHub）。
// 检查更新失败时前端用该地址引导用户前往发布页手动下载。
func (s *SettingsServiceWrapper) GetReleaseURL() string {
	if buildinfo.IsCNB() {
		return "https://cnb.cool/dtapp/certflow/-/releases"
	}
	if buildinfo.IsGitLab() {
		return "https://gitlab.com/dtapps/certflow/-/releases"
	}
	if buildinfo.IsGitee() {
		return "https://gitee.com/dtapps/certflow/releases"
	}
	return "https://github.com/dtapps/certflow/releases"
}

// SaveSettings 保存设置
func (s *SettingsServiceWrapper) SaveSettings(input settings.Settings) error {
	// 应用日志级别变更
	if input.Log.Level != "" {
		logging.Global().SetLevel(logging.ParseLevel(input.Log.Level))
	}
	// 同步语言设置到后端 i18n；托盘菜单文案在构建时求值，实际语言真变了就重建。
	oldLocale := i18n.GetLocale()
	i18n.SetLocale(input.Language)
	localeChanged := i18n.GetLocale() != oldLocale
	if err := s.settingsService.Save(input); err != nil {
		logging.Error(i18n.T("log.settings_save_failed", "Error", err))
		return err
	}
	if localeChanged && s.onLocaleChanged != nil {
		s.onLocaleChanged()
	}
	return nil
}

// ServiceStartup 实现 Wails 服务接口
func (s *SettingsServiceWrapper) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	return nil
}

// ServiceShutdown 实现 Wails 服务接口
func (s *SettingsServiceWrapper) ServiceShutdown() error {
	return nil
}

// ServiceName 实现 Wails 服务接口
func (s *SettingsServiceWrapper) ServiceName() string {
	return "SettingsService"
}
