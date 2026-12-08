//go:build windows

package win

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Desktop icons on a phone-sized screen: Windows squeezes a big desktop into
// it and icons pile up on each other. While a phone uses the desktop the
// icons are auto-arranged at a size where they all fit; afterwards their
// size, settings and positions are put back exactly.

var (
	clsidShellWindows  = windows.GUID{Data1: 0x9BA05972, Data2: 0xF6A8, Data3: 0x11CF, Data4: [8]byte{0xA4, 0x42, 0x00, 0xA0, 0xC9, 0x0A, 0x8F, 0x39}}
	iidShellWindows    = windows.GUID{Data1: 0x85CB6900, Data2: 0x4D95, Data3: 0x11CF, Data4: [8]byte{0x96, 0x0C, 0x00, 0x80, 0xC7, 0xF4, 0xEE, 0x85}}
	iidServiceProvider = windows.GUID{Data1: 0x6D5140C1, Data2: 0x7436, Data3: 0x11CE, Data4: [8]byte{0x80, 0x34, 0x00, 0xAA, 0x00, 0x60, 0x09, 0xFA}}
	sidTopLevelBrowser = windows.GUID{Data1: 0x4C96BE40, Data2: 0x915C, Data3: 0x11CF, Data4: [8]byte{0x99, 0xD3, 0x00, 0xAA, 0x00, 0x4A, 0xE8, 0x37}}
	iidShellBrowser    = windows.GUID{Data1: 0x000214E2, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidFolderView2     = windows.GUID{Data1: 0x1AF3A467, Data2: 0x214F, Data3: 0x4298, Data4: [8]byte{0x90, 0x8E, 0x06, 0xB0, 0x3E, 0x0B, 0x39, 0xF9}}
	iidEnumIDList      = windows.GUID{Data1: 0x000214F2, Data2: 0, Data3: 0, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

const (
	clsctxAll        = 0x17
	swcDesktop       = 8
	swfoNeedDispatch = 1
	svgioAllView     = 2
	svsiPositionItem = 0x80
	fwfAutoArrange   = 0x1
	fwfSnapToGrid    = 0x80000
	fvmIcon          = 1
	fvmSmallIcon     = 2

	// Vtable slots: IShellWindows, IServiceProvider, IShellBrowser,
	// IFolderView2, IEnumIDList.
	swFindWindowSW           = 15
	spQueryService           = 3
	sbQueryActiveShellView   = 15
	fvItemCount              = 7
	fvItems                  = 8
	fvGetItemPosition        = 11
	fvGetSpacing             = 12
	fvSelectAndPositionItems = 16
	fvSetCurrentFolderFlags  = 24
	fvGetCurrentFolderFlags  = 25
	fvSetViewModeAndIconSize = 35
	fvGetViewModeAndIconSize = 36
	enumNext                 = 3
	svGetWindow              = 3 // IShellView (IOleWindow)

	lvmArrange        = 0x1000 + 22
	lvmGetItemSpacing = 0x1000 + 51
	lvmSetIconSpacing = 0x1000 + 53
	lvaDefault        = 0
)

// Messages to Explorer's windows (the desktop's, its icons' list) go only
// by SendMessageTimeoutW, and to the list none while IsHungAppWindow has
// Explorer for not responding (desktopAnswers, deskList.send; both procs
// are declared in windows.go): a plain SendMessage would wait for good on
// a hung Explorer, and the COM thread with it.
var (
	pFindWindowExW    = user32.NewProc("FindWindowExW")
	pGetDpiForWindow  = user32.NewProc("GetDpiForWindow")
	pGetDpiForMonitor = windows.NewLazySystemDLL("shcore.dll").NewProc("GetDpiForMonitor")
)

// deskList is the list control that shows the desktop's icons. It is
// Explorer's, and Explorer can hang (a network drive gone, a shell
// extension stuck), so a message to it waits listWait at most and none is
// sent while Windows has it for not responding: else the COM thread, and
// all that waits on it, would wait for good. After one has gone unanswered
// no more are sent (stuck says why), and what is asked of the list from
// then on comes back 0. The one that went unanswered is not taken back:
// Explorer still acts on it when it gets to it.
type deskList struct {
	hwnd uintptr
	err  error
}

// listWait is how long, in milliseconds, a message to the list may take.
const listWait = 1000

// errListSlow is the desktop's icons not answering in time while Windows
// does not have Explorer for not responding: Explorer is busy (laying the
// desktop out anew after a display change, say), and may well answer a
// little later, or it has just stopped responding (see retrySlow).
// errListHung is Windows having it for not responding, or Explorer not
// answering a while after it was slow.
var (
	errListSlow = errors.New("Explorer is busy")
	errListHung = errors.New("the desktop's icons do not respond")
)

// isHung reports whether Windows has a window's thread for not responding
// (it has not taken its messages for 5 seconds).
func isHung(hwnd uintptr) bool {
	hung, _, _ := pIsHungAppWindow.Call(hwnd)
	return hung != 0
}

// probeWait is how long, in milliseconds, desktopAnswers waits for the
// desktop: longer than the 5 seconds after which Windows has a program
// that takes no messages for not responding.
const probeWait = 6000

// desktopAnswers reports whether the desktop's window takes a message
// within probeWait: at once, when Explorer is well. A busy Explorer does
// once it is free, as a call into it would be taken then; one that hangs
// does not, and once Windows has it for not responding the answer comes at
// once. Its window is on the thread that takes the calls into the
// desktop's objects (desktopViews), and the list's messages.
func desktopAnswers() bool {
	sh := windows.GetShellWindow()
	if sh == 0 {
		return true // no desktop to wait for: what is asked of it fails by itself
	}
	const wmNull, smtoBlock, smtoAbortIfHung = 0, 0x1, 0x2
	var r uintptr
	n, _, _ := pSendMessageTimeoutW.Call(uintptr(sh), wmNull, 0, 0, smtoBlock|smtoAbortIfHung, probeWait, uintptr(unsafe.Pointer(&r)))
	return n != 0
}

// listOf returns the list control that shows the desktop's icons (the shell
// view's window holds it), or nil.
func listOf(view uintptr) *deskList {
	var dv uintptr
	if hr := comCall(view, svGetWindow, uintptr(unsafe.Pointer(&dv))); int32(hr) < 0 || dv == 0 {
		return nil
	}
	cls, _ := windows.UTF16PtrFromString("SysListView32")
	list, _, _ := pFindWindowExW.Call(dv, 0, uintptr(unsafe.Pointer(cls)), 0)
	if list == 0 {
		return nil
	}
	return &deskList{hwnd: list}
}

// send sends the list a message and returns its answer; ok is false when
// it has not answered, this time or before.
func (l *deskList) send(msg uint32, wp, lp uintptr) (r uintptr, ok bool) {
	if l == nil || l.err != nil {
		return 0, false
	}
	if isHung(l.hwnd) {
		l.err = errListHung
		return 0, false
	}
	const smtoBlock, smtoAbortIfHung = 0x1, 0x2
	if n, _, e := pSendMessageTimeoutW.Call(l.hwnd, uintptr(msg), wp, lp, smtoBlock|smtoAbortIfHung, listWait, uintptr(unsafe.Pointer(&r))); n == 0 {
		switch {
		case e != windows.ERROR_TIMEOUT && e != windows.Errno(0):
			l.err = fmt.Errorf("the desktop's icons: %w", e) // gone, as when Explorer restarts
		case isHung(l.hwnd):
			l.err = errListHung
		default:
			l.err = fmt.Errorf("the desktop's icons did not answer within %d ms: %w", listWait, errListSlow)
		}
		return 0, false
	}
	return r, true
}

// stuck is why the list stopped answering: nil while it answers, and for
// no list.
func (l *deskList) stuck() error {
	if l == nil {
		return nil
	}
	return l.err
}

// iconBatch is how many icons are asked of Explorer at a time.
const iconBatch = 64

// batches drives an enumerator's Next the way IEnumIDList's goes: up to
// len(buf) items at a time, and what came also when that is fewer than
// asked for (S_FALSE: the last of them). An enumerator that will not hand
// out more than one (an error before any came) is asked for one at a
// time. fn gets each item that is not 0.
func batches(buf []uintptr, next func(want int) (got int, hr uintptr), fn func(item uintptr)) {
	want, some := len(buf), false
	for {
		got, hr := next(want)
		if int32(hr) < 0 {
			if want > 1 && !some {
				want = 1
				continue
			}
			return
		}
		got = min(max(got, 0), want)
		some = some || got > 0
		for _, it := range buf[:got] {
			if it != 0 {
				fn(it)
			}
		}
		if hr != 0 || got == 0 {
			return
		}
	}
}

// eachIcon calls fn with each of the desktop's icons (its item ID, freed
// after) and where it lies. The icons come iconBatch to a call into
// Explorer; where each lies is a call of its own.
func eachIcon(fv uintptr, fn func(pidl uintptr, pt POINT)) error {
	var enum uintptr
	if hr := comOut(fv, fvItems, svgioAllView, uintptr(unsafe.Pointer(&iidEnumIDList)), uintptr(unsafe.Pointer(&enum))); int32(hr) < 0 || enum == 0 {
		return fmt.Errorf("desktop items: 0x%x", uint32(hr))
	}
	defer comRelease(enum)
	var buf [iconBatch]uintptr
	batches(buf[:], func(want int) (int, uintptr) {
		var got uint32
		hr := comOut(enum, enumNext, uintptr(want), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&got)))
		return int(got), hr
	}, func(pidl uintptr) {
		var pt POINT
		if hr := comOut(fv, fvGetItemPosition, pidl, uintptr(unsafe.Pointer(&pt))); int32(hr) >= 0 {
			fn(pidl, pt)
		}
		pCoTaskMemFree.Call(pidl)
	})
	return nil
}

// iconSpots is where the desktop's icons lie.
func iconSpots(fv uintptr) []POINT {
	var pts []POINT
	_ = eachIcon(fv, func(_ uintptr, pt POINT) { pts = append(pts, pt) })
	return pts
}

// iconStats says where icons at pts are: how many lie (partly) outside the
// work area and how many share a spot with another. cx, cy is the grid's
// cell in the screen's pixels (see listSpace), as the icons' positions are.
func iconStats(pts []POINT, work RECT, cx, cy int32) (outside, shared int) {
	seen := make(map[POINT]bool, len(pts))
	for _, pt := range pts {
		if pt.X < work.Left || pt.Y < work.Top || pt.X+cx > work.Right+cx/4 || pt.Y+cy > work.Bottom+cy/4 {
			outside++
		}
		if seen[pt] {
			shared++
		}
		seen[pt] = true
	}
	return
}

// DesktopLook says how the desktop's icons are set up and where they lie
// now, changing nothing.
func DesktopLook(work RECT) string {
	var out string
	onCOM(func() {
		fv, view, err := desktopViews()
		if err != nil {
			out = "desktop: " + err.Error()
			return
		}
		defer comRelease(fv)
		defer comRelease(view)
		list := listOf(view)
		var mode, size int32
		comCall(fv, fvGetViewModeAndIconSize, uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&size)))
		sp := spaceOf(list)
		cx, cy := iconSpacing(list)
		if err := list.stuck(); err != nil {
			out = "desktop: " + err.Error()
			return
		}
		rx, ry := sp.toScreen(cx), sp.toScreen(cy)
		spots := iconSpots(fv)
		outside, shared := iconStats(spots, work, rx, ry)
		right, bottom := iconExtent(spots, rx, ry)
		stepX, stepY := iconSteps(spots)
		lw := sp.toList(work)
		out = fmt.Sprintf("%d icons, mode %d size %d, grid %dx%d, list at %d dpi, screen at %d dpi, work area %dx%d (%dx%d for the list): room for %d, %d off screen, %d sharing a spot; the icons lie %dx%d apart and reach %d,%d",
			len(spots), mode, size, cx, cy, sp.listDPI, sp.screenDPI, work.W(), work.H(), lw.W(), lw.H(), gridRoom(lw, cx, cy), outside, shared, stepX, stepY, right, bottom)
	})
	return out
}

