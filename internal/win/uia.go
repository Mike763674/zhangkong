//go:build windows

package win

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// UI Automation, for "the PC wants the keyboard": when focus lands in a
// text field, the phone shows its own keyboard.

var (
	clsidCUIAutomation  = windows.GUID{Data1: 0xff48dba4, Data2: 0x60ef, Data3: 0x4201, Data4: [8]byte{0xaa, 0x87, 0x54, 0x10, 0x3e, 0xef, 0x59, 0x4e}}
	clsidCUIAutomation8 = windows.GUID{Data1: 0xe22ad333, Data2: 0xb25f, Data3: 0x460c, Data4: [8]byte{0x83, 0xd0, 0x05, 0x81, 0x10, 0x73, 0x95, 0xc9}}
	iidIUIAutomation    = windows.GUID{Data1: 0x30cbe57d, Data2: 0xd9d0, Data3: 0x452a, Data4: [8]byte{0xab, 0x13, 0x7a, 0xc5, 0xac, 0x48, 0x25, 0xee}}
	iidIUIAutomation2   = windows.GUID{Data1: 0x34723aff, Data2: 0x0c9d, Data3: 0x49d0, Data4: [8]byte{0x98, 0x96, 0x7a, 0xb5, 0x2d, 0xf8, 0xcd, 0x8a}}

	oleaut32      = windows.NewLazySystemDLL("oleaut32.dll")
	pVariantClear = oleaut32.NewProc("VariantClear")
)

// UI Automation runs on a thread of its own (uiaCOM) with an IUIAutomation
// made there, so that an app slow to answer it holds up nothing else (app
// lists, icons, the desktop's icons). It gives up on an app sooner than by
// default (2 s for an element, 20 s for each answer about it: what an app
// that hangs costs every call). A caller waits at most uiaWait and counts
// a later answer as unknown. As it only reads, a call still running after
// uiaStuck is left to its thread; the next thread makes an IUIAutomation of
// its own.
const (
	uiaConnectionTimeout  = 500  // ms an app has to give an element (the focused one, the one at a point)
	uiaTransactionTimeout = 1500 // ms it has for each answer about one
	uiaWait               = 2 * time.Second
	uiaStuck              = 10 * time.Second
)

var uiaCOM = &comWorker{name: "UI Automation", stuck: uiaStuck, most: 4, start: comEnter, open: newUIA, stop: uiaLeave, jobs: make(chan *comJob)}

// newUIA makes an IUIAutomation on the calling thread: a CUIAutomation8
// with the timeouts above, or a CUIAutomation where there is none (before
// Windows 8). 0: neither could be made.
func newUIA() uintptr {
	const clsctxInprocServer = 1
	var p uintptr
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidCUIAutomation8)), 0, clsctxInprocServer, uintptr(unsafe.Pointer(&iidIUIAutomation2)), uintptr(unsafe.Pointer(&p))); int32(hr) >= 0 && p != 0 {
		// An IUIAutomation2 is an IUIAutomation too.
		comCall(p, iuia2PutConnectionTimeout, uiaConnectionTimeout)
		comCall(p, iuia2PutTransactionTimeout, uiaTransactionTimeout)
		return p
	}
	if hr, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidCUIAutomation)), 0, clsctxInprocServer, uintptr(unsafe.Pointer(&iidIUIAutomation)), uintptr(unsafe.Pointer(&p))); int32(hr) < 0 {
		return 0
	}
	return p
}

// uiaLeave lets go of a UI Automation thread's IUIAutomation, and of COM,
// when the thread ends.
func uiaLeave(u uintptr) {
	comRelease(u)
	comLeave(0)
}

// onUIA runs fn on the UI Automation thread with its IUIAutomation (0 when
// there is none) and waits for it at most uiaWait. It reports whether fn
// finished; when not (the app asked is slow or hangs), the answer is
// unknown, and what fn sets is not to be read, as it may still be running.
func onUIA(fn func(u uintptr)) bool {
	return uiaCOM.call(uiaWait, fn)
}

const (
	uiaEditControl     = 50004
	uiaDocumentControl = 50030
	uiaComboBox        = 50003
	uiaTextControl     = 50020

	uiaIsValuePatternAvailable = 30043
	uiaValueIsReadOnly         = 30046

	uiaTextPatternID  = 10014
	uiaTextPattern2ID = 10024

	// IUIAutomation(2) and IUIAutomationElement vtable slots.
	iuiaGetRootElement            = 5
	iuiaGetFocusedElement         = 8
	iuia2PutConnectionTimeout     = 61
	iuia2PutTransactionTimeout    = 63
	ielGetCurrentPropertyValue    = 10
	ielGetCurrentPatternAs        = 14
	ielCurrentControlType         = 21
	ielCurrentHasKeyboardFocus    = 26
	ielCurrentIsKeyboardFocusable = 27
	ielCurrentIsEnabled           = 28
	ielCurrentIsPassword          = 35
	ielCurrentBoundingRect        = 43
)

// variant is an OLE VARIANT (24 bytes on 64-bit Windows).
type variant struct {
	VT  uint16
	_   [3]uint16
	Val [2]uint64
}

