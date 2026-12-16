//go:build windows

package main

import (
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/w32"
)

// setNativeWindowAppearance 通过 DWM 设置 Windows 系统标题栏的明暗外观。
// Windows 跟随系统主题仍按当前明暗显式设置标题栏（系统主题变化时由前端事件回传更新）。
func setNativeWindowAppearance(nativeWindow unsafe.Pointer, dark bool, _ bool) {
	if nativeWindow == nil {
		return
	}
	application.InvokeSync(func() {
		w32.SetTheme(uintptr(nativeWindow), dark)
	})
}
