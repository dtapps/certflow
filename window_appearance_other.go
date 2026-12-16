//go:build !darwin && !windows

package main

import "unsafe"

// setNativeWindowAppearance Linux 系统标题栏跟随桌面环境主题，无需额外处理。
func setNativeWindowAppearance(_ unsafe.Pointer, _ bool, _ bool) {}
