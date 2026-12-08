//go:build windows

package win

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Window is a top-level application window.
type Window struct {
	ID    uint64 `json:"id"`
	Title string `json:"title"`
	Exe   string `json:"exe"`
}

type windowPlacement struct {
	Length           uint32
	Flags            uint32
	ShowCmd          uint32
	PtMinPosition    POINT
	PtMaxPosition    POINT
	RcNormalPosition RECT
	RcDevice         RECT
}

const (
	gwOwner        = 4
	gwlExStyle     = ^uintptr(19) // -20
	wsExToolWindow = 0x80
	wsExNoActivate = 0x08000000
	dwmwaCloaked   = 14
	swRestore      = 9
	swMaximize     = 3
	swShow         = 5
	swpNoZOrder    = 0x4
	swpNoActivate  = 0x10
	monitorNearest = 2
)

var skipClasses = map[string]bool{
	"Progman": true, "WorkerW": true, "Shell_TrayWnd": true, "Shell_SecondaryTrayWnd": true,
	"Windows.UI.Core.CoreWindow": true, "XamlExplorerHostIslandWindow": true,
}

// One callback for EnumWindows, made once (see monEnumCB in display.go for
// why), collecting into a variable its lock guards.
var (
	winEnumMu sync.Mutex
	winEnumTo []Window
	winEnumCB = sync.OnceValue(func() uintptr {
		self := uint32(windows.GetCurrentProcessId())
		return syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
			if v, _, _ := pIsWindowVisible.Call(hwnd); v == 0 {
				return 1
			}
			if o, _, _ := pGetWindow.Call(hwnd, gwOwner); o != 0 {
				return 1
			}
			ex, _, _ := pGetWindowLongPtrW.Call(hwnd, gwlExStyle)
			if ex&wsExToolWindow != 0 || ex&wsExNoActivate != 0 {
				return 1
			}
			var cloaked uint32
			pDwmGetWindowAttribute.Call(hwnd, dwmwaCloaked, uintptr(unsafe.Pointer(&cloaked)), 4)
			if cloaked != 0 {
				return 1
			}
			cls := make([]uint16, 256)
			pGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&cls[0])), 256)
			if skipClasses[str16(cls)] {
				return 1
			}
			title := windowText(hwnd)
			if title == "" {
				return 1
			}
			var pid uint32
			pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid == self {
				return 1
			}
			winEnumTo = append(winEnumTo, Window{ID: uint64(hwnd), Title: title, Exe: processName(pid)})
			return 1
		})
	})
)

// TopWindows lists visible application windows in z-order (topmost first).
func TopWindows() []Window {
	winEnumMu.Lock()
	defer winEnumMu.Unlock()
	winEnumTo = nil
	pEnumWindows.Call(winEnumCB(), 0)
	out := winEnumTo
	winEnumTo = nil
	return out
}

func windowText(hwnd uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+1)
	pGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return str16(buf)
}

func processName(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(str16(buf[:n])), ".exe")
}

// Showing, moving or raising another program's window waits until that
// program has done it, for as long as it is busy: a phone that tapped a busy
// window's card held up the whole control channel. So the calls below hand
// the change to the program, to make when it next looks at its messages,
// and leave a window alone that Windows sees as not responding (one that
// has not looked at them for 5 s), saying so.
var (
	pShowWindowAsync     = user32.NewProc("ShowWindowAsync")
	pIsHungAppWindow     = user32.NewProc("IsHungAppWindow")
	pSendMessageTimeoutW = user32.NewProc("SendMessageTimeoutW")

	// ErrWindowGone: the window has been closed.
	ErrWindowGone = errors.New("the window is gone")
	// ErrWindowHung: the window's program is not responding; nothing was
	// done to the window.
	ErrWindowHung = errors.New("the window is not responding")
)

const (
	hwndTop                 = 0
	swpAsyncWindowPos       = 0x4000
	wpfAsyncWindowPlacement = 0x4
)

// windowReady says whether a window can be handed a change.
func windowReady(hwnd uintptr) error {
	if ok, _, _ := pIsWindow.Call(hwnd); ok == 0 {
		return ErrWindowGone
	}
	if hung, _, _ := pIsHungAppWindow.Call(hwnd); hung != 0 {
		return ErrWindowHung
	}
	return nil
}

// showAsync hands a window a change of its show state (cmd: SW_…).
func showAsync(hwnd, cmd uintptr) error {
	if err := windowReady(hwnd); err != nil {
		return err
	}
	pShowWindowAsync.Call(hwnd, cmd)
	return nil
}

// Placements remembers where windows were before being moved, so they can be
// put back. It is safe for concurrent use; its lock is never held while a
// window is changed.
type Placements struct {
	mu    sync.Mutex
	saved map[uintptr]windowPlacement
	order []uintptr
}

func NewPlacements() *Placements { return &Placements{saved: map[uintptr]windowPlacement{}} }

// MoveToMonitor maximizes a window on the given monitor and focuses it,
// remembering its original placement the first time. It does not wait for
// the window's program; a window that is not responding is left alone
// (ErrWindowHung), and a closed one is reported (ErrWindowGone).
func (p *Placements) MoveToMonitor(id uint64, mon Monitor) error {
	hwnd := uintptr(id)
	if err := windowReady(hwnd); err != nil {
		return err
	}
	// The placement as the system keeps it: reading it waits for nobody.
	wp := windowPlacement{Length: uint32(unsafe.Sizeof(windowPlacement{}))}
	got, _, _ := pGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp)))
	p.mu.Lock()
	if _, done := p.saved[hwnd]; !done && got != 0 {
		p.saved[hwnd] = wp
		p.order = append(p.order, hwnd)
	}
	p.mu.Unlock()
	// The program takes these in the order they are handed to it.
	if cur, _, _ := pMonitorFromWindow.Call(hwnd, monitorNearest); cur != mon.Handle {
		pShowWindowAsync.Call(hwnd, swRestore)
		w := mon.Work
		pSetWindowPos.Call(hwnd, 0, uintptr(w.Left), uintptr(w.Top), uintptr(w.W()), uintptr(w.H()), swpNoZOrder|swpNoActivate|swpAsyncWindowPos)
	}
	pShowWindowAsync.Call(hwnd, swMaximize)
	Focus(hwnd)
	return nil
}

