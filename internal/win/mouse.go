//go:build windows

package win

import (
	"errors"
	"sync"
	"unsafe"
)

// Mouse injection for the phone's touchpad mode, and the pointer's shape and
// position so the phone can draw its own pointer without waiting for video.

type mouseInput struct {
	Type      uint32
	_         uint32
	Dx, Dy    int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
}

type cursorInfo struct {
	CbSize  uint32
	Flags   uint32
	HCursor uintptr
	Pt      POINT
}

func init() {
	if unsafe.Sizeof(mouseInput{}) != 40 || unsafe.Sizeof(cursorInfo{}) != 24 {
		panic("win: mouse struct layout mismatch")
	}
}

const (
	inputMouse = 0

	mouseeventfMove        = 0x0001
	mouseeventfLeftDown    = 0x0002
	mouseeventfLeftUp      = 0x0004
	mouseeventfRightDown   = 0x0008
	mouseeventfRightUp     = 0x0010
	mouseeventfMiddleDown  = 0x0020
	mouseeventfMiddleUp    = 0x0040
	mouseeventfWheel       = 0x0800
	mouseeventfHWheel      = 0x1000
	mouseeventfVirtualDesk = 0x4000
	mouseeventfAbsolute    = 0x8000

	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	smSwapButton      = 23

	cursorShowing = 0x1
)

var (
	pGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	pGetCursorInfo    = user32.NewProc("GetCursorInfo")
	pLoadCursorW      = user32.NewProc("LoadCursorW")
)

func metric(i int) int32 {
	r, _, _ := pGetSystemMetrics.Call(uintptr(i))
	return int32(r)
}

func sendMouse(in ...mouseInput) error {
	if len(in) == 0 {
		return nil
	}
	r, _, e := pSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(mouseInput{}))
	if int(r) != len(in) {
		return lastErr(e)
	}
	return nil
}

// norm maps desktop pixel p of a virtual-desktop axis starting at origin with
// size n to the 0..65535 scale, aiming at the pixel's centre so either of
// Windows' rounding rules lands on it.
func norm(p, origin, n int32) int32 {
	v := (int64(2*(p-origin)+1)*65536 + int64(n)) / int64(2*n)
	if v < 0 {
		v = 0
	} else if v > 65535 {
		v = 65535
	}
	return int32(v)
}

// MouseMove puts the pointer on desktop pixel (x, y).
func MouseMove(x, y int32) error {
	vx, vy, vw, vh := metric(smXVirtualScreen), metric(smYVirtualScreen), metric(smCXVirtualScreen), metric(smCYVirtualScreen)
	if vw <= 0 || vh <= 0 {
		return errors.New("no desktop")
	}
	return sendMouse(mouseInput{Type: inputMouse, Dx: norm(x, vx, vw), Dy: norm(y, vy, vh),
		Flags: mouseeventfMove | mouseeventfAbsolute | mouseeventfVirtualDesk})
}

// MouseButton presses or releases a button: "l", "r" or "m". It honours
// Windows' swapped-buttons setting, so "l" is always the primary button.
func MouseButton(button string, down bool) error {
	if metric(smSwapButton) != 0 {
		switch button {
		case "l":
			button = "r"
		case "r":
			button = "l"
		}
	}
	var f uint32
	switch button {
	case "l":
		f = mouseeventfLeftUp
		if down {
			f = mouseeventfLeftDown
		}
	case "r":
		f = mouseeventfRightUp
		if down {
			f = mouseeventfRightDown
		}
	case "m":
		f = mouseeventfMiddleUp
		if down {
			f = mouseeventfMiddleDown
		}
	default:
		return errors.New("unknown button " + button)
	}
	return sendMouse(mouseInput{Type: inputMouse, Flags: f})
}

// MouseWheel scrolls by dy (positive: up) and dx (positive: right) in wheel
// units; 120 is one notch, smaller steps scroll smoothly where apps allow.
func MouseWheel(dy, dx int32) error {
	var in []mouseInput
	if dy != 0 {
		in = append(in, mouseInput{Type: inputMouse, MouseData: uint32(dy), Flags: mouseeventfWheel})
	}
	if dx != 0 {
		in = append(in, mouseInput{Type: inputMouse, MouseData: uint32(dx), Flags: mouseeventfHWheel})
	}
	return sendMouse(in...)
}

// WheelNotches sends n whole wheel notches of the given sign (positive: up)
// in one go, so the app receives them back to back.
func WheelNotches(up bool, n int) error {
	d := int32(120)
	if !up {
		d = -120
	}
	in := make([]mouseInput, 0, n)
	for i := 0; i < n; i++ {
		in = append(in, mouseInput{Type: inputMouse, MouseData: uint32(d), Flags: mouseeventfWheel})
	}
	return sendMouse(in...)
}

// HoldModifiers presses the given modifier keys and returns a function that
// releases them.
func HoldModifiers(mods []string) func() {
	var vks []uint16
	var in []input
	for _, m := range mods {
		if vk, ok := vkOf(m); ok {
			vks = append(vks, vk)
			in = append(in, keyEvents(vk, false)...)
		}
	}
	_ = sendInputs(in)
	return func() {
		var up []input
		for i := len(vks) - 1; i >= 0; i-- {
			up = append(up, keyEvents(vks[i], true)...)
		}
		_ = sendInputs(up)
	}
}

var (
	cursorOnce  sync.Once
	cursorNames map[uintptr]string
)

func loadCursorNames() {
	ids := map[uintptr]string{
		32512: "arrow", 32513: "ibeam", 32514: "wait", 32515: "cross", 32516: "up",
		32642: "nwse", 32643: "nesw", 32644: "we", 32645: "ns", 32646: "move",
		32648: "no", 32649: "hand", 32650: "busy", 32651: "help", 32671: "pin", 32672: "person",
	}
	cursorNames = map[uintptr]string{}
	for id, name := range ids {
		if h, _, _ := pLoadCursorW.Call(0, id); h != 0 {
			cursorNames[h] = name
		}
	}
}

// Cursor reports the pointer's shape ("arrow", "ibeam", "hand", "wait",
// "busy", "we", "ns", "nwse", "nesw", "move", "no", "cross", "help", "up",
// "pin", "person"; app-specific pointers report "arrow"), whether Windows
// shows it, and where it is on the desktop.
func Cursor() (shape string, visible bool, x, y int32) {
	cursorOnce.Do(loadCursorNames)
	ci := cursorInfo{CbSize: uint32(unsafe.Sizeof(cursorInfo{}))}
	if r, _, _ := pGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci))); r == 0 {
		return "arrow", true, 0, 0
	}
	shape = cursorNames[ci.HCursor]
	if shape == "" {
		shape = "arrow"
	}
	return shape, ci.Flags&cursorShowing != 0 && ci.HCursor != 0, ci.Pt.X, ci.Pt.Y
}
