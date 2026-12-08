//go:build windows

// wheelwatch writes down every mouse-wheel input this PC gets and where it
// came from: a device (a remote-desktop program's virtual mouse, a real mouse) or injected
// input (palmdesk's host and anything else using SendInput: these have no
// device). It only listens (raw input): nothing is held up or changed.
//
//	wheelwatch LOGFILE [SECONDS]   listen (default 1800 s, or until LOGFILE.stop exists)
//	wheelwatch sum LOGFILE         what a log holds, gesture by gesture
//
// For each gesture (inputs of one source less than 400 ms apart) it says how
// many notches came, how far apart, and what Claude Code's wheel rule makes
// of them (see internal/host/scroll.go: ccWheel).
package main

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	pRegisterClassEx   = user32.NewProc("RegisterClassExW")
	pCreateWindowEx    = user32.NewProc("CreateWindowExW")
	pDefWindowProc     = user32.NewProc("DefWindowProcW")
	pGetMessage        = user32.NewProc("GetMessageW")
	pDispatchMessage   = user32.NewProc("DispatchMessageW")
	pPostQuitMessage   = user32.NewProc("PostQuitMessage")
	pSetTimer          = user32.NewProc("SetTimer")
	pRegisterRawInput  = user32.NewProc("RegisterRawInputDevices")
	pGetRawInputData   = user32.NewProc("GetRawInputData")
	pGetRawInputDevice = user32.NewProc("GetRawInputDeviceInfoW")
	pGetCursorPos      = user32.NewProc("GetCursorPos")
	pWindowFromPoint   = user32.NewProc("WindowFromPoint")
	pGetAncestor       = user32.NewProc("GetAncestor")
	pGetClassName      = user32.NewProc("GetClassNameW")
	pGetModuleHandle   = kernel32.NewProc("GetModuleHandleW")
	pQPC               = kernel32.NewProc("QueryPerformanceCounter")
	pQPF               = kernel32.NewProc("QueryPerformanceFrequency")
)

const (
	wmInput = 0x00FF
	wmTimer = 0x0113

	ridInput      = 0x10000003
	ridiName      = 0x20000007
	ridevSink     = 0x00000100
	rimMouse      = 0
	rimHID        = 2
	riMouseWheel  = 0x0400
	riMouseHWheel = 0x0800

	gestureGap = 400 * time.Millisecond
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

type msg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	X, Y    int32
	Private uint32
}

type rawDevice struct {
	UsagePage uint16
	Usage     uint16
	Flags     uint32
	Target    uintptr
}

// event is one wheel input.
type event struct {
	at    time.Duration // since the start
	horiz bool
	delta int
	dev   int
}

var (
	qpc0, qpcFreq int64
	started       time.Time
	out           *bufio.Writer
	outFile       *os.File
	stopFile      string
	deadline      time.Duration
	devs          = map[uintptr]int{}
	devNames      []string
	open          = map[int]*gesture{} // unfinished gestures, by source
	touches       = map[int]int{}      // touch reports since the last tick, by source
)

func now() time.Duration {
	var c int64
	pQPC.Call(uintptr(unsafe.Pointer(&c)))
	return time.Duration((c - qpc0) * 1000000 / qpcFreq * 1000)
}

func className(h uintptr) string {
	if h == 0 {
		return "-"
	}
	var b [128]uint16
	n, _, _ := pGetClassName.Call(h, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	return syscall.UTF16ToString(b[:n])
}

// under names the top-level window under the pointer.
func under() string {
	var pt struct{ X, Y int32 }
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	h, _, _ := pWindowFromPoint.Call(uintptr(uint32(pt.X)) | uintptr(uint32(pt.Y))<<32)
	if h == 0 {
		return "-"
	}
	root, _, _ := pGetAncestor.Call(h, 2)
	return className(root)
}

// devOf gives a source its number; 0 is injected input.
func devOf(h uintptr) int {
	if n, ok := devs[h]; ok {
		return n
	}
	name := "injected (no device)"
	if h != 0 {
		var b [512]uint16
		size := uint32(len(b))
		pGetRawInputDevice.Call(h, ridiName, uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)))
		name = syscall.UTF16ToString(b[:])
	}
	n := len(devNames)
	devs[h] = n
	devNames = append(devNames, name)
	fmt.Fprintf(out, "D\t%d\t%s\n", n, name)
	return n
}

