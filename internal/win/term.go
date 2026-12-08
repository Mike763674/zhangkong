//go:build windows

package win

import (
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Reading a terminal's screen through UI Automation, so a click can be
// judged by what is on the row it landed on, and the wheel can be paced by
// the terminal's rows.

const (
	iuiaElementFromPoint = 7

	itpRangeFromPoint   = 3
	itpGetVisibleRanges = 6
	itpDocumentRange    = 7
	itrCompareEndpoints = 5
	itrGetText          = 12

	endpointStart = 0
	endpointEnd   = 1

	uiaClassNameProperty = 30012

	spiGetWheelScrollLines = 0x0068
	gaRoot                 = 2
)

var (
	pSysFreeString        = oleaut32.NewProc("SysFreeString")
	pWindowFromPoint      = user32.NewProc("WindowFromPoint")
	pGetAncestor          = user32.NewProc("GetAncestor")
	pSystemParametersInfo = user32.NewProc("SystemParametersInfoW")
)

// TermRow is one row of a terminal's screen.
type TermRow struct {
	Text string
	Rect RECT
}

// packPoint passes a POINT by value, as the 64-bit calling convention does.
func packPoint(x, y int32) uintptr {
	return uintptr(uint32(x)) | uintptr(uint32(y))<<32
}

// bstr turns a BSTR into a string and frees it.
func bstr(b uintptr) string {
	if b == 0 {
		return ""
	}
	defer pSysFreeString.Call(b)
	return bstrText(b)
}

func bstrText(b uintptr) string {
	n := *(*uint32)(unsafe.Pointer(b - 4)) / 2
	return windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(b)), n))
}

func rangeText(rng uintptr, max int) string {
	var b uintptr
	if hr := comCall(rng, itrGetText, uintptr(max), uintptr(unsafe.Pointer(&b))); int32(hr) < 0 {
		return ""
	}
	return bstr(b)
}

// rangeRects returns every rectangle a text range covers (one per line).
func rangeRects(rng uintptr) []RECT {
	var sa uintptr
	if hr := comCall(rng, itrGetBoundingRects, uintptr(unsafe.Pointer(&sa))); int32(hr) < 0 || sa == 0 {
		return nil
	}
	defer pSafeArrayDestroy.Call(sa)
	var lo, hi int32
	pSafeArrayGetLBound.Call(sa, 1, uintptr(unsafe.Pointer(&lo)))
	pSafeArrayGetUBound.Call(sa, 1, uintptr(unsafe.Pointer(&hi)))
	n := int(hi - lo + 1)
	if n < 4 {
		return nil
	}
	var p uintptr
	if hr, _, _ := pSafeArrayAccessData.Call(sa, uintptr(unsafe.Pointer(&p))); int32(hr) < 0 || p == 0 {
		return nil
	}
	defer pSafeArrayUnaccessData.Call(sa)
	d := unsafe.Slice((*float64)(unsafe.Pointer(p)), n)
	out := make([]RECT, 0, n/4)
	for i := 0; i+3 < n; i += 4 {
		out = append(out, RECT{int32(d[i]), int32(d[i+1]), int32(d[i] + d[i+2]), int32(d[i+1] + d[i+3])})
	}
	return out
}

func elString(el uintptr, prop int) string {
	var v variant
	if hr := comCall(el, ielGetCurrentPropertyValue, uintptr(prop), uintptr(unsafe.Pointer(&v))); int32(hr) < 0 {
		return ""
	}
	defer pVariantClear.Call(uintptr(unsafe.Pointer(&v)))
	if v.VT != 8 || v.Val[0] == 0 { // VT_BSTR
		return ""
	}
	return bstrText(uintptr(v.Val[0]))
}

func textPatternOf(el uintptr) uintptr {
	var tp uintptr
	if hr := comCall(el, ielGetCurrentPatternAs, uiaTextPatternID, uintptr(unsafe.Pointer(&iidTextPattern)), uintptr(unsafe.Pointer(&tp))); int32(hr) < 0 {
		return 0
	}
	return tp
}

// rowTextAt reads the one row of text at a rectangle's left middle.
func rowTextAt(tp uintptr, r RECT) string {
	var rng uintptr
	if hr := comCall(tp, itpRangeFromPoint, packPoint(r.Left+2, (r.Top+r.Bottom)/2), uintptr(unsafe.Pointer(&rng))); int32(hr) < 0 || rng == 0 {
		return ""
	}
	defer comRelease(rng)
	comCall(rng, itrExpandToEnclosing, textUnitLine)
	return strings.TrimRight(rangeText(rng, 4096), "\r\n")
}