func init() {
	if unsafe.Sizeof(variant{}) != 24 {
		panic("win: VARIANT layout mismatch")
	}
}

// elBool reads a boolean UI Automation property; ok is false when the
// element does not report it.
func elBool(el uintptr, prop int) (val, ok bool) {
	var v variant
	if hr := comCall(el, ielGetCurrentPropertyValue, uintptr(prop), uintptr(unsafe.Pointer(&v))); int32(hr) < 0 {
		return false, false
	}
	defer pVariantClear.Call(uintptr(unsafe.Pointer(&v)))
	if v.VT != 11 { // VT_BOOL
		return false, false
	}
	return uint16(v.Val[0]) != 0, true
}

var (
	iidTextPattern  = windows.GUID{Data1: 0x32eba289, Data2: 0x3583, Data3: 0x42c9, Data4: [8]byte{0x9c, 0x59, 0x3b, 0x6d, 0x9a, 0x1e, 0x9b, 0x6a}}
	iidTextPattern2 = windows.GUID{Data1: 0x506a921a, Data2: 0xfcc9, Data3: 0x409f, Data4: [8]byte{0xb2, 0x3b, 0x37, 0xeb, 0x74, 0x10, 0x68, 0x72}}

	pSafeArrayGetLBound    = oleaut32.NewProc("SafeArrayGetLBound")
	pSafeArrayGetUBound    = oleaut32.NewProc("SafeArrayGetUBound")
	pSafeArrayAccessData   = oleaut32.NewProc("SafeArrayAccessData")
	pSafeArrayUnaccessData = oleaut32.NewProc("SafeArrayUnaccessData")
	pSafeArrayDestroy      = oleaut32.NewProc("SafeArrayDestroy")
)

const (
	// IUIAutomationTextPattern(2) and IUIAutomationTextRange(Array) slots.
	itpGetSelection      = 5
	itp2GetCaretRange    = 10
	itraLength           = 3
	itraGetElement       = 4
	itrExpandToEnclosing = 6
	itrGetBoundingRects  = 10
	textUnitLine         = 3
	textUnitCharacter    = 0
)

// rangeRect returns the last rectangle a text range covers on screen, after
// growing it to the given unit (a caret is an empty range).
func rangeRect(rng uintptr, unit uintptr) (RECT, bool) {
	comCall(rng, itrExpandToEnclosing, unit)
	var sa uintptr
	if hr := comCall(rng, itrGetBoundingRects, uintptr(unsafe.Pointer(&sa))); int32(hr) < 0 || sa == 0 {
		return RECT{}, false
	}
	defer pSafeArrayDestroy.Call(sa)
	var lo, hi int32
	pSafeArrayGetLBound.Call(sa, 1, uintptr(unsafe.Pointer(&lo)))
	pSafeArrayGetUBound.Call(sa, 1, uintptr(unsafe.Pointer(&hi)))
	n := int(hi - lo + 1)
	if n < 4 {
		return RECT{}, false
	}
	var p uintptr
	if hr, _, _ := pSafeArrayAccessData.Call(sa, uintptr(unsafe.Pointer(&p))); int32(hr) < 0 || p == 0 {
		return RECT{}, false
	}
	defer pSafeArrayUnaccessData.Call(sa)
	d := unsafe.Slice((*float64)(unsafe.Pointer(p)), n) // left, top, width, height per rectangle
	i := (n/4 - 1) * 4
	r := RECT{int32(d[i]), int32(d[i+1]), int32(d[i] + d[i+2]), int32(d[i+1] + d[i+3])}
	return r, r.Bottom > r.Top
}

// textCaret finds where typing happens in an element through its text
// pattern: the caret's line (or the end of the selection). Modern apps
// (WinUI, browsers) have no system caret, so this is how their caret is
// found.
func textCaret(el uintptr) (RECT, bool) {
	var tp2 uintptr
	if hr := comCall(el, ielGetCurrentPatternAs, uiaTextPattern2ID, uintptr(unsafe.Pointer(&iidTextPattern2)), uintptr(unsafe.Pointer(&tp2))); int32(hr) >= 0 && tp2 != 0 {
		defer comRelease(tp2)
		var active int32
		var rng uintptr
		if hr := comCall(tp2, itp2GetCaretRange, uintptr(unsafe.Pointer(&active)), uintptr(unsafe.Pointer(&rng))); int32(hr) >= 0 && rng != 0 {
			defer comRelease(rng)
			if r, ok := rangeRect(rng, textUnitCharacter); ok {
				return r, true
			}
			if r, ok := rangeRect(rng, textUnitLine); ok {
				return r, true
			}
		}
	}
	var tp uintptr
	if hr := comCall(el, ielGetCurrentPatternAs, uiaTextPatternID, uintptr(unsafe.Pointer(&iidTextPattern)), uintptr(unsafe.Pointer(&tp))); int32(hr) < 0 || tp == 0 {
		return RECT{}, false
	}
	defer comRelease(tp)
	var arr uintptr
	if hr := comCall(tp, itpGetSelection, uintptr(unsafe.Pointer(&arr))); int32(hr) < 0 || arr == 0 {
		return RECT{}, false
	}
	defer comRelease(arr)
	var n int32
	comCall(arr, itraLength, uintptr(unsafe.Pointer(&n)))
	if n <= 0 {
		return RECT{}, false
	}
	var rng uintptr
	if hr := comCall(arr, itraGetElement, uintptr(n-1), uintptr(unsafe.Pointer(&rng))); int32(hr) < 0 || rng == 0 {
		return RECT{}, false
	}
	defer comRelease(rng)
	if r, ok := rangeRect(rng, textUnitCharacter); ok {
		return r, true
	}
	return rangeRect(rng, textUnitLine)
}