func wndProc(hwnd uintptr, m uint32, wp, lp uintptr) uintptr {
	switch m {
	case wmInput:
		at := now()
		var b [4096]byte
		size := uint32(len(b))
		n, _, _ := pGetRawInputData.Call(lp, ridInput, uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 24)
		if int32(n) >= 24 {
			typ := *(*uint32)(unsafe.Pointer(&b[0]))
			h := *(*uintptr)(unsafe.Pointer(&b[8]))
			switch typ {
			case rimMouse:
				flags := *(*uint16)(unsafe.Pointer(&b[28]))
				data := int(*(*int16)(unsafe.Pointer(&b[30])))
				extra := *(*uint32)(unsafe.Pointer(&b[44]))
				if flags&(riMouseWheel|riMouseHWheel) != 0 {
					d := devOf(h)
					k := "v"
					if flags&riMouseHWheel != 0 {
						k = "h"
					}
					g := open[d]
					if g == nil {
						fmt.Fprintf(out, "C\t%d\t%s\t%s\n", at.Microseconds(), started.Add(at).Format("15:04:05.000"), under())
					}
					fmt.Fprintf(out, "W\t%d\t%s\t%d\t%d\t%x\n", at.Microseconds(), k, data, d, extra)
					out.Flush()
					note(event{at: at, horiz: k == "h", delta: data, dev: d})
				}
			case rimHID:
				touches[devOf(h)]++
			}
		}
	case wmTimer:
		at := now()
		flush(at, false)
		for d, n := range touches {
			fmt.Fprintf(out, "T\t%d\t%d\t%d\n", at.Microseconds(), d, n)
			fmt.Printf("%s  touch reports: %d from source %d\n", started.Add(at).Format("15:04:05.0"), n, d)
			delete(touches, d)
		}
		out.Flush()
		_, err := os.Stat(stopFile)
		if err == nil || at > deadline {
			flush(at, true)
			out.Flush()
			pPostQuitMessage.Call(0)
		}
	}
	r, _, _ := pDefWindowProc.Call(hwnd, uintptr(m), wp, lp)
	return r
}

// gesture is a run of wheel inputs from one source.
type gesture struct {
	ev []event
}

func note(e event) {
	g := open[e.dev]
	if g != nil && e.at-g.ev[len(g.ev)-1].at >= gestureGap {
		report(g)
		g = nil
	}
	if g == nil {
		g = &gesture{}
		open[e.dev] = g
	}
	g.ev = append(g.ev, e)
}

// flush reports the gestures that are over.
func flush(at time.Duration, all bool) {
	for d, g := range open {
		if all || at-g.ev[len(g.ev)-1].at >= gestureGap {
			report(g)
			delete(open, d)
		}
	}
}

// ccRows is Claude Code's wheel rule (2.1.x on Windows), as in
// internal/host/scroll.go: what each notch of a run scrolls.
type ccRows struct {
	at         float64 // ms
	mult, frac float64
	dir        int
	any        bool
}

func (c *ccRows) rows(dir int, t float64) float64 {
	f := t - c.at
	same := c.any && dir == c.dir
	c.at, c.dir, c.any = t, dir, true
	if same && f < 5 {
		return 1
	}
	if !same || f > 500 {
		c.mult, c.frac = 3, 0
	} else {
		ne := math.Pow(0.5, f/150)
		top := 36.0
		if f >= 80 {
			top = 3
		}
		c.mult = math.Min(top, 1+(c.mult-1)*ne+7*ne)
	}
	x := c.mult + c.frac
	r := math.Floor(x)
	c.frac = x - r
	return r
}

func report(g *gesture) {
	if len(g.ev) == 0 {
		return
	}
	first, last := g.ev[0], g.ev[len(g.ev)-1]
	var units, absUnits int
	var gaps, per []string
	var cc ccRows
	rows := 0.0
	acc := 0 // Windows Terminal passes whole notches on, and keeps the rest
	for i, e := range g.ev {
		units += e.delta
		if e.delta < 0 {
			absUnits -= e.delta
		} else {
			absUnits += e.delta
		}
		if i > 0 {
			gaps = append(gaps, strconv.FormatFloat(float64((e.at-g.ev[i-1].at).Microseconds())/1000, 'f', 0, 64))
		}
		if e.horiz {
			continue
		}
		acc += e.delta
		if acc >= 120 || acc <= -120 {
			dir := 1
			if acc < 0 {
				dir = -1
			}
			acc = 0
			r := cc.rows(dir, float64(e.at.Microseconds())/1000)
			rows += float64(dir) * r
			per = append(per, strconv.Itoa(int(r)))
		}
	}
	dur := last.at - first.at
	rate := 0.0
	if dur > 0 {
		rate = float64(len(g.ev)-1) / dur.Seconds()
	}
	fmt.Printf("%s  source %d: %d inputs, %.1f notches (%+d units) in %d ms (%.0f a second); gaps ms: %s; Claude Code: %+.0f rows (%s)\n",
		started.Add(first.at).Format("15:04:05.000"), first.dev, len(g.ev), float64(absUnits)/120, units, dur.Milliseconds(), rate,
		strings.Join(gaps, " "), rows, strings.Join(per, " "))
}