// visibleRows reads the rows a text pattern has on screen, top to bottom,
// and the ranges they came in (the caller releases those).
func visibleRows(tp uintptr, withText bool) (rows []TermRow, ranges []uintptr) {
	var arr uintptr
	if hr := comCall(tp, itpGetVisibleRanges, uintptr(unsafe.Pointer(&arr))); int32(hr) < 0 || arr == 0 {
		return nil, nil
	}
	defer comRelease(arr)
	var n int32
	comCall(arr, itraLength, uintptr(unsafe.Pointer(&n)))
	for i := int32(0); i < n && i < 500; i++ {
		var rng uintptr
		if hr := comCall(arr, itraGetElement, uintptr(i), uintptr(unsafe.Pointer(&rng))); int32(hr) < 0 || rng == 0 {
			continue
		}
		ranges = append(ranges, rng)
		rects := rangeRects(rng)
		if !withText {
			for _, r := range rects {
				rows = append(rows, TermRow{Rect: r})
			}
			continue
		}
		lines := strings.Split(strings.ReplaceAll(rangeText(rng, 1<<20), "\r\n", "\n"), "\n")
		if len(lines) == len(rects)+1 && lines[len(lines)-1] == "" {
			lines = lines[:len(rects)]
		}
		if len(lines) == len(rects) {
			for k, r := range rects {
				rows = append(rows, TermRow{lines[k], r})
			}
			continue
		}
		// A row that wraps into the next comes without a line break:
		// read each row on its own.
		for _, r := range rects {
			rows = append(rows, TermRow{rowTextAt(tp, r), r})
		}
	}
	return rows, ranges
}

// FocusedTermRows reads the rows on the screen of the focused element (a
// terminal), and where its caret is.
func FocusedTermRows() (rows []TermRow, caret RECT, hasCaret bool) {
	// Set by the call only, which may still run after a time-out.
	var rs []TermRow
	var c RECT
	var has bool
	if !onUIA(func(u uintptr) {
		if u == 0 {
			return
		}
		var el uintptr
		if hr := comCall(u, iuiaGetFocusedElement, uintptr(unsafe.Pointer(&el))); int32(hr) < 0 || el == 0 {
			return
		}
		defer comRelease(el)
		c, has = textCaret(el)
		tp := textPatternOf(el)
		if tp == 0 {
			return
		}
		defer comRelease(tp)
		var ranges []uintptr
		rs, ranges = visibleRows(tp, true)
		for _, r := range ranges {
			comRelease(r)
		}
	}) {
		return nil, RECT{}, false
	}
	return rs, c, has
}

// ScrollTarget is how the window under a point takes the mouse wheel.
type ScrollTarget struct {
	Terminal bool   // a console window: Windows Terminal, the classic console
	App      bool   // a full-screen program in the terminal (Claude Code, vim, less) takes the wheel, not the terminal's history
	RowH     int32  // height of a text row, in desktop pixels (0: unknown)
	Lines    int    // rows the terminal's history scrolls per notch
	Class    string // the window's class
	// Touch: a web page in a browser (Chromium's page area, not its tabs
	// or toolbar), which a touch drag scrolls 1:1 with native inertia,
	// where the wheel lags behind its own smooth-scroll animation.
	Touch bool
	Exe   string // the program's file name, for the log (pages only)
	Page  RECT   // the page's area on the desktop (pages only)
}

// pageClass is the window Chromium (Chrome, Edge, and apps built on it)
// shows a web page's area in.
const pageClass = "Chrome_RenderWidgetHostHWND"

// wheelPages are Chromium-based programs that scroll their pages
// themselves on the wheel (at once, no animation) and run terminals in
// them, which take only the wheel: code editors.
var wheelPages = map[string]bool{"code.exe": true, "code - insiders.exe": true, "cursor.exe": true, "windsurf.exe": true, "vscodium.exe": true, "trae.exe": true, "kiro.exe": true, "hyper.exe": true, "tabby.exe": true}

func wheelLines() int {
	var n uint32
	if r, _, _ := pSystemParametersInfo.Call(spiGetWheelScrollLines, 0, uintptr(unsafe.Pointer(&n)), 0); r == 0 || n == 0 || n > 100 {
		return 3 // the default; also for "a page at a time"
	}
	return int(n)
}

