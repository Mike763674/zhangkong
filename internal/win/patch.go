//go:build windows

package win

import (
	"errors"
	"sync"
	"syscall"
	"unsafe"
)

// A patch: a small always-on-top square of one plain colour, for the
// latency self-test. Its shade (one of a few nearly equal dark blues) says
// which change a captured picture shows.

var (
	pPeekMessageW              = user32.NewProc("PeekMessageW")
	pDestroyWindow             = user32.NewProc("DestroyWindow")
	pQueryPerformanceCounter   = kernel32.NewProc("QueryPerformanceCounter")
	pQueryPerformanceFrequency = kernel32.NewProc("QueryPerformanceFrequency")

	patchClass = sync.OnceValue(func() *uint16 {
		inst, _, _ := pGetModuleHandleW.Call(0)
		name := utf16z("palmdesk-patch")
		wc := wndClassEx{Size: uint32(unsafe.Sizeof(wndClassEx{})), Instance: inst, ClassName: name,
			WndProc: syscall.NewCallback(func(hwnd, msg, wparam, lparam uintptr) uintptr {
				switch msg {
				case 0x000F: // WM_PAINT: the owner paints
					pValidateRect.Call(hwnd, 0)
					return 0
				case 0x0014: // WM_ERASEBKGND
					return 1
				}
				r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
				return r
			})}
		if r, _, _ := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
			return nil
		}
		return name
	})

	qpcFreq = sync.OnceValue(func() float64 {
		var f int64
		pQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&f)))
		return float64(f)
	})
)

// NowMs is a clock in milliseconds with the resolution measurements need.
func NowMs() float64 {
	var c int64
	pQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(&c)))
	return float64(c) * 1000 / qpcFreq()
}

// PatchBlue is the blue of a patch's shade (its red and green are 16): what
// a captured pixel of the patch is compared with.
func PatchBlue(shade int) int { return 16 + 6*shade }

type Patch struct {
	hwnd    uintptr
	side    int32
	brushes []uintptr
}

// NewPatch shows a side x side square at desktop pixel (x, y), on top of
// everything, in shade 0. The calling goroutine must stay on its thread
// (runtime.LockOSThread) and call Pump now and then.
func NewPatch(x, y, side int32, shades int) (*Patch, error) {
	name := patchClass()
	if name == nil {
		return nil, errors.New("cannot register the window class")
	}
	inst, _, _ := pGetModuleHandleW.Call(0)
	h, _, e := pCreateWindowExW.Call(wsExToolWindow|wsExNoActivate|wsExTopmost, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), wsPopup,
		uintptr(x), uintptr(y), uintptr(side), uintptr(side), 0, 0, inst, 0)
	if h == 0 {
		return nil, lastErr(e)
	}
	p := &Patch{hwnd: h, side: side}
	for i := 0; i < shades; i++ {
		b, _, _ := pCreateSolidBrush.Call(uintptr(0x00001010 | PatchBlue(i)<<16))
		p.brushes = append(p.brushes, b)
	}
	pSetWindowPos.Call(h, hwndTopmost, uintptr(x), uintptr(y), uintptr(side), uintptr(side), swpNoActivate|swpShowWindow)
	p.Paint(0)
	return p, nil
}

// Paint fills the patch with a shade.
func (p *Patch) Paint(shade int) {
	dc, _, _ := pGetDC.Call(p.hwnd)
	r := RECT{0, 0, p.side, p.side}
	pFillRect.Call(dc, uintptr(unsafe.Pointer(&r)), p.brushes[shade%len(p.brushes)])
	pReleaseDC.Call(p.hwnd, dc)
	pGdiFlush.Call()
}

// Pump handles the window's waiting messages.
func (p *Patch) Pump() {
	var m winMsg
	for {
		if r, _, _ := pPeekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, 1); r == 0 {
			return
		}
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func (p *Patch) Close() {
	pDestroyWindow.Call(p.hwnd)
	for _, b := range p.brushes {
		pDeleteObject.Call(b)
	}
}