// FocusInfo describes the element that has keyboard focus.
type FocusInfo struct {
	Editable bool
	Password bool
	Terminal bool
	Rect     RECT // the field
	Window   RECT // the terminal's window (terminals only)
	Caret    RECT // where typing happens, when known
	HasCaret bool
	Type     int32
}

var terminalClasses = map[string]bool{"ConsoleWindowClass": true, "CASCADIA_HOSTING_WINDOW_CLASS": true, "mintty": true, "PuTTY": true}

// FocusedElement reports whether keyboard focus is in a text field, and
// where that field is on the desktop.
//
// A field counts when it is an enabled edit box that is not read-only, a
// document or combo box whose value is writable, or a document with a text
// caret in it (Word); a whole web page is a document too, but read-only, so
// clicking a page does not count. Console windows always count.
func FocusedElement() (FocusInfo, bool) {
	var f FocusInfo
	ok := false
	if !onUIA(func(u uintptr) {
		if u == 0 {
			return
		}
		var el uintptr
		if hr := comCall(u, iuiaGetFocusedElement, uintptr(unsafe.Pointer(&el))); int32(hr) < 0 || el == 0 {
			return
		}
		defer comRelease(el)
		var ct int32
		if hr := comCall(el, ielCurrentControlType, uintptr(unsafe.Pointer(&ct))); int32(hr) < 0 {
			return // gone, or its app does not answer: each question more would wait for it again
		}
		var enabled, password, focusable int32
		comCall(el, ielCurrentIsEnabled, uintptr(unsafe.Pointer(&enabled)))
		comCall(el, ielCurrentIsPassword, uintptr(unsafe.Pointer(&password)))
		comCall(el, ielCurrentIsKeyboardFocusable, uintptr(unsafe.Pointer(&focusable)))
		var r RECT // the COM API returns a plain RECT
		comCall(el, ielCurrentBoundingRect, uintptr(unsafe.Pointer(&r)))
		hasValue, _ := elBool(el, uiaIsValuePatternAvailable)
		readOnly := false
		if hasValue {
			readOnly, _ = elBool(el, uiaValueIsReadOnly)
		}
		on := enabled != 0
		switch ct {
		case uiaEditControl:
			f.Editable = on && !readOnly
		case uiaDocumentControl, uiaComboBox:
			f.Editable = on && hasValue && !readOnly
		}
		f.Type = ct
		f.Password = password != 0
		f.Rect = r
		ok = true
		if c, has := textCaret(el); has && c.Bottom > r.Top-4 && c.Top < r.Bottom+4 {
			f.Caret, f.HasCaret = c, true
		}
		if !f.Editable && on && (ct == uiaDocumentControl || ct == uiaTextControl) && focusable != 0 {
			if c, has := CaretRect(); has && c.Left >= r.Left && c.Right <= r.Right && c.Top >= r.Top && c.Bottom <= r.Bottom {
				f.Editable = true
			}
		}
	}) {
		return FocusInfo{}, false // not known in time
	}
	if !ok {
		return f, false
	}
	if fg, _, _ := pGetForegroundWindow.Call(); fg != 0 {
		cls := make([]uint16, 256)
		pGetClassNameW.Call(fg, uintptr(unsafe.Pointer(&cls[0])), 256)
		var wr RECT
		if terminalClasses[str16(cls)] {
			if r, _, _ := pGetWindowRect.Call(fg, uintptr(unsafe.Pointer(&wr))); r != 0 {
				// The text area counts, not a tab or button around it.
				ea := int64(f.Rect.W()) * int64(f.Rect.H())
				wa := int64(wr.W()) * int64(wr.H())
				if wa > 0 && ea*4 >= wa {
					f.Editable, f.Terminal, f.Window = true, true, wr
				}
			}
		}
	}
	return f, true
}

// RootElementType returns the desktop element's control type, a cheap
// self-test of the UI Automation calls (a pane is 50033).
func RootElementType() int32 {
	var ct int32 = -1
	if !onUIA(func(u uintptr) {
		if u == 0 {
			return
		}
		var el uintptr
		if hr := comCall(u, iuiaGetRootElement, uintptr(unsafe.Pointer(&el))); int32(hr) < 0 || el == 0 {
			return
		}
		defer comRelease(el)
		comCall(el, ielCurrentControlType, uintptr(unsafe.Pointer(&ct)))
	}) {
		return -1
	}
	return ct
}