// ScrollTargetAt finds out what the wheel would scroll at desktop pixel
// (x, y). A terminal shows either its own history, which it scrolls by
// rows, or a full-screen program on its alternate screen (the whole
// document is what is on screen), which gets the wheel itself.
func ScrollTargetAt(x, y int32) ScrollTarget {
	var t ScrollTarget
	h, _, _ := pWindowFromPoint.Call(packPoint(x, y))
	if h == 0 {
		return t
	}
	root, _, _ := pGetAncestor.Call(h, gaRoot)
	if root == 0 {
		root = h
	}
	cls := make([]uint16, 256)
	pGetClassNameW.Call(root, uintptr(unsafe.Pointer(&cls[0])), 256)
	t.Class = str16(cls)
	if !terminalClasses[t.Class] {
		if h != root {
			pGetClassNameW.Call(h, uintptr(unsafe.Pointer(&cls[0])), 256)
			if str16(cls) == pageClass {
				p := WindowExePath(uint64(root))
				t.Exe = strings.ToLower(p[strings.LastIndexAny(p, `\/`)+1:])
				t.Touch = !wheelPages[t.Exe]
				pGetWindowRect.Call(h, uintptr(unsafe.Pointer(&t.Page)))
			}
		}
		return t
	}
	t.Terminal = true
	t.Lines = wheelLines()
	// The call sets these, not t: it may still run after a time-out, when t
	// goes back as it is (row height and full-screen program unknown).
	var rowH int32
	var app bool
	if !onUIA(func(u uintptr) {
		if u == 0 {
			return
		}
		var el uintptr
		if hr := comCall(u, iuiaElementFromPoint, packPoint(x, y), uintptr(unsafe.Pointer(&el))); int32(hr) < 0 || el == 0 {
			return
		}
		defer comRelease(el)
		tp := textPatternOf(el)
		if tp == 0 {
			return
		}
		defer comRelease(tp)
		rows, ranges := visibleRows(tp, false)
		defer func() {
			for _, r := range ranges {
				comRelease(r)
			}
		}()
		if len(rows) == 0 || len(ranges) == 0 {
			return
		}
		hs := make([]int, 0, len(rows))
		for _, r := range rows {
			if hh := int(r.Rect.H()); hh > 0 {
				hs = append(hs, hh)
			}
		}
		if len(hs) == 0 {
			return
		}
		sort.Ints(hs)
		rowH = int32(hs[len(hs)/2])
		var doc uintptr
		if hr := comCall(tp, itpDocumentRange, uintptr(unsafe.Pointer(&doc))); int32(hr) < 0 || doc == 0 {
			return
		}
		defer comRelease(doc)
		var startCmp, endCmp int32
		comCall(doc, itrCompareEndpoints, endpointStart, ranges[0], endpointStart, uintptr(unsafe.Pointer(&startCmp)))
		comCall(doc, itrCompareEndpoints, endpointEnd, ranges[len(ranges)-1], endpointEnd, uintptr(unsafe.Pointer(&endCmp)))
		app = startCmp >= 0 && endCmp <= 0
	}) {
		return t
	}
	t.RowH, t.App = rowH, app
	return t
}

// TopRowAt reads the top row on screen of the text at desktop pixel (x, y)
// (for self-tests: how far a terminal scrolled).
func TopRowAt(x, y int32) string {
	var s string
	if !onUIA(func(u uintptr) {
		if u == 0 {
			return
		}
		var el uintptr
		if hr := comCall(u, iuiaElementFromPoint, packPoint(x, y), uintptr(unsafe.Pointer(&el))); int32(hr) < 0 || el == 0 {
			return
		}
		defer comRelease(el)
		tp := textPatternOf(el)
		if tp == 0 {
			return
		}
		defer comRelease(tp)
		rows, ranges := visibleRows(tp, true)
		for _, r := range ranges {
			comRelease(r)
		}
		if len(rows) > 0 {
			s = strings.TrimRight(rows[0].Text, " ")
		}
	}) {
		return ""
	}
	return s
}

// WindowRectOf returns a top-level window's rectangle on the desktop.
func WindowRectOf(id uint64) (RECT, bool) {
	var r RECT
	ok, _, _ := pGetWindowRect.Call(uintptr(id), uintptr(unsafe.Pointer(&r)))
	return r, ok != 0
}

// TermDiag prints what UI Automation sees of the focused element's text:
// the visible rows with their rectangles, and the caret. Read-only.
func TermDiag(logf func(string, ...any)) {
	if fg, _, _ := pGetForegroundWindow.Call(); fg != 0 {
		cls := make([]uint16, 256)
		pGetClassNameW.Call(fg, uintptr(unsafe.Pointer(&cls[0])), 256)
		var wr RECT
		pGetWindowRect.Call(fg, uintptr(unsafe.Pointer(&wr)))
		logf("foreground: class %q rect %v", str16(cls), wr)
	}
	_, _, cx, cy := Cursor()
	logf("wheel target under the pointer (%d,%d): %+v", cx, cy, ScrollTargetAt(cx, cy))
	rows, caret, has := FocusedTermRows()
	logf("caret %v (%v), %d rows", caret, has, len(rows))
	for k, r := range rows {
		t := []rune(strings.TrimRight(r.Text, " "))
		if len(t) > 100 {
			t = append(t[:100], '…')
		}
		logf("%3d %v %q", k, r.Rect, string(t))
	}
}