// iconSteps is how far apart icons at pts lie: the smallest distance
// between two columns and between two rows (0: one column, one row).
func iconSteps(pts []POINT) (dx, dy int32) {
	xs, ys := map[int32]bool{}, map[int32]bool{}
	for _, pt := range pts {
		xs[pt.X], ys[pt.Y] = true, true
	}
	step := func(at map[int32]bool) int32 {
		var v []int32
		for a := range at {
			v = append(v, a)
		}
		slices.Sort(v)
		var d int32
		for i := 1; i < len(v); i++ {
			if s := v[i] - v[i-1]; d == 0 || s < d {
				d = s
			}
		}
		return d
	}
	return step(xs), step(ys)
}

// dpiOfMonitor is the DPI of the screen a window is on, as Windows has it
// now (0: unknown). A window can lag behind it: see listSpace.
func dpiOfMonitor(hwnd uintptr) int32 {
	if hwnd == 0 || pGetDpiForMonitor.Find() != nil {
		return 0
	}
	mon, _, _ := pMonitorFromWindow.Call(hwnd, 2) // MONITOR_DEFAULTTONEAREST
	var x, y uint32
	if hr, _, _ := pGetDpiForMonitor.Call(mon, 0, uintptr(unsafe.Pointer(&x)), uintptr(unsafe.Pointer(&y))); int32(hr) < 0 {
		return 0
	}
	return int32(x)
}