// sum prints what a log holds.
func sum(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), "\t")
		switch p[0] {
		case "S":
			if len(p) > 1 {
				started, _ = time.ParseInLocation("2006-01-02 15:04:05.000", p[1], time.Local)
			}
		case "D":
			if len(p) > 2 {
				fmt.Printf("source %s: %s\n", p[1], p[2])
			}
		case "C":
			if len(p) > 3 {
				fmt.Printf("%s  under the pointer: %s\n", p[2], p[3])
			}
		case "T":
			if len(p) > 3 {
				us, _ := strconv.ParseInt(p[1], 10, 64)
				fmt.Printf("%s  touch reports: %s from source %s\n", started.Add(time.Duration(us)*time.Microsecond).Format("15:04:05.0"), p[3], p[2])
			}
		case "W":
			if len(p) < 5 {
				continue
			}
			us, _ := strconv.ParseInt(p[1], 10, 64)
			d, _ := strconv.Atoi(p[3])
			dev, _ := strconv.Atoi(p[4])
			note(event{at: time.Duration(us) * time.Microsecond, horiz: p[2] == "h", delta: d, dev: dev})
		}
	}
	flush(0, true)
	return sc.Err()
}

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "sum" {
		if err := sum(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: wheelwatch LOGFILE [SECONDS] | wheelwatch sum LOGFILE")
		os.Exit(2)
	}
	secs := 1800
	if len(os.Args) >= 3 {
		if n, err := strconv.Atoi(os.Args[2]); err == nil && n > 0 {
			secs = n
		}
	}
	deadline = time.Duration(secs) * time.Second
	stopFile = os.Args[1] + ".stop"
	_ = os.Remove(stopFile)
	f, err := os.Create(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	outFile = f
	out = bufio.NewWriter(f)

	runtime.LockOSThread()
	pQPF.Call(uintptr(unsafe.Pointer(&qpcFreq)))
	pQPC.Call(uintptr(unsafe.Pointer(&qpc0)))
	started = time.Now()
	fmt.Fprintf(out, "S\t%s\n", started.Format("2006-01-02 15:04:05.000"))

	inst, _, _ := pGetModuleHandle.Call(0)
	name, _ := syscall.UTF16PtrFromString("palmdesk-wheelwatch")
	wc := wndClassEx{WndProc: syscall.NewCallback(wndProc), Instance: inst, ClassName: name}
	wc.Size = uint32(unsafe.Sizeof(wc))
	if a, _, err := pRegisterClassEx.Call(uintptr(unsafe.Pointer(&wc))); a == 0 {
		fmt.Fprintln(os.Stderr, "RegisterClassEx:", err)
		os.Exit(1)
	}
	hwnd, _, err := pCreateWindowEx.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(name)), 0, 0, 0, 0, 0, ^uintptr(2), 0, inst, 0)
	if hwnd == 0 {
		fmt.Fprintln(os.Stderr, "CreateWindowEx:", err)
		os.Exit(1)
	}
	// The mouse (wheel), and touch screens (to see a scroll that comes as touch).
	rd := []rawDevice{
		{UsagePage: 1, Usage: 2, Flags: ridevSink, Target: hwnd},
		{UsagePage: 0x0D, Usage: 4, Flags: ridevSink, Target: hwnd},
	}
	if ok, _, err := pRegisterRawInput.Call(uintptr(unsafe.Pointer(&rd[0])), uintptr(len(rd)), unsafe.Sizeof(rd[0])); ok == 0 {
		fmt.Fprintln(os.Stderr, "RegisterRawInputDevices:", err)
		os.Exit(1)
	}
	pSetTimer.Call(hwnd, 1, 200, 0)
	fmt.Printf("listening for %d s (create %s to end)\n", secs, stopFile)
	out.Flush()

	var m msg
	for {
		r, _, _ := pGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pDispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
	out.Flush()
	outFile.Close()
	for i, n := range devNames {
		fmt.Printf("source %d: %s\n", i, n)
	}
	fmt.Println("ended")
}
