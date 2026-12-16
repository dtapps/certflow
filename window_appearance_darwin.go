//go:build darwin

package main

import (
	"unsafe"

	"github.com/ebitengine/purego/objc"
	"github.com/wailsapp/wails/v3/pkg/application"
)

var (
	selSetAppearance        = objc.RegisterName("setAppearance:")
	selAppearanceNamed      = objc.RegisterName("appearanceNamed:")
	selStringWithUTF8String = objc.RegisterName("stringWithUTF8String:")
)

// setNativeWindowAppearance 通过 NSAppearance 设置 macOS 系统标题栏的明暗外观。
// followSystem 为 true 时不固定外观，交由 AppKit 随系统主题自动切换标题栏。
func setNativeWindowAppearance(nativeWindow unsafe.Pointer, dark bool, followSystem bool) {
	if nativeWindow == nil {
		return
	}
	application.InvokeSync(func() {
		// 跟随系统主题：appearance 置 nil 后窗口恢复默认外观，macOS 会随系统明暗
		// 自动重绘标题栏。若此处固定 NSAppearance，窗口将不再跟随系统切换，
		// 只能依赖前端主题事件二次同步，容易出现标题栏与界面主题不一致。
		if followSystem {
			objc.ID(uintptr(nativeWindow)).Send(selSetAppearance, objc.ID(0))
			return
		}
		name := "NSAppearanceNameAqua"
		if dark {
			name = "NSAppearanceNameDarkAqua"
		}
		str := objc.ID(objc.GetClass("NSString")).Send(selStringWithUTF8String, name)
		appearance := objc.ID(objc.GetClass("NSAppearance")).Send(selAppearanceNamed, str)
		objc.ID(uintptr(nativeWindow)).Send(selSetAppearance, appearance)
	})
}
