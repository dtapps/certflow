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
func setNativeWindowAppearance(nativeWindow unsafe.Pointer, dark bool) {
	if nativeWindow == nil {
		return
	}
	application.InvokeSync(func() {
		name := "NSAppearanceNameAqua"
		if dark {
			name = "NSAppearanceNameDarkAqua"
		}
		str := objc.ID(objc.GetClass("NSString")).Send(selStringWithUTF8String, name)
		appearance := objc.ID(objc.GetClass("NSAppearance")).Send(selAppearanceNamed, str)
		objc.ID(uintptr(nativeWindow)).Send(selSetAppearance, appearance)
	})
}
