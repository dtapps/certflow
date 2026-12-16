package main

import (
	"context"
	"fmt"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// WindowServiceWrapper 窗口管理服务
type WindowServiceWrapper struct {
	app        *application.App
	mainWindow application.Window
}

// WindowSize 窗口尺寸
type WindowSize struct {
	Width  int `json:"width"`  // 窗口宽度（像素）
	Height int `json:"height"` // 窗口高度（像素）
}

// NewWindowServiceWrapper 创建系统窗口服务
// https://v3.wails.io/features/windows/basics/
func NewWindowServiceWrapper() *WindowServiceWrapper {
	return &WindowServiceWrapper{}
}

// SetApp 设置 app 引用（用于获取应用生命周期）
func (s *WindowServiceWrapper) SetApp(app *application.App) {
	s.app = app
}

// setMainWindow 设置主窗口引用（内部初始化用，不暴露给前端 RPC）
func (s *WindowServiceWrapper) setMainWindow(w application.Window) {
	s.mainWindow = w
}

// GetWindowSize 获取主窗口当前尺寸
// https://v3.wails.io/zh-cn/reference/window/#size
func (s *WindowServiceWrapper) GetWindowSize() WindowSize {
	if s.mainWindow == nil {
		return WindowSize{Width: 1280, Height: 800}
	}
	// 使用 Wails v3 Go 端 window.Size() 获取窗口尺寸
	width, height := s.mainWindow.Size()
	return WindowSize{Width: width, Height: height}
}

// HTMLWindowOptions 通用 HTML 窗口参数
type HTMLWindowOptions struct {
	WindowName string // 窗口唯一标识
	Title      string // 窗口标题
	Content    string // HTML 内容
	Width      int    // 窗口宽度
	Height     int    // 窗口高度
	BgColor    string // 背景色（CSS 颜色值）
	TextColor  string // 文字颜色
	FontFamily string // 字体族
	FontSize   int    // 字体大小（px）
}

func nativeWindowOptions(o application.WebviewWindowOptions) application.WebviewWindowOptions {
	o.DefaultContextMenuDisabled = true
	o.DevToolsEnabled = false
	o.ZoomControlEnabled = false
	o.Zoom = 1
	o.EnableFileDrop = false
	o.UseApplicationMenu = false
	o.Mac.WebviewPreferences = application.MacWebviewPreferences{
		TabFocusesLinks:                       application.Disabled,
		FullscreenEnabled:                     application.Disabled,
		AllowsBackForwardNavigationGestures:   application.Disabled,
		AllowsMagnification:                   application.Disabled,
		AllowsAirPlayForMediaPlayback:         application.Disabled,
		JavaScriptCanOpenWindowsAutomatically: application.Disabled,
		EnableAutoplayWithoutUserAction:       application.Disabled,
	}
	o.Windows.GeneralAutofillEnabled = false
	o.Windows.PasswordAutosaveEnabled = false
	o.Windows.EnableSwipeGestures = false
	return o
}

// OpenHTMLWindow 用指定 HTML 内容打开新窗口
func (s *WindowServiceWrapper) OpenHTMLWindow(opts HTMLWindowOptions) error {
	html := fmt.Sprintf(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>%s</title>
<style>
*{margin:0;padding:0;box-sizing:border-box;-webkit-user-select:none;user-select:none}
body{background:%s;color:%s;font-family:%s;font-size:%dpx;line-height:1.6;padding:16px;overflow:auto}
.content{white-space:pre-wrap;word-break:break-all}
::-webkit-scrollbar{width:8px;height:8px}
::-webkit-scrollbar-track{background:#2b2d31}
::-webkit-scrollbar-thumb{background:#4e5058;border-radius:4px}
</style></head><body><div class="content">%s</div>
<script>
document.addEventListener('contextmenu', e => e.preventDefault())
document.addEventListener('auxclick', e => { if (e.button === 1) e.preventDefault() })
document.addEventListener('dragstart', e => e.preventDefault())
document.addEventListener('dragover', e => e.preventDefault())
document.addEventListener('drop', e => e.preventDefault())
document.addEventListener('wheel', e => { if (e.ctrlKey || e.metaKey) e.preventDefault() }, { passive: false })
</script></body></html>`,
		opts.Title, opts.BgColor, opts.TextColor, opts.FontFamily, opts.FontSize, opts.Content)

	w := s.app.Window.NewWithOptions(nativeWindowOptions(application.WebviewWindowOptions{
		Name:           opts.WindowName,
		Title:          opts.Title,
		Width:          opts.Width,
		Height:         opts.Height,
		MinWidth:       600,
		MinHeight:      400,
		HTML:           html,
		BackgroundType: application.BackgroundTypeTransparent,
	}))
	applyWindowAppearance(w.NativeWindow())
	return nil
}

// OpenWindow 打开独立窗口（不带导航）
func (s *WindowServiceWrapper) OpenWindow(opts HTMLWindowOptions) error {
	w := s.app.Window.NewWithOptions(nativeWindowOptions(application.WebviewWindowOptions{
		Name:           opts.WindowName,
		Title:          opts.Title,
		Width:          opts.Width,
		Height:         opts.Height,
		MinWidth:       600,
		MinHeight:      400,
		URL:            "/log-viewer.html",
		BackgroundType: application.BackgroundTypeTransparent,
	}))
	applyWindowAppearance(w.NativeWindow())
	return nil
}

func (s *WindowServiceWrapper) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	return nil
}

func (s *WindowServiceWrapper) ServiceShutdown() error {
	return nil
}

func (s *WindowServiceWrapper) ServiceName() string {
	return "WindowService"
}
