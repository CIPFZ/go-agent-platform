//go:build windows

package win

import (
	"errors"
	"runtime"
	"unsafe"
)

var (
	procWindowFromPoint   = user32.NewProc("WindowFromPoint")
	procGetAncestor       = user32.NewProc("GetAncestor")
	procGetDCEx           = user32.NewProc("GetDCEx")
	procBitBlt            = gdi32.NewProc("BitBlt")
	procGdiFlush          = gdi32.NewProc("GdiFlush")
	procPerformanceCount  = kernel32.NewProc("QueryPerformanceCounter")
	procPerformanceRate   = kernel32.NewProc("QueryPerformanceFrequency")
	performanceTicksInSec = performanceRate()
)

// Ticks is the performance counter, the clock of the times Desktop
// Duplication reports.
func Ticks() int64 {
	var t int64
	_, _ = Call(procPerformanceCount, uintptr(unsafe.Pointer(&t)))
	return t
}

func performanceRate() int64 {
	var t int64
	_, _ = Call(procPerformanceRate, uintptr(unsafe.Pointer(&t)))
	return max(t, 1)
}

// TicksPerSecond is the rate of Ticks.
func TicksPerSecond() int64 { return performanceTicksInSec }

// ErrNoWindow means that there is no window whose content could be read.
var ErrNoWindow = errors.New("no readable foreground window")

// WindowImage is the client area of the foreground window as the application
// painted it, before the compositor puts the desktop together.
type WindowImage struct {
	Window uintptr
	// Bounds is where the client area is on the desktop.
	Bounds RECT
	// Pix is BGRA, Stride bytes per row, valid until the image is read again.
	Pix    []byte
	Stride int

	dc, bitmap uintptr
	w, h       int
}

// ErrOtherWindow means that a part was asked for of a window that is not in
// the foreground any more, or has moved.
var ErrOtherWindow = errors.New("the foreground window is another one or has moved")

// Read copies the foreground window's client area, or only part of it (in
// client coordinates) if part is not empty; the rest of the image then stays
// as it was. An application that presents through the GPU leaves nothing to
// be read here: its image then never changes. Reading needs no cooperation of
// the application.
func (m *WindowImage) Read(part RECT) error {
	if err := Find(procGetForegroundWindow, procGetClientRect, procClientToScreen, procGetWindowRect, procGetDCEx, procBitBlt, procGdiFlush); err != nil {
		return err
	}
	hwnd, _ := Call(procGetForegroundWindow)
	if hwnd == 0 {
		return ErrNoWindow
	}
	var client, frame RECT
	var origin POINT
	if r, _ := Call(procGetClientRect, hwnd, uintptr(unsafe.Pointer(&client))); r == 0 {
		return ErrNoWindow
	}
	if r, _ := Call(procClientToScreen, hwnd, uintptr(unsafe.Pointer(&origin))); r == 0 {
		return ErrNoWindow
	}
	if r, _ := Call(procGetWindowRect, hwnd, uintptr(unsafe.Pointer(&frame))); r == 0 {
		return ErrNoWindow
	}
	w, h := int(client.Right), int(client.Bottom)
	if w < 16 || h < 16 || w > 8192 || h > 8192 {
		return ErrNoWindow
	}
	bounds := RECT{origin.X, origin.Y, origin.X + int32(w), origin.Y + int32(h)}
	if part == (RECT{}) {
		part = RECT{Right: int32(w), Bottom: int32(h)}
		if err := m.resize(w, h); err != nil {
			return err
		}
	} else if m.Window != hwnd || m.Bounds != bounds {
		return ErrOtherWindow
	}
	// A device context belongs to the thread that got it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const dcxWindow, dcxCache = 0x1, 0x2 // the whole window, children included
	src, _ := Call(procGetDCEx, hwnd, 0, dcxWindow|dcxCache)
	if src == 0 {
		return ErrNoWindow
	}
	const srcCopy = 0xcc0020
	ok, _ := Call(procBitBlt, m.dc, uintptr(part.Left), uintptr(part.Top), uintptr(part.Right-part.Left), uintptr(part.Bottom-part.Top),
		src, uintptr(origin.X-frame.Left+part.Left), uintptr(origin.Y-frame.Top+part.Top), srcCopy)
	_, _ = Call(procGdiFlush)
	_, _ = Call(procReleaseDC, hwnd, src)
	if ok == 0 {
		return ErrNoWindow
	}
	m.Window = hwnd
	m.Bounds = bounds
	return nil
}

func (m *WindowImage) resize(w, h int) error {
	if m.dc != 0 && m.w == w && m.h == h {
		return nil
	}
	m.Close()
	screen, _ := Call(procGetDC, 0)
	if screen == 0 {
		return ErrNoWindow
	}
	defer func() { _, _ = Call(procReleaseDC, 0, screen) }()
	info := struct {
		Size          uint32
		Width, Height int32
		Planes, Bits  uint16
		Rest          [6]uint32
	}{Size: 40, Width: int32(w), Height: -int32(h), Planes: 1, Bits: 32}
	var bits unsafe.Pointer
	dc, _ := Call(procCreateCompatibleDC, screen)
	bitmap, _ := Call(procCreateDIBSection, screen, uintptr(unsafe.Pointer(&info)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if dc == 0 || bitmap == 0 || bits == nil {
		if bitmap != 0 {
			_, _ = Call(procDeleteObject, bitmap)
		}
		if dc != 0 {
			_, _ = Call(procDeleteDC, dc)
		}
		return ErrNoWindow
	}
	_, _ = Call(procSelectObject, dc, bitmap)
	m.dc, m.bitmap, m.w, m.h, m.Stride = dc, bitmap, w, h, w*4
	m.Pix = unsafe.Slice((*byte)(bits), w*h*4)
	return nil
}

// Close frees the image.
func (m *WindowImage) Close() {
	if m.dc != 0 {
		_, _ = Call(procDeleteDC, m.dc)
		_, _ = Call(procDeleteObject, m.bitmap)
	}
	*m = WindowImage{}
}

// Shows reports whether window is what the desktop shows at the corners and
// the centre of r, that is, whether nothing lies over it there.
func Shows(window uintptr, r RECT) bool {
	if Find(procWindowFromPoint, procGetAncestor) != nil {
		return false
	}
	for _, p := range [...]POINT{{r.Left, r.Top}, {r.Right - 1, r.Top}, {r.Left, r.Bottom - 1}, {r.Right - 1, r.Bottom - 1},
		{(r.Left + r.Right) / 2, (r.Top + r.Bottom) / 2}} {
		// POINT is passed by value in one register.
		hit, _ := Call(procWindowFromPoint, uintptr(uint32(p.X))|uintptr(uint32(p.Y))<<32)
		const root = 2
		if top, _ := Call(procGetAncestor, hit, root); top != window {
			return false
		}
	}
	return true
}
