//go:build windows

package win

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Keeping the display on while a phone watches it.
//
// Windows turns the display off when nobody has touched the PC for a while
// (15 minutes here), and a phone that only watches does not count as
// touching. A display that is off is still composed, but only about four
// times a second (measured: a new picture every 261 ms, whatever changes on
// screen), so a session that watches a long job would turn into a slide
// show until the first tap.

var (
	pPowerCreateRequest      = kernel32.NewProc("PowerCreateRequest")
	pPowerSetRequest         = kernel32.NewProc("PowerSetRequest")
	pPowerClearRequest       = kernel32.NewProc("PowerClearRequest")
	pSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
	displayRequest           struct {
		sync.Mutex
		h  windows.Handle
		on bool
	}
)

// reasonContext is REASON_CONTEXT with a simple reason string.
type reasonContext struct {
	Version uint32
	Flags   uint32
	Reason  *uint16
	_       [16]byte
}

func init() {
	if unsafe.Sizeof(reasonContext{}) != 32 {
		panic("win: REASON_CONTEXT layout mismatch")
	}
}

const (
	powerRequestContextSimpleString = 0x1
	powerRequestDisplayRequired     = 0
	esDisplayRequired               = 0x2
)

// KeepDisplayOn asks Windows to keep the display on (and turns it on if it
// is off), or takes the request back.
func KeepDisplayOn(on bool) {
	displayRequest.Lock()
	defer displayRequest.Unlock()
	if on == displayRequest.on {
		if on {
			// Once more: this also wakes a display that went off meanwhile.
			pSetThreadExecutionState.Call(esDisplayRequired)
		}
		return
	}
	if displayRequest.h == 0 {
		rc := reasonContext{Flags: powerRequestContextSimpleString, Reason: utf16z("a phone is showing this screen (palmdesk)")}
		h, _, _ := pPowerCreateRequest.Call(uintptr(unsafe.Pointer(&rc)))
		if h == 0 || h == ^uintptr(0) {
			return
		}
		displayRequest.h = windows.Handle(h)
	}
	if on {
		pPowerSetRequest.Call(uintptr(displayRequest.h), powerRequestDisplayRequired)
		pSetThreadExecutionState.Call(esDisplayRequired) // resets the idle timer: an off display comes on
	} else {
		pPowerClearRequest.Call(uintptr(displayRequest.h), powerRequestDisplayRequired)
	}
	displayRequest.on = on
}