// iconExtent is how far right and down the cells of icons at pts reach.
func iconExtent(pts []POINT, cx, cy int32) (right, bottom int32) {
	for _, pt := range pts {
		right = max(right, pt.X+cx)
		bottom = max(bottom, pt.Y+cy)
	}
	return
}

// gridRoom is how many cells of cx×cy the work area holds.
func gridRoom(work RECT, cx, cy int32) int32 {
	if cx <= 0 || cy <= 0 {
		return 0
	}
	return (work.W() / cx) * (work.H() / cy)
}

// listSpace is the desktop list's pixels against the screen's. The list
// takes a new scaling when the screen's size changes; after a change of
// the scaling alone it stays at the one before, and Windows stretches its
// picture. It then measures the screen and its grid in pixels of that old
// scaling (2200 px at 200% are 1925 px for a list still at 175%), while
// the icons' positions come in the screen's pixels and their sizes follow
// the screen's scaling (measured 2026-12-06: grid 201, icons 230 apart).
type listSpace struct {
	listDPI, screenDPI int32 // 0: not known
}

func spaceOf(list *deskList) listSpace {
	if list == nil {
		return listSpace{}
	}
	return listSpace{dpiOfWindow(list.hwnd), dpiOfMonitor(list.hwnd)}
}

// ratio is how many of the list's pixels a pixel of the screen is.
func (s listSpace) ratio() float64 {
	if s.listDPI <= 0 || s.screenDPI <= 0 {
		return 1
	}
	return float64(s.listDPI) / float64(s.screenDPI)
}

// toList is an area of the screen as the list measures it.
func (s listSpace) toList(r RECT) RECT {
	if s.ratio() == 1 {
		return r
	}
	f := s.ratio()
	return RECT{int32(math.Ceil(float64(r.Left) * f)), int32(math.Ceil(float64(r.Top) * f)), int32(float64(r.Right) * f), int32(float64(r.Bottom) * f)}
}

// toScreen is a length of the list's in the screen's pixels.
func (s listSpace) toScreen(v int32) int32 {
	if s.ratio() == 1 {
		return v
	}
	return int32(math.Round(float64(v) / s.ratio()))
}

// iconPx is how many of the list's pixels across an icon of a size is, or
// nil when the scaling is not known.
func (s listSpace) iconPx() func(size int32) int32 {
	if s.listDPI <= 0 || s.screenDPI <= 0 {
		return nil
	}
	return func(size int32) int32 {
		return int32(math.Round(float64(iconPixels(size, s.screenDPI)) * s.ratio()))
	}
}

