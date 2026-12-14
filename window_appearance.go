package main

import (
	"sync/atomic"
	"unsafe"
)

// appDarkMode 记录当前界面是否为深色主题，新建窗口时据此复用系统标题栏外观。
var appDarkMode atomic.Bool

// applyWindowAppearance 将当前界面主题应用到指定窗口的系统标题栏。
func applyWindowAppearance(nativeWindow unsafe.Pointer) {
	setNativeWindowAppearance(nativeWindow, appDarkMode.Load())
}
