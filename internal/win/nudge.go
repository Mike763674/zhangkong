//go:build windows

package win

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// The nudge window.
//
// The virtual display hands a picture to whoever captures it only when the
// next picture is composed (measured with Desktop Duplication and with
// Windows Graphics Capture alike): what the screen shows last stays unseen
// until something else changes, anywhere on screen. A caret that blinks or
// a clock that ticks bounds that wait; on a quiet screen a typed letter or a
// menu that opened would reach the phone only with the next thing that
// happens.
//
// So the host makes the next thing happen: a 2x2 pixel window in the
// monitor's top left corner, all but transparent (1/255 opacity), that
// clicks pass through, repainted when a nudge is asked for. Windows then
// composes the screen once more, and the picture that was held comes out.
// (Tried first: the display driver's StaticDesktopReencodeFrameCount, which
// is meant to present a still desktop again; it changed nothing.)

const (
	wmApp       = 0x8000
	nudgePaint  = wmApp + 1
	nudgePlace  = wmApp + 2 // wParam: x, lParam: y
	nudgeHide   = wmApp + 3
	nudgePixels = 2

	wsPopup         = 0x80000000
	wsExTopmost     = 0x8
	wsExTransparent = 0x20
	wsExLayered     = 0x80000
	lwaAlpha        = 0x2
	swpNoSize       = 0x1
	swpNoMove       = 0x2
	swpShowWindow   = 0x40
	swHide          = 0
	hwndTopmost     = ^uintptr(0) // (HWND)-1
)

var (
	pRegisterClassExW           = user32.NewProc("RegisterClassExW")
	pCreateWindowExW            = user32.NewProc("CreateWindowExW")
	pDefWindowProcW             = user32.NewProc("DefWindowProcW")
	pGetMessageW                = user32.NewProc("GetMessageW")
	pDispatchMessageW           = user32.NewProc("DispatchMessageW")
	pSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	pFillRect                   = user32.NewProc("FillRect")
	pValidateRect               = user32.NewProc("ValidateRect")
	pCreateSolidBrush           = gdi32.NewProc("CreateSolidBrush")
	pGdiFlush                   = gdi32.NewProc("GdiFlush")
	pGetModuleHandleW           = kernel32.NewProc("GetModuleHandleW")

	nudge struct {
		once    sync.Once
		ready   chan struct{}
		hwnd    uintptr
		brushes [2]uintptr
		flip    int
	}
)

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type winMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      POINT
	Private uint32
}

func init() {
	if unsafe.Sizeof(wndClassEx{}) != 80 || unsafe.Sizeof(winMsg{}) != 48 {
		panic("win: window struct layout mismatch")
	}
}

func nudgeProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case nudgePaint:
		// The other of two shades each time, so there is always something
		// new to compose (it cannot be seen: the window is 1/255 opaque).
		nudge.flip ^= 1
		dc, _, _ := pGetDC.Call(hwnd)
		r := RECT{0, 0, nudgePixels, nudgePixels}
		pFillRect.Call(dc, uintptr(unsafe.Pointer(&r)), nudge.brushes[nudge.flip])
		pReleaseDC.Call(hwnd, dc)
		pGdiFlush.Call()
		return 0
	case nudgePlace:
		// On top of the other always-on-top windows too: one that covers
		// it would keep its repaint from reaching the screen.
		pSetWindowPos.Call(hwnd, hwndTopmost, wparam, lparam, nudgePixels, nudgePixels, swpNoActivate|swpShowWindow)
		return 0
	case nudgeHide:
		pShowWindow.Call(hwnd, swHide)
		return 0
	case 0x000F: // WM_PAINT
		pValidateRect.Call(hwnd, 0)
		return 0
	case 0x0014: // WM_ERASEBKGND
		return 1
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

// nudgeStart makes the window on a thread of its own, which then serves
// its messages for as long as the host runs.
func nudgeStart() {
	nudge.ready = make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer close(nudge.ready)
		inst, _, _ := pGetModuleHandleW.Call(0)
		name := utf16z("palmdesk-nudge")
		wc := wndClassEx{Size: uint32(unsafe.Sizeof(wndClassEx{})), WndProc: syscall.NewCallback(nudgeProc), Instance: inst, ClassName: name}
		if r, _, _ := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			return
		}
		h, _, _ := pCreateWindowExW.Call(wsExToolWindow|wsExNoActivate|wsExTopmost|wsExLayered|wsExTransparent,
			uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), wsPopup, 0, 0, nudgePixels, nudgePixels, 0, 0, inst, 0)
		if h == 0 {
			return
		}
		pSetLayeredWindowAttributes.Call(h, 0, 1, lwaAlpha)
		nudge.brushes[0], _, _ = pCreateSolidBrush.Call(0x00000000)
		nudge.brushes[1], _, _ = pCreateSolidBrush.Call(0x00080808)
		nudge.hwnd = h
		nudge.ready <- struct{}{} // the window is there (the deferred close follows when the loop ends)
		var m winMsg
		for {
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				return
			}
			pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()
	<-nudge.ready
}

func nudgeWindow() uintptr {
	nudge.once.Do(nudgeStart)
	return nudge.hwnd
}

// NudgeAt puts the nudge window in the top left corner of a monitor and
// shows it.
func NudgeAt(r RECT) {
	if h := nudgeWindow(); h != 0 {
		pPostMessageW.Call(h, nudgePlace, uintptr(r.Left), uintptr(r.Top))
	}
}

// NudgeOff hides the nudge window.
func NudgeOff() {
	if h := nudgeWindow(); h != 0 {
		pPostMessageW.Call(h, nudgeHide, 0, 0)
	}
}

// Nudge has Windows compose the screen once more (see above). It returns
// at once; the repaint happens on the window's thread.
func Nudge() {
	if h := nudgeWindow(); h != 0 {
		pPostMessageW.Call(h, nudgePaint, 0, 0)
	}
}