// iconPixels is how many pixels across Explorer draws a desktop icon of a
// size on a screen at dpi: the size times the scaling up to 128 pixels.
// Beyond that the sizes are squeezed so that the largest, 256, comes to
// 256 pixels, the largest picture an icon has: at 175% size 73 is 128
// pixels, 96 is 144 and not 168. Measured here at 175% and at 200%, 18
// sizes, all as this says (desktop_test.go has them).
func iconPixels(size, dpi int32) int32 {
	scale := float64(dpi) / 96
	knee, top := math.Floor(128/scale), math.Floor(256/scale)
	l := float64(size)
	if l > knee && knee < 256 {
		l = math.Round(knee + (l-knee)*(top-knee)/(256-knee))
	}
	return int32(math.Round(l * scale))
}

// dpiOfWindow is the DPI a window is drawn at (0: unknown).
func dpiOfWindow(hwnd uintptr) int32 {
	if hwnd == 0 || pGetDpiForWindow.Find() != nil {
		return 0
	}
	r, _, _ := pGetDpiForWindow.Call(hwnd)
	return int32(r)
}

// DesktopDiag tries icon sizes and grid spacings on the desktop as it is
// now and prints how the icons land (for working out FitDesktop). It
// changes the icons' size and spacing while it runs, and leaves them at
// the size they had with the grid that goes with it.
func DesktopDiag(work RECT, sizes []int32, logf func(string, ...any)) {
	tighten := len(sizes) == 0 // the grid tightened too, at the usual sizes
	if tighten {
		sizes = []int32{96, 72, 64, 48, 32, 28, 24, 20, 16}
	}
	onCOM(func() {
		fv, view, err := desktopViews()
		if err != nil {
			logf("desktop: %v", err)
			return
		}
		defer comRelease(fv)
		defer comRelease(view)
		list := listOf(view)
		var n, mode, size int32
		comCall(fv, fvItemCount, svgioAllView, uintptr(unsafe.Pointer(&n)))
		comCall(fv, fvGetViewModeAndIconSize, uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&size)))
		space := spaceOf(list)
		lw := space.toList(work)
		stats := func(cx, cy int32) (outside, shared int) {
			return iconStats(iconSpots(fv), work, space.toScreen(cx), space.toScreen(cy))
		}
		lost := func() bool {
			if err := list.stuck(); err != nil {
				logf("desktop: %v", err)
				return true
			}
			return false
		}
		lx, ly := iconSpacing(list)
		if lost() {
			return
		}
		out, sh := stats(lx, ly)
		logf("now: %d icons, mode %d size %d, list spacing %dx%d, list at %d dpi, screen at %d dpi, work %dx%d (%dx%d for the list); %d outside, %d sharing a spot", n, mode, size, lx, ly, space.listDPI, space.screenDPI, work.W(), work.H(), lw.W(), lw.H(), out, sh)
		comCall(fv, fvSetCurrentFolderFlags, fwfAutoArrange|fwfSnapToGrid, fwfAutoArrange|fwfSnapToGrid)
		for _, sz := range sizes {
			comCall(fv, fvSetViewModeAndIconSize, fvmIcon, uintptr(sz))
			setIconSpacing(list, -1, -1)
			cx, cy := iconSpacing(list)
			if lost() {
				return
			}
			out, sh := stats(cx, cy)
			stepX, stepY := iconSteps(iconSpots(fv))
			logf("size %d, default spacing %dx%d (icons %dx%d apart): room %d; %d outside, %d sharing", sz, cx, cy, stepX, stepY, gridRoom(lw, cx, cy), out, sh)
			for _, f := range []float64{0.9, 0.8, 0.7} {
				if !tighten {
					break
				}
				tx, ty := int32(float64(cx)*f), int32(float64(cy)*f)
				setIconSpacing(list, tx, ty)
				ax, ay := iconSpacing(list)
				if lost() {
					return
				}
				out, sh := stats(ax, ay)
				logf("   spacing x%.1f -> %dx%d: room %d; %d outside, %d sharing", f, ax, ay, gridRoom(lw, ax, ay), out, sh)
			}
		}
		if mode == fvmIcon && size >= minIcon {
			comCall(fv, fvSetViewModeAndIconSize, fvmIcon, uintptr(size))
		}
		setIconSpacing(list, -1, -1)
	})
}

// iconSpacing reads the desktop grid's cell size, in pixels (0, 0 when the
// list does not answer).
func iconSpacing(list *deskList) (int32, int32) {
	r, _ := list.send(lvmGetItemSpacing, 0, 0)
	return int32(r & 0xffff), int32(r >> 16 & 0xffff)
}

// setIconSpacing sets the desktop grid's cell size in pixels; -1, -1 puts
// back the system's spacing. It lasts until Explorer redoes the view.
func setIconSpacing(list *deskList, cx, cy int32) {
	if _, ok := list.send(lvmSetIconSpacing, 0, uintptr(uint16(cx))|uintptr(uint16(cy))<<16); ok {
		list.send(lvmArrange, lvaDefault, 0)
	}
}

// desktopView returns the desktop's IFolderView2 (Explorer's own view of
// the desktop). Call it on the COM thread and release it.
func desktopView() (uintptr, error) {
	fv, view, err := desktopViews()
	if err != nil {
		return 0, err
	}
	comRelease(view)
	return fv, nil
}

