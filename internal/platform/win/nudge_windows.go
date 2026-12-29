//go:build windows

package win

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procDestroyWindow              = user32.NewProc("DestroyWindow")
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
)

// NudgeCompositor changes the desktop invisibly: it shows a window of one all
// but transparent pixel at x, y. If the desktop is composed for a display at
// all, Desktop Duplication then reports a change (measured: within 30 ms, on
// a desktop where nothing else changed for 900 ms). The window takes neither
// focus nor input. done removes it and must be called soon, on the same
// thread, because nothing answers messages sent to the window.
func NudgeCompositor(x, y int) (done func()) {
	const (
		exTopmost, exTransparent, exToolWindow, exLayered, exNoActivate = 0x8, 0x20, 0x80, 0x80000, 0x8000000

		popup                   = 0x80000000
		byAlpha, showNoActivate = 2, 4
	)
	if Find(procCreateWindowExW, procDestroyWindow, procSetLayeredWindowAttributes, procShowWindow) != nil {
		return func() {}
	}
	class, _ := windows.UTF16PtrFromString("Static")
	hwnd, _ := Call(procCreateWindowExW, exTransparent|exToolWindow|exLayered|exTopmost|exNoActivate,
		uintptr(unsafe.Pointer(class)), 0, popup, uintptr(x), uintptr(y), 1, 1, 0, 0, 0, 0)
	if hwnd == 0 {
		return func() {}
	}
	_, _ = Call(procSetLayeredWindowAttributes, hwnd, 0, 1, byAlpha)
	_, _ = Call(procShowWindow, hwnd, showNoActivate)
	return func() { _, _ = Call(procDestroyWindow, hwnd) }
}