// RestoreAll puts every moved window back where it was, but for windows
// whose programs are not responding.
func (p *Placements) RestoreAll() {
	p.mu.Lock()
	order, saved := p.order, p.saved
	p.saved, p.order = map[uintptr]windowPlacement{}, nil
	p.mu.Unlock()
	for i := len(order) - 1; i >= 0; i-- {
		hwnd := order[i]
		if windowReady(hwnd) != nil {
			continue
		}
		wp := saved[hwnd]
		wp.Flags |= wpfAsyncWindowPlacement
		pSetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp)))
	}
}

// Focus brings a window to the foreground despite the foreground lock,
// without waiting for its program, nor for the one in the foreground where
// that can be helped.
func Focus(hwnd uintptr) {
	// AttachThreadInput ties input state to this OS thread: stay on it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fg, _, _ := pGetForegroundWindow.Call()
	if fg == hwnd {
		return
	}
	// Any input this process injects lets it take the foreground. Use a key
	// no app knows (0xE8 is unassigned): an Alt tap, the usual trick, puts
	// modern apps into menu-key mode and the next letter typed opens a menu.
	_ = sendInputs([]input{
		{Type: inputKeyboard, Ki: keybdInput{Vk: 0xE8}},
		{Type: inputKeyboard, Ki: keybdInput{Vk: 0xE8, Flags: keyeventfKeyUp}},
	})
	// To the top, as BringWindowToTop does, but without waiting.
	pSetWindowPos.Call(hwnd, hwndTop, 0, 0, 0, 0, swpNoMove|swpNoSize|swpAsyncWindowPos)
	// With an input state of its own, this thread hands the window's
	// program and the foreground one each their part, and waits for neither.
	if ok, _, _ := pSetForegroundWindow.Call(hwnd); ok != 0 {
		return
	}
	// Refused all the same: once more sharing the foreground thread's input
	// state. This thread then deactivates the foreground window itself,
	// waiting for its program: so only when that program answers just now,
	// and not for a window of the foreground thread's own (SetWindowPos
	// above has that thread bring it up and activate it).
	fgThread, _, _ := pGetWindowThreadProcessId.Call(fg, 0)
	thread, _, _ := pGetWindowThreadProcessId.Call(hwnd, 0)
	self, _, _ := pGetCurrentThreadId.Call()
	if fgThread == 0 || fgThread == self || fgThread == thread || !answers(fg) {
		return
	}
	pAttachThreadInput.Call(self, fgThread, 1)
	defer pAttachThreadInput.Call(self, fgThread, 0)
	pSetForegroundWindow.Call(hwnd)
}

// answers reports whether a window's program takes a message within 100 ms
// (at once: no, when Windows sees it as not responding).
func answers(hwnd uintptr) bool {
	const wmNull, smtoBlock, smtoAbortIfHung, ms = 0, 0x1, 0x2, 100
	r, _, _ := pSendMessageTimeoutW.Call(hwnd, wmNull, 0, 0, smtoBlock|smtoAbortIfHung, ms, 0)
	return r != 0
}

type guiThreadInfo struct {
	CbSize        uint32
	Flags         uint32
	HwndActive    uintptr
	HwndFocus     uintptr
	HwndCapture   uintptr
	HwndMenuOwner uintptr
	HwndMoveSize  uintptr
	HwndCaret     uintptr
	RcCaret       RECT
}

var (
	pGetGUIThreadInfo = user32.NewProc("GetGUIThreadInfo")
	pClientToScreen   = user32.NewProc("ClientToScreen")
)

// CaretRect returns the text caret of the foreground window in desktop
// coordinates, when the app uses the system caret.
func CaretRect() (RECT, bool) {
	fg, _, _ := pGetForegroundWindow.Call()
	if fg == 0 {
		return RECT{}, false
	}
	tid, _, _ := pGetWindowThreadProcessId.Call(fg, 0)
	gti := guiThreadInfo{CbSize: uint32(unsafe.Sizeof(guiThreadInfo{}))}
	if r, _, _ := pGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&gti))); r == 0 || gti.HwndCaret == 0 {
		return RECT{}, false
	}
	if gti.RcCaret.Bottom <= gti.RcCaret.Top {
		return RECT{}, false
	}
	tl := POINT{gti.RcCaret.Left, gti.RcCaret.Top}
	br := POINT{gti.RcCaret.Right, gti.RcCaret.Bottom}
	pClientToScreen.Call(gti.HwndCaret, uintptr(unsafe.Pointer(&tl)))
	pClientToScreen.Call(gti.HwndCaret, uintptr(unsafe.Pointer(&br)))
	return RECT{tl.X, tl.Y, br.X, br.Y}, true
}

// ForegroundWindow returns the current foreground window.
func ForegroundWindow() uint64 {
	h, _, _ := pGetForegroundWindow.Call()
	return uint64(h)
}

// WindowMonitor returns the monitor a window is on.
func WindowMonitor(id uint64) uintptr {
	m, _, _ := pMonitorFromWindow.Call(uintptr(id), monitorNearest)
	return m
}