// desktopViews returns the desktop's IFolderView2 and its IShellView. Call
// it on the COM thread, or on one of Launch's.
func desktopViews() (uintptr, uintptr, error) {
	// The calls here and on these go to Explorer and wait for it without
	// end: a desktop that does not take messages is not called. (One that
	// stops just after it took the probe still holds up the thread.)
	if !desktopAnswers() {
		return 0, 0, errors.New("the desktop does not respond")
	}
	var sw uintptr
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidShellWindows)), 0, clsctxAll, uintptr(unsafe.Pointer(&iidShellWindows)), uintptr(unsafe.Pointer(&sw))); int32(hr) < 0 || sw == 0 {
		return 0, 0, fmt.Errorf("ShellWindows: 0x%x", uint32(hr))
	}
	defer comRelease(sw)
	loc := variant{VT: 3} // VT_I4 = CSIDL_DESKTOP
	var empty variant
	var hwnd int32
	var disp uintptr
	if hr := comOut(sw, swFindWindowSW, uintptr(unsafe.Pointer(&loc)), uintptr(unsafe.Pointer(&empty)), swcDesktop, uintptr(unsafe.Pointer(&hwnd)), swfoNeedDispatch, uintptr(unsafe.Pointer(&disp))); int32(hr) < 0 || disp == 0 {
		return 0, 0, fmt.Errorf("no desktop window (0x%x)", uint32(hr))
	}
	defer comRelease(disp)
	var sp uintptr
	if hr := comOut(disp, 0, uintptr(unsafe.Pointer(&iidServiceProvider)), uintptr(unsafe.Pointer(&sp))); int32(hr) < 0 || sp == 0 {
		return 0, 0, errors.New("no service provider")
	}
	defer comRelease(sp)
	var browser uintptr
	if hr := comOut(sp, spQueryService, uintptr(unsafe.Pointer(&sidTopLevelBrowser)), uintptr(unsafe.Pointer(&iidShellBrowser)), uintptr(unsafe.Pointer(&browser))); int32(hr) < 0 || browser == 0 {
		return 0, 0, errors.New("no shell browser")
	}
	defer comRelease(browser)
	var view uintptr
	if hr := comOut(browser, sbQueryActiveShellView, uintptr(unsafe.Pointer(&view))); int32(hr) < 0 || view == 0 {
		return 0, 0, errors.New("no shell view")
	}
	var fv uintptr
	if hr := comOut(view, 0, uintptr(unsafe.Pointer(&iidFolderView2)), uintptr(unsafe.Pointer(&fv))); int32(hr) < 0 || fv == 0 {
		comRelease(view)
		return 0, 0, errors.New("no folder view")
	}
	return fv, view, nil
}

// DesktopLayout is how the desktop's icons were set up and placed.
type DesktopLayout struct {
	Mode    int32    `json:"mode"`
	Size    int32    `json:"size"`
	Spacing [2]int32 `json:"spacing"` // the icon grid's cell, pixels
	Flags   uint32   `json:"flags"`
	Items   [][]byte `json:"items"` // item IDs, relative to the desktop
	X       []int32  `json:"x"`
	Y       []int32  `json:"y"`
}

// pidlBytes copies an item ID list (SHITEMIDs ending with a zero size).
func pidlBytes(p uintptr) []byte {
	n := 0
	for {
		cb := int(*(*uint16)(unsafe.Pointer(p + uintptr(n))))
		if cb == 0 {
			break
		}
		n += cb
		if n > 64<<10 {
			return nil
		}
	}
	b := make([]byte, n+2)
	copy(b, unsafe.Slice((*byte)(unsafe.Pointer(p)), n+2))
	return b
}

// failed is the error of a call into Explorer, made for what, that came
// back with hr: nil when that HRESULT does not say it failed (what lies
// above its 32 bits does not count).
func failed(what string, hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	return fmt.Errorf("%s: 0x%x", what, uint32(hr))
}

