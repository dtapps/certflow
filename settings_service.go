package main

import (
	"context"
	"fmt"
	"strings"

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
}

// NewSettingsServiceWrapper 创建新的设置服务包装器
func NewSettingsServiceWrapper(settingsService *settings.Service) *SettingsServiceWrapper {
	return &SettingsServiceWrapper{settingsService: settingsService}
}

// GetSettings 获取当前设置
func (s *SettingsServiceWrapper) GetSettings() settings.Settings {
	return s.settingsService.Get()
}

func (s *SettingsServiceWrapper) SetUpdater(u *updater.Updater) {
	s.updater = u
}

// IsCNBTokenConfigured 返回当前构建是否注入了 CNB Token，不向前端暴露 Token 内容。
func (s *SettingsServiceWrapper) IsCNBTokenConfigured() bool {
	return strings.TrimSpace(cnbToken) != ""
}

// CheckForUpdates 使用当前设置中的更新源检查版本，返回可更新版本号。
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

// SaveSettings 保存设置
func (s *SettingsServiceWrapper) SaveSettings(input settings.Settings) error {
	if input.UpdateSource != "cnb" {
		input.UpdateSource = "github"
	}
	if input.UpdateSource == "cnb" && strings.TrimSpace(cnbToken) == "" {
		return fmt.Errorf("%s", i18n.T("error.updater_cnb_token_required"))
	}
	// 应用日志级别变更
	if input.Log.Level != "" {
		logging.Global().SetLevel(logging.ParseLevel(input.Log.Level))
	}
	// 同步语言设置到后端 i18n
	i18n.SetLocale(input.Language)
	if err := s.settingsService.Save(input); err != nil {
		logging.Error(i18n.T("log.settings_save_failed", "Error", err))
		return err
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
