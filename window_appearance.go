package main

import (
	"sync/atomic"
	"unsafe"
)

// appDarkMode 记录当前界面是否为深色主题，新建窗口时据此复用系统标题栏外观。
var appDarkMode atomic.Bool

// appThemeAuto 记录界面是否处于跟随系统主题模式。该模式下不固定系统标题栏外观，
// 交由操作系统随系统明暗自动切换，避免依赖主题事件回传导致标题栏更新滞后或失效。
var appThemeAuto atomic.Bool

// applyWindowAppearance 将当前界面主题应用到指定窗口的系统标题栏。
func applyWindowAppearance(nativeWindow unsafe.Pointer) {
	setNativeWindowAppearance(nativeWindow, appDarkMode.Load(), appThemeAuto.Load())
}
