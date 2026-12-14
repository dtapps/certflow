//go:build windows

package main

import (
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/w32"
)

// setNativeWindowAppearance 通过 DWM 设置 Windows 系统标题栏的明暗外观。
func setNativeWindowAppearance(nativeWindow unsafe.Pointer, dark bool) {
	if nativeWindow == nil {
		return
	}
	application.InvokeSync(func() {
		w32.SetTheme(uintptr(nativeWindow), dark)
	})
}