// SnapshotDesktop records the desktop icons' size, grid spacing,
// arrangement settings and positions. It waits deskSnapWait for Explorer
// at most (see onCOMWithin). A setting Explorer does not tell fails it,
// rather than being recorded as nothing: with no snapshot, the icons are
// left as they are.
func SnapshotDesktop() (*DesktopLayout, error) {
	var l DesktopLayout
	var err error
	late := onCOMWithin(deskSnapWait, func() {
		fv, view, e := desktopViews()
		if e != nil {
			err = e
			return
		}
		defer comRelease(fv)
		defer comRelease(view)
		if err = failed("icon size", comOut(fv, fvGetViewModeAndIconSize, uintptr(unsafe.Pointer(&l.Mode)), uintptr(unsafe.Pointer(&l.Size)))); err != nil {
			return
		}
		if err = failed("folder flags", comOut(fv, fvGetCurrentFolderFlags, uintptr(unsafe.Pointer(&l.Flags)))); err != nil {
			return
		}
		if list := listOf(view); list != nil {
			l.Spacing[0], l.Spacing[1] = iconSpacing(list)
			if err = list.stuck(); err != nil {
				return
			}
		}
		err = eachIcon(fv, func(pidl uintptr, pt POINT) {
			if b := pidlBytes(pidl); b != nil {
				l.Items = append(l.Items, b)
				l.X = append(l.X, pt.X)
				l.Y = append(l.Y, pt.Y)
			}
		})
	})
	if late != nil {
		return nil, late
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// Restore puts the icons' size, settings, grid spacing and positions back.
// It waits deskWait for Explorer at most (see onCOMWithin), retries
// included. Explorer may be slow to answer just then (the display has just
// changed, or the PC has just started, and it lays the desktop out anew):
// when the icons have not answered in time and Explorer takes messages
// again a little later, all of it is done again (see retrySlow). The COM
// thread waits in between, so that an arranging for a phone that comes
// meanwhile is done after this, not undone by it. Icons that Explorer does
// not arrange by itself are placed once it has listed them all, as far as
// that can be told (see settleItems).
func (l *DesktopLayout) Restore() error {
	var err error
	late := onCOMWithin(deskWait, func() {
		err = retrySlow(restoreTries, restorePause, l.restore, desktopAnswers, time.Sleep)
	})
	if late != nil {
		return late
	}
	return err
}

// How many times in all Restore tries, and how long it waits before it
// tries again.
const (
	restoreTries = 3
	restorePause = 1500 * time.Millisecond
)

// retrySlow calls try up to tries times, for as long as it fails because
// Explorer is busy (errListSlow). After such a failure it waits pause, then
// asks answers whether Explorer takes messages again, and tries again only
// when it does: the list's wait (listWait) is too short to tell a busy
// Explorer from one that has just stopped responding (Windows has a program
// for not responding only once it has taken no messages for 5 seconds), and
// a try calls into Explorer in ways that wait for it without end (the
// desktop's objects, the view's window). When it does not answer, retrySlow
// returns errListHung and Explorer is not called again. Otherwise it
// returns what the last try did.
func retrySlow(tries int, pause time.Duration, try func() error, answers func() bool, sleep func(time.Duration)) error {
	for n := 1; ; n++ {
		err := try()
		if err == nil || n >= tries || !errors.Is(err, errListSlow) {
			return err
		}
		sleep(pause)
		if !answers() {
			return errListHung
		}
	}
}

// How often, and how many times at most, restore reads how many items the
// desktop has while it waits for Explorer to have listed them all (see
// settleItems): 3.9 seconds at most.
const (
	itemStep  = 300 * time.Millisecond
	itemReads = 14
)

// itemsNear reports whether the desktop's n items are about the want
// items a layout has places for: no more than a tenth fewer (two at
// least), as icons may have been deleted since the layout was taken, and
// one at least: a desktop that has listed none yet is near no layout with
// icons, however few (a layout whose icons have all been deleted since is
// then waited for to the last of settleItems' reads, which does no harm).
func itemsNear(n, want int32) bool {
	return n >= max(1, want-max(2, want/10))
}

// settleItems waits until the desktop's item count, as count reads it (-1:
// it could not be read), is the same twice running, step apart, and near
// want (itemsNear). Explorer lists the desktop's items a while after it
// has made the desktop (at logon, as the host starts), and an icon placed
// before it is in the list stays where Explorer puts it. It reads the
// count reads times at most, and reports whether it settled; the icons are
// placed either way.
func settleItems(want int32, reads int, step time.Duration, count func() int32, sleep func(time.Duration)) bool {
	last := int32(-1)
	for i := 0; i < reads; i++ {
		if i > 0 {
			sleep(step)
		}
		n := count()
		if n >= 0 && n == last && itemsNear(n, want) {
			return true
		}
		last = n
	}
	return false
}

// restore is one try of Restore's. Done again, it does the same. A step
// that Explorer turns down (its view still being made, as just after it
// started) fails it, and Restore with it: the caller keeps the layout and
// tries again later. Taken for done, the layout would be let go of with
// the icons still at a phone's size and arrangement.
func (l *DesktopLayout) restore() error {
	fv, view, err := desktopViews()
	if err != nil {
		return err
	}
	defer comRelease(fv)
	defer comRelease(view)
	// Mode 0 is no mode: a layout from a snapshot that could not read it
	// (before SnapshotDesktop checked that). The icons' size is left as it
	// is then, rather than asked of Explorer, which may turn it down every
	// time and keep the layout from ever being let go of.
	if l.Mode != 0 {
		if err := failed("icon size", comCall(fv, fvSetViewModeAndIconSize, uintptr(l.Mode), uintptr(l.Size))); err != nil {
			return err
		}
	}
	if list := listOf(view); list != nil {
		if l.Spacing[0] > 0 && l.Spacing[1] > 0 {
			setIconSpacing(list, l.Spacing[0], l.Spacing[1])
		} else {
			setIconSpacing(list, -1, -1)
		}
		if err := list.stuck(); err != nil {
			return err
		}
	}
	if err := failed("folder flags", comCall(fv, fvSetCurrentFolderFlags, fwfAutoArrange|fwfSnapToGrid, uintptr(l.Flags&(fwfAutoArrange|fwfSnapToGrid)))); err != nil {
		return err
	}
	if l.Flags&fwfAutoArrange != 0 || len(l.Items) == 0 {
		return nil // auto-arranged anyway
	}
	settleItems(int32(len(l.Items)), itemReads, itemStep, func() int32 {
		n := int32(-1)
		if hr := comOut(fv, fvItemCount, svgioAllView, uintptr(unsafe.Pointer(&n))); int32(hr) < 0 {
			return -1
		}
		return n
	}, time.Sleep)
	ptrs := make([]uintptr, len(l.Items))
	pts := make([]POINT, len(l.Items))
	for i, b := range l.Items {
		ptrs[i] = uintptr(unsafe.Pointer(&b[0]))
		pts[i] = POINT{l.X[i], l.Y[i]}
	}
	return failed("placing icons", comOut(fv, fvSelectAndPositionItems, uintptr(len(ptrs)), uintptr(unsafe.Pointer(&ptrs[0])), uintptr(unsafe.Pointer(&pts[0])), svsiPositionItem))
}

// minIcon is the smallest size the desktop's icons are given.
const minIcon = 16

// FitTrace, when set, hears each step FitDesktop takes (the selftest).
var FitTrace func(format string, a ...any)

func fitTrace(format string, a ...any) {
	if FitTrace != nil {
		FitTrace(format, a...)
	}
}

// largestFit finds the largest icon size from minIcon to maxSize at which
// n icons fit the work area, and the grid's cell at that size. grid(size)
// puts the icons at a size and returns the cell they then get: the costly
// step (Explorer draws every icon anew, and it shows), so sizes are not
// tried one after another. A cell is the icon plus a margin that stays the
// same, and px(size) says how many pixels across an icon of a size is:
// from the cell at one size that says which size should be the largest
// that fits, and the cell there says whether it is. start is the size the
// icons have now. When px is nil, or a cell is not what the one before let
// expect (px is then not believed any more), the sizes left are halved.
// The size found is one at which the icons do fit, by its cell as it was
// looked at; the next one up may fit too where Explorer's pixels differ
// by one from px.
//
// work and the cells are in the same pixels (the list's: see listSpace).
// It returns size 0 when not even minIcon fits; the icons are then at
// minIcon and cx, cy is their cell. Otherwise the icons are at the size
// returned.
func largestFit(n int32, work RECT, start, maxSize int32, px func(size int32) int32, grid func(size int32) (cx, cy int32)) (size, cx, cy int32) {
	fits := func(cx, cy int32) bool { return gridRoom(work, cx, cy) >= n }
	maxSize = max(maxSize, minIcon)
	good, bad := int32(minIcon-1), maxSize+1 // the largest size seen to fit, the smallest seen not to
	var gx, gy int32
	s := min(max(start, minIcon), maxSize)
	at := s
	var before, beforeCx int32 // the size looked at before this one, and its cell
	for {
		cx, cy = grid(s)
		at = s
		if before != 0 && px != nil {
			if miss := beforeCx + px(s) - px(before) - cx; miss < -1 || miss > 1 {
				px = nil
			}
		}
		before, beforeCx = s, cx
		if fits(cx, cy) {
			good, gx, gy = s, cx, cy
		} else {
			bad = s
		}
		if bad-good <= 1 {
			break
		}
		next := (good + bad) / 2
		if px != nil {
			next = 0
			for t := bad - 1; t > good; t-- {
				if d := px(t) - px(s); fits(cx+d, cy+d) {
					next = t
					break
				}
			}
			if next == 0 {
				if good >= minIcon {
					break // nothing larger is expected to fit
				}
				next = minIcon // nothing at all is expected to fit: the smallest says
			}
		}
		s = next
	}
	if good < minIcon {
		return 0, cx, cy // the last size looked at was minIcon
	}
	if at != good {
		gx, gy = grid(good)
	}
	return good, gx, gy
}

// spreadGrid widens a grid's cells so that the columns and rows the work
// area holds fill all of it, instead of leaving what is over at the right
// and at the bottom.
func spreadGrid(work RECT, cx, cy int32) (int32, int32) {
	if cx <= 0 || cy <= 0 || work.W() < cx || work.H() < cy {
		return cx, cy
	}
	sx, sy := work.W()/(work.W()/cx), work.H()/(work.H()/cy)
	if work.W()/sx != work.W()/cx || work.H()/sy != work.H()/cy {
		return cx, cy // (cells of a few pixels: not a desktop)
	}
	return sx, sy
}

// defaultGrid reads the cell the list gives icons of the size they have
// now, leaving the grid in use as it is: setting the spacing alone moves
// no icon, and the spacing in use is put back at once.
func defaultGrid(list *deskList) (cx, cy int32) {
	old, ok := list.send(lvmSetIconSpacing, 0, 0xffffffff)
	if !ok {
		return 0, 0
	}
	cx, cy = iconSpacing(list)
	list.send(lvmSetIconSpacing, 0, old&0xffffffff)
	return
}

// FitDesktop auto-arranges the desktop icons so that they all fit the work
// area and fill it: at the largest icon size up to maxSize at which they
// fit (any size, not only the ones Explorer's menu has), with the grid
// spread over the whole area. It says what it chose. Called again with
// nothing changed it leaves everything as it is.
//
// Explorer keeps the icon grid's spacing from before a display change (on
// a phone-sized screen that grid can be far too coarse: 141 px cells where
// 124 px suit the icons), so the spacing that goes with a size is asked
// for anew. Only when even the smallest icons would not fit is the grid
// tightened, down to 70%. Whether the icons fit is worked out in the
// list's own pixels (see listSpace) and then seen by where they lie: icons
// off the screen at a size that should hold them make it take the next
// size down, twice at most. It waits deskWait for Explorer at most (see
// onCOMWithin): an arranging not begun by then is not done later.
func FitDesktop(work RECT, maxSize int32) (string, error) {
	var out string
	var err error
	late := onCOMWithin(deskWait, func() {
		fv, view, e := desktopViews()
		if e != nil {
			err = e
			return
		}
		defer comRelease(fv)
		defer comRelease(view)
		list := listOf(view)
		var n, mode, cur int32
		comCall(fv, fvItemCount, svgioAllView, uintptr(unsafe.Pointer(&n)))
		comCall(fv, fvGetViewModeAndIconSize, uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&cur)))
		comCall(fv, fvSetCurrentFolderFlags, fwfAutoArrange|fwfSnapToGrid, fwfAutoArrange|fwfSnapToGrid)
		space := spaceOf(list)
		lw := space.toList(work)
		stale := ""
		if space.ratio() != 1 {
			stale = fmt.Sprintf("; the list is at %d dpi on a screen at %d", space.listDPI, space.screenDPI)
			fitTrace("the list is at %d dpi on a screen at %d: %dx%d of the screen are %dx%d for it", space.listDPI, space.screenDPI, work.W(), work.H(), lw.W(), lw.H())
		}
		spacing := func() (int32, int32) {
			if list != nil {
				return iconSpacing(list)
			}
			var sp POINT
			comCall(fv, fvGetSpacing, uintptr(unsafe.Pointer(&sp)))
			return sp.X, sp.Y
		}
		// Where the icons lie is read once, and again only after a step
		// here may have moved them: a read asks Explorer about every icon.
		var spots []POINT
		moved := true
		offScreen := func(cx, cy int32) int {
			if moved {
				spots, moved = iconSpots(fv), false
			}
			outside, _ := iconStats(spots, work, space.toScreen(cx), space.toScreen(cy))
			return outside
		}
		regrid := func(cx, cy int32) {
			setIconSpacing(list, cx, cy)
			moved = true
		}
		// lost ends the arranging once the list has stopped answering
		// (see deskList): nothing more is asked of Explorer (what it was
		// asked last may still be done), and err says why.
		lost := func() bool {
			err = list.stuck()
			return err != nil
		}
		done := func(what string, sz, cx, cy int32, how string) {
			out = fmt.Sprintf("%d icons %s size %d, grid %dx%d%s (room for %d, %d off screen%s)", n, what, sz, cx, cy, how, gridRoom(lw, cx, cy), offScreen(cx, cy), stale)
		}
		if maxSize < minIcon {
			maxSize = 48
		}
		maxSize = min(maxSize, 256)
		start := cur
		if mode != fvmIcon || cur < minIcon || cur > maxSize {
			start = min(48, maxSize)
		}
		// Whether the grid in use is the one that goes with the icons' size
		// (it is once a size has been set here).
		fresh := false
		grid := func(sz int32) (int32, int32) {
			if list.stuck() != nil {
				return 0, 0 // see lost
			}
			if !fresh && list != nil && mode == fvmIcon && sz == cur {
				// The size they have: nothing to change to see its grid.
				gx, gy := defaultGrid(list)
				fitTrace("size %d (as it is): cell %dx%d, room for %d", sz, gx, gy, gridRoom(lw, gx, gy))
				return gx, gy
			}
			fresh, moved = true, true
			comCall(fv, fvSetViewModeAndIconSize, fvmIcon, uintptr(sz))
			if list != nil {
				setIconSpacing(list, -1, -1)
			}
			gx, gy := spacing()
			fitTrace("size %d: cell %dx%d, room for %d", sz, gx, gy, gridRoom(lw, gx, gy))
			return gx, gy
		}
		for again := 0; ; again++ {
			size, cx, cy := largestFit(n, lw, start, maxSize, space.iconPx(), grid)
			if lost() {
				return
			}
			if size == 0 {
				if list != nil {
					for _, f := range []float64{0.9, 0.8, 0.7} {
						regrid(int32(float64(cx)*f), int32(float64(cy)*f))
						ax, ay := spacing()
						if lost() {
							return
						}
						if gridRoom(lw, ax, ay) >= n || f == 0.7 {
							done("fit, grid tightened, at", minIcon, ax, ay, "")
							return
						}
					}
				}
				done("do not all fit at", minIcon, cx, cy, "")
				return
			}
			if list == nil {
				done("fit at", size, cx, cy, "")
				return
			}
			// The grid spread over the whole area. When it is in use already
			// (this is a second look and nothing has changed) no icon is touched.
			sx, sy := spreadGrid(lw, cx, cy)
			how := ""
			if sx != cx || sy != cy {
				how = fmt.Sprintf(" spread from %dx%d", cx, cy)
			}
			if ax, ay := spacing(); ax != sx || ay != sy {
				fitTrace("grid %dx%d in use, %dx%d wanted", ax, ay, sx, sy)
				regrid(sx, sy)
			} else if outside := offScreen(ax, ay); outside > 0 {
				// The grid wanted, but icons lie where another screen had room.
				fitTrace("%d icons off screen on the grid wanted: arranged anew", outside)
				list.send(lvmArrange, lvaDefault, 0)
				moved = true
			}
			ax, ay := spacing()
			if lost() {
				return
			}
			if outside := offScreen(ax, ay); ax != sx || ay != sy || outside > 0 {
				// Not as worked out: the grid that goes with the size, as it comes.
				fitTrace("spread grid: %dx%d in use, %d icons off screen; back to %dx%d", ax, ay, outside, cx, cy)
				regrid(-1, -1)
				ax, ay = spacing()
				if lost() {
					return
				}
				how = ""
			}
			if outside := offScreen(ax, ay); outside > 0 && size > minIcon && again < 2 {
				// The list holds fewer than its grid says: the next size down.
				fitTrace("size %d: %d icons off screen with room for %d: trying smaller", size, outside, gridRoom(lw, ax, ay))
				maxSize, start = size-1, size-1
				continue
			}
			done("fit at", size, ax, ay, how)
			return
		}
	})
	if late != nil {
		return "", late
	}
	return out, err
}

// Save writes the layout to a file, to be restored after a crash (whole:
// see writeFileWhole).
func (l *DesktopLayout) Save(path string) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return writeFileWhole(path, b)
}

// LoadDesktopLayout reads a layout written by Save.
func LoadDesktopLayout(path string) (*DesktopLayout, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l DesktopLayout
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	if len(l.X) != len(l.Items) || len(l.Y) != len(l.Items) {
		return nil, errors.New("bad layout file")
	}
	return &l, nil
}
