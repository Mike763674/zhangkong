//go:build windows

// Command palmdesk-host is the Windows side of palmdesk: it keeps the PC
// reachable from the paired phone, shows a phone-sized virtual monitor while
// connected, streams it and applies the phone's mouse, touch and typing.
//
//	palmdesk-host                 run the host (default)
//	palmdesk-host id              print this PC's ID (for the server's hosts file), offline
//	palmdesk-host pair            open a pairing code on the running host
//	palmdesk-host status          show the running host's state
//	palmdesk-host disconnect      end the current phone session
//	palmdesk-host phones          list paired phones
//	palmdesk-host forget ID       unpair a phone (ID or its first 6+ characters)
//	palmdesk-host install-driver DIR   install the virtual display driver from DIR
//	palmdesk-host displays        list displays and monitors
//	palmdesk-host probe [SECONDS] capture the primary monitor and report timing
//	palmdesk-host selftest [clipboard|mouse]   check the Windows pieces without a phone
//	palmdesk-host test-display W H SCALE SECONDS
//
// The control commands talk to the running host and need an administrator
// prompt (the token they use is readable by administrators only), as does
// id (the key it reads is too).
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"palmdesk/internal/capture"
	"palmdesk/internal/host"
	"palmdesk/internal/proto"
	"palmdesk/internal/win"
)

func main() {
	win.SetDPIAware()
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if cmd != "run" {
		attachConsole()
	}
	switch cmd {
	case "run":
		run()
	case "id":
		id, err := hostID(filepath.Join(host.DataDir, "host.key"))
		if err != nil {
			fatal(err.Error())
		}
		fmt.Println(id)
	case "pair":
		control(http.MethodPost, "/pair")
	case "status":
		control(http.MethodGet, "/status")
	case "disconnect":
		control(http.MethodPost, "/disconnect")
	case "router-check": // has the connected phone try whether this PC's own IPv6 address can be reached from where it is
		control(http.MethodPost, "/reach")
	case "phones":
		control(http.MethodGet, "/phones")
	case "test-loss": // test-loss SHARE [on|off|auto] [SECONDS]: throws away that share of the session's video packets (0.05 = 5%), every packet sent twice or not
		if len(os.Args) < 3 {
			fatal("usage: test-loss SHARE [on|off|auto] [SECONDS]")
		}
		twice, secs := "auto", "60"
		if len(os.Args) > 3 {
			twice = os.Args[3]
		}
		if len(os.Args) > 4 {
			secs = os.Args[4]
		}
		control(http.MethodPost, "/test-loss?drop="+url.QueryEscape(os.Args[2])+"&twice="+url.QueryEscape(twice)+"&for="+url.QueryEscape(secs))
	case "forget":
		if len(os.Args) < 3 {
			fatal("usage: forget PHONE-ID")
		}
		control(http.MethodPost, "/forget?id="+url.QueryEscape(os.Args[2]))
	case "install-driver":
		if len(os.Args) < 3 {
			fatal("usage: install-driver DIR")
		}
		installDriver(os.Args[2])
	case "displays":
		for _, d := range win.Displays() {
			fmt.Printf("%-14s attached=%-5v primary=%-5v %-32s %s\n", d.Name, d.Attached, d.Primary, d.Adapter, d.DeviceID)
		}
		for _, m := range win.Monitors() {
			where := "not among the adapters' outputs"
			if a, o, ok := win.DXGIOutputOf(m.Handle); ok {
				where = fmt.Sprintf("adapter %d output %d", a, o)
			}
			fmt.Printf("monitor %-14s %v work %v primary=%v handle=%#x %s\n", m.Device, m.Rect, m.Work, m.Primary, m.Handle, where)
		}
	case "probe": // probe [SECS] [h265]
		secs := 3
		if len(os.Args) > 2 {
			secs, _ = strconv.Atoi(os.Args[2])
		}
		probe(secs, len(os.Args) > 3 && os.Args[3] == capture.CodecH265)
	case "test-display":
		testDisplay(os.Args[2:])
	case "selftest": // checks the shell/COM pieces without a phone
		what := ""
		if len(os.Args) > 2 {
			what = os.Args[2]
		}
		selftest(what)
	case "make-primary": // make-primary DEVICE W H [DETACH...]
		if len(os.Args) < 5 {
			fatal("usage: make-primary DEVICE W H [DETACH...]")
		}
		w, _ := strconv.Atoi(os.Args[3])
		h, _ := strconv.Atoi(os.Args[4])
		if err := win.MakePrimary(os.Args[2], w, h, 0, os.Args[5:]...); err != nil {
			fatal(err.Error())
		}
		fmt.Println("ok")
	default:
		fatal("unknown command " + cmd)
	}
}

// attachConsole lets the windowless (GUI subsystem) build print to the
// terminal that launched a CLI subcommand. Output that is already
// redirected (a pipe or a file) stays where it is.
func attachConsole() {
	if h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil && h != 0 && h != windows.InvalidHandle {
		if t, err := windows.GetFileType(h); err == nil && (t == windows.FILE_TYPE_PIPE || t == windows.FILE_TYPE_DISK) {
			return
		}
	}
	const attachParentProcess = ^uintptr(0)
	r, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole").Call(attachParentProcess)
	if r == 0 {
		return
	}
	if f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
		os.Stdout, os.Stderr = f, f
	}
}

// disableTouchKeyboardAutoInvoke stops Windows from popping up its own touch
// keyboard when the phone taps a text field (the phone has its keyboard).
func disableTouchKeyboardAutoInvoke(lg *log.Logger) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\TabletTip\1.7`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	for _, name := range []string{"TouchKeyboardTapInvoke", "EnableDesktopModeAutoInvoke"} {
		if v, _, err := k.GetIntegerValue(name); err != nil || v != 0 {
			if k.SetDWordValue(name, 0) == nil {
				lg.Printf("turned off Windows touch keyboard auto-invoke (%s)", name)
			}
		}
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}

// fatalRun is fatal for the host itself. The scheduled task starts it
// without a console, so what goes to stderr is lost: the reason goes to
// host.log (lg, which writes to lf and stderr) or, when that is not written
// (lg is nil before the data folder is known to be safe), to the Windows
// event log.
func fatalRun(lg *log.Logger, lf *logFile, msg string) {
	if lg != nil {
		lg.Printf("cannot start: %s", msg)
	} else {
		fmt.Fprintln(os.Stderr, msg)
	}
	if lf == nil || !lf.ok() {
		eventLog("palmdesk-host cannot start: " + msg)
	}
	os.Exit(1)
}

// eventLog puts an error in the Windows event log (Application, source
// palmdesk-host; the source is not registered, so the viewer says it has no
// description for the event, then shows msg).
func eventLog(msg string) {
	src, err := windows.UTF16PtrFromString("palmdesk-host")
	if err != nil {
		return
	}
	text, err := windows.UTF16PtrFromString(msg)
	if err != nil {
		return
	}
	h, err := windows.RegisterEventSource(nil, src)
	if err != nil {
		return
	}
	defer windows.DeregisterEventSource(h)
	_ = windows.ReportEvent(h, windows.EVENTLOG_ERROR_TYPE, 0, 1, 0, 1, 0, &text, nil)
}

// warnf is where the other commands say what host.Open found damaged.
func warnf(f string, a ...any) {
	fmt.Fprintln(os.Stderr, fmt.Sprintf(f, a...))
}

// logFile is host.log: when it passes max it becomes host.log.old and a new
// one starts (the host runs for weeks, so not only at start). Should the
// rename fail (someone has host.log open without letting it be renamed),
// host.log.old stays as it is, the lines go on into host.log, and the
// rename is tried again a minute later, not at every line.
type logFile struct {
	mu    sync.Mutex
	path  string
	max   int64
	f     *os.File
	size  int64
	retry time.Time // no rename before this
	wrote bool      // the last line reached the file
}

const logMax = 8 << 20

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.wrote = false
	if l.f == nil && !l.open() {
		return len(p), nil // the host goes on without a log
	}
	if l.size+int64(len(p)) > l.max && !time.Now().Before(l.retry) {
		_ = l.f.Close()
		l.f = nil
		// (The rename replaces host.log.old: nothing is deleted before it
		// is known to work.)
		if err := os.Rename(l.path, l.path+".old"); err != nil {
			l.retry = time.Now().Add(time.Minute)
		}
		if !l.open() {
			return len(p), nil
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	l.wrote = err == nil
	return len(p), err
}

// open opens host.log to add to it.
func (l *logFile) open() bool {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	l.f, l.size = f, 0
	if fi, err := f.Stat(); err == nil {
		l.size = fi.Size()
	}
	return true
}

// ok reports whether the last line reached the file.
func (l *logFile) ok() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wrote
}

// openLog is the host's log: host.log (see logFile) and stderr.
func openLog() (*log.Logger, *logFile) {
	lf := &logFile{path: filepath.Join(host.DataDir, "host.log"), max: logMax}
	return log.New(io.MultiWriter(lf, os.Stderr), "", log.LstdFlags), lf
}

// keepCrashes has the Go runtime write what it prints when the host dies of
// a fatal error or a panic (all goroutines' stacks) to crash.log as well:
// the host has no console, so that text used to go nowhere.
func keepCrashes(lg *log.Logger) {
	path := filepath.Join(host.DataDir, "crash.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > 0 {
		// Said once: the text moves aside, and a new file starts. (Should
		// the rename fail, it is still in crash.log, and said again next
		// time.)
		where := path + ".old"
		if err := os.Rename(path, where); err != nil {
			where = path
		}
		lg.Printf("the host ended with a crash at %s: what Go printed is in %s (%d bytes)", fi.ModTime().Format("2006-01-02 15:04:05"), where, fi.Size())
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		lg.Printf("crash log: %v", err)
	}
	_ = f.Close() // the runtime keeps its own handle
}

// startLine is host.log's line at each start. It names this PC's ID (what
// palmdesk-host id prints, and the server's hosts file lists): a server
// whose list leaves the PC out refuses it, and then no "server: connected
// as" line names it.
func startLine(st *host.Store) string {
	return fmt.Sprintf("palmdesk-host starting (protocol %d): %s, id %s, gpu %q, encoder %s, %d paired phone(s)",
		host.ProtocolVersion, st.Cfg.Name, proto.IDOf(proto.PubB64(&st.Key.PublicKey)), st.Cfg.GPU, st.Cfg.Encoder, len(st.Phones()))
}

func run() {
	name, _ := windows.UTF16PtrFromString(`Global\palmdesk-host`)
	if _, err := windows.CreateMutex(nil, false, name); err == windows.ERROR_ALREADY_EXISTS {
		fatal("palmdesk-host is already running")
	}
	// host.log is opened before anything else that can make the host give
	// up (without a console, the reason would be lost), but only in a data
	// folder known to be safe: a refusal of the folder goes to the event log.
	if err := host.PrepareDir(host.DataDir); err != nil {
		fatalRun(nil, nil, err.Error())
	}
	lg, lf := openLog()
	keepCrashes(lg)
	// The win package's own lines go to host.log too. Set before any
	// clipboard or COM work: its workers read these without a lock.
	win.ClipboardLogf = lg.Printf
	win.COMLog = lg.Printf
	st, err := host.Load(host.DataDir, lg.Printf)
	if err != nil {
		fatalRun(lg, lf, err.Error())
	}
	win.LaunchElevated = st.Cfg.LaunchElevated
	disableTouchKeyboardAutoInvoke(lg)
	id, err := win.FindVDD()
	if err != nil || id == "" {
		fatalRun(lg, lf, "virtual display driver is not installed (run: palmdesk-host install-driver DIR)")
	}
	vd := &win.VirtualDisplay{InstanceID: id, GPU: st.Cfg.GPU, ModesFile: filepath.Join(host.DataDir, "modes.json")}
	// Every mode at 120 Hz as well as 60, for phones that ask for more
	// pictures a second (ConnectOpts.FPS).
	vd.High, vd.NoHighFile, vd.Logf = 120, filepath.Join(host.DataDir, "no-high-rate"), lg.Printf
	if err := vd.Init(); err != nil {
		lg.Printf("virtual display init: %v", err)
	}
	lg.Print(startLine(st))
	if n := capture.EndLeftovers(); n > 0 {
		lg.Printf("ended %d encoder(s) an earlier host left running", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	a := host.NewAgent(st, vd, lg)
	if tok, err := host.NewControlToken(); err != nil {
		lg.Printf("control api token: %v", err)
	} else {
		a.Token = tok
	}
	go func() {
		if err := a.ServeControl(ctx); err != nil && ctx.Err() == nil {
			lg.Printf("control api: %v", err)
		}
	}()
	// Keep the virtual monitor in its idle state while no phone is connected
	// (e.g. step aside when another remote tool plugs in its own screen),
	// and put the desktop icons back once it is, where they waited for that
	// (the PC was locked as the phone left, say: see Agent.IdleDisplay).
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		var lastErr string
		for {
			select {
			case <-t.C:
				if a.Status().Session != "" {
					continue
				}
				if err := a.IdleDisplay(); err != nil && err.Error() != lastErr {
					lastErr = err.Error()
					lg.Printf("virtual display idle: %v", err)
				} else if err == nil {
					lastErr = ""
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	if len(st.Phones()) == 0 && st.PhonesDamaged() == nil {
		go func() {
			time.Sleep(2 * time.Second)
			if code, _, err := a.OpenPairing(); err == nil {
				lg.Printf("no phone paired yet: pairing code %s", code)
			}
		}()
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		lg.Printf("shutting down")
		cancel()
	}()
	a.Run(ctx)
	a.CloseSession("host stopped")
	_ = vd.Deactivate()
}

func selftest(what string) {
	switch what {
	case "clipboard":
		if err := win.ClipboardSelfTest(); err != nil {
			fatal("clipboard: " + err.Error())
		}
		fmt.Println("clipboard: snapshot/restore round trip ok, original clipboard put back")
		return
	case "stream": // the video pipeline a session uses, without a phone
		st, err := host.Open(host.DataDir, warnf)
		if err != nil {
			fatal(err.Error())
		}
		var mon win.Monitor
		for _, m := range win.Monitors() {
			if m.Primary {
				mon = m
			}
		}
		if err := host.StreamSelfTest(st.Cfg, mon.Handle, func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }); err != nil {
			fatal("stream: " + err.Error())
		}
		fmt.Println("stream: ok")
		return
	case "latency": // latency [wgc]: how long a change on screen takes to come out of the capture (shows a small square for a minute)
		st, err := host.Open(host.DataDir, warnf)
		if err != nil {
			fatal(err.Error())
		}
		if len(os.Args) > 3 && os.Args[3] == capture.SourceWGC {
			st.Cfg.Capture = capture.SourceWGC
		}
		for _, m := range win.Monitors() {
			if m.Primary {
				if err := host.LatencySelfTest(st.Cfg, m, func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }); err != nil {
					fatal("latency: " + err.Error())
				}
			}
		}
		return
	case "wheel", "wheel-slow", "wheel-down", "wheel-slow-down", "wheel-stop", "wheel-flick", "wheel-flick-down", "scroll-notch", "scroll-touch", "scroll-touch-down", "scroll-touch-right", "scroll-touch-left", "scroll-touch-flick", "scroll-measure", "scroll-measure-up", "scroll-measure-cancel": // scrolls whatever is under the pointer, as a two-finger swipe would (scroll-*: the same swipe as other input, see host.ScrollPatternSelfTest)
		scale := 100
		for _, m := range win.Monitors() {
			if m.Primary {
				scale = win.ScaleOf(m.Device)
			}
		}
		// With a window title after it, the pointer goes to that window's
		// middle first (and back after).
		if len(os.Args) > 3 {
			for _, w := range win.TopWindows() {
				if w.Title != os.Args[3] {
					continue
				}
				if r, ok := win.WindowRectOf(w.ID); ok {
					_, _, x0, y0 := win.Cursor()
					_ = win.MouseMove(r.Left+r.W()/2, r.Top+r.H()/2)
					defer win.MouseMove(x0, y0)
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
		logf := func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }
		if p, ok := strings.CutPrefix(what, "scroll-"); ok {
			host.ScrollPatternSelfTest(p, scale, logf)
			return
		}
		host.WheelSelfTest(strings.TrimPrefix(strings.TrimPrefix(what, "wheel"), "-"), scale, logf)
		return
	case "point": // point X Y, or point TITLE: puts the pointer there (a window's middle)
		if len(os.Args) == 5 {
			x, _ := strconv.Atoi(os.Args[3])
			y, _ := strconv.Atoi(os.Args[4])
			_ = win.MouseMove(int32(x), int32(y))
			return
		}
		for _, w := range win.TopWindows() {
			if len(os.Args) > 3 && w.Title == os.Args[3] {
				if r, ok := win.WindowRectOf(w.ID); ok {
					_ = win.MouseMove(r.Left+r.W()/2, r.Top+r.H()/2)
					fmt.Printf("pointer at the middle of %v\n", r)
				}
			}
		}
		return
	case "rate": // rate [HZ]: puts the phone's display at HZ (90 or 120; it must be on), counts the pictures the encoder gets while the screen keeps being composed, and puts it back at 60
		st, err := host.Open(host.DataDir, warnf)
		if err != nil {
			fatal(err.Error())
		}
		hz := 120
		if len(os.Args) > 3 {
			hz, _ = strconv.Atoi(os.Args[3])
		}
		dev := win.FindVirtualDisplay()
		w, h, x, y, ok := win.CurrentMode(dev)
		if dev == "" || !ok {
			fatal("rate: the virtual display is not on")
		}
		logf := func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }
		for _, r := range []int{60, hz} {
			if !win.ModeAvailableAt(dev, w, h, r) {
				fatal(fmt.Sprintf("rate: %s does not offer %dx%d at %d Hz", dev, w, h, r))
			}
			if err := win.SetMode(dev, w, h, x, y, r); err != nil {
				fatal("rate: " + err.Error())
			}
			time.Sleep(800 * time.Millisecond)
			mon, ok := win.MonitorOf(dev)
			if !ok {
				fatal("rate: the display is gone")
			}
			fmt.Println(fmt.Sprintf("%s %dx%d now at %d Hz", dev, w, h, win.CurrentRate(dev)))
			if err := host.RateSelfTest(st.Cfg, mon, r, logf); err != nil {
				_ = win.SetMode(dev, w, h, x, y, 60)
				fatal("rate: " + err.Error())
			}
		}
		_ = win.SetMode(dev, w, h, x, y, 60)
		fmt.Println(fmt.Sprintf("back at %d Hz", win.CurrentRate(dev)))
		return
	case "burst": // burst [MBIT]: how big pictures get with the local network's encoder buffer and with the internet's (nothing is sent)
		st, err := host.Open(host.DataDir, warnf)
		if err != nil {
			fatal(err.Error())
		}
		mbit := 16
		if len(os.Args) > 3 {
			if n, err := strconv.Atoi(os.Args[3]); err == nil && n > 0 {
				mbit = n
			}
		}
		for _, m := range win.Monitors() {
			if m.Primary {
				if err := host.BurstSelfTest(st.Cfg, m, mbit*1_000_000, func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }); err != nil {
					fatal("burst: " + err.Error())
				}
			}
		}
		return
	case "sound": // plays a very quiet tone for two seconds and says what the capture of the PC's sound heard and encoded (nothing is sent)
		st, err := host.Open(host.DataDir, warnf)
		if err != nil {
			fatal(err.Error())
		}
		if err := host.SoundSelfTest(st.Cfg, func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }); err != nil {
			fatal("sound: " + err.Error())
		}
		return
	case "target": // read-only: what a scroll at the pointer would go to, and how long finding out takes
		_, _, x, y := win.Cursor()
		for i := 0; i < 5; i++ {
			t0 := time.Now()
			t := win.ScrollTargetAt(x, y)
			fmt.Printf("%v: %+v\n", time.Since(t0).Round(100*time.Microsecond), t)
			time.Sleep(200 * time.Millisecond)
		}
		return
	case "term": // read-only: the focused terminal's rows, as the keyboard rule sees them
		win.TermDiag(func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) })
		asks, caret, rows := host.TermInputRows()
		fmt.Printf("caret on row %d; a click asks for the keyboard on rows %v of %d\n", caret, asks, len(rows))
		return
	case "clip-save", "clip-restore": // clip-save FILE / clip-restore FILE: the whole clipboard, for tests
		if len(os.Args) < 4 {
			fatal("usage: selftest " + what + " FILE")
		}
		var err error
		if what == "clip-save" {
			err = win.SaveClipboard(os.Args[3])
		} else {
			err = win.RestoreClipboardFile(os.Args[3])
		}
		if err != nil {
			fatal(err.Error())
		}
		fmt.Println(what, "ok")
		return
	case "desktop-fit": // desktop-fit [SIZE]: arranges the icons as for a phone, up to SIZE (changes them), and says each step
		size := host.PhoneIconSize
		if len(os.Args) > 3 {
			size, _ = strconv.Atoi(os.Args[3])
		}
		win.FitTrace = func(f string, a ...any) { fmt.Println("  " + fmt.Sprintf(f, a...)) }
		for _, m := range win.Monitors() {
			if m.Primary {
				what, err := win.FitDesktop(m.Work, int32(size))
				fmt.Println(what, err)
			}
		}
		return
	case "desktop-try": // desktop-try [SIZE,SIZE…]: tries icon sizes (and, with none given, tighter grids) on the desktop as it is now; the size it found is put back
		var sizes []int32
		if len(os.Args) > 3 {
			for _, f := range strings.Split(os.Args[3], ",") {
				if v, err := strconv.Atoi(f); err == nil && v >= 16 && v <= 256 {
					sizes = append(sizes, int32(v))
				}
			}
		}
		for _, m := range win.Monitors() {
			if m.Primary {
				win.DesktopDiag(m.Work, sizes, func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) })
			}
		}
		return
	case "desktop": // read-only: what the desktop icons look like now
		d, err := win.SnapshotDesktop()
		if err != nil {
			fatal("desktop: " + err.Error())
		}
		auto := d.Flags&0x1 != 0
		fmt.Printf("desktop: %d icons, view mode %d, icon size %d, auto-arrange %v\n", len(d.Items), d.Mode, d.Size, auto)
		for i := 0; i < len(d.Items) && i < 5; i++ {
			fmt.Printf("  icon %d at (%d,%d)\n", i, d.X[i], d.Y[i])
		}
		for _, m := range win.Monitors() {
			if m.Primary {
				fmt.Println(win.DesktopLook(m.Work))
			}
		}
		return
	case "mouse":
		_, _, x0, y0 := win.Cursor()
		r := win.PrimaryRect()
		bad := 0
		for _, p := range [][2]int32{{r.Left + 10, r.Top + 10}, {r.Left + r.W()/2, r.Top + r.H()/2}, {r.Right - 11, r.Bottom - 11}, {r.Left + 123, r.Top + 457}} {
			if err := win.MouseMove(p[0], p[1]); err != nil {
				fatal("mouse: " + err.Error())
			}
			time.Sleep(60 * time.Millisecond)
			_, _, x, y := win.Cursor()
			ok := x == p[0] && y == p[1]
			if !ok {
				bad++
			}
			fmt.Printf("move to (%d,%d) → (%d,%d) ok=%v\n", p[0], p[1], x, y, ok)
		}
		_ = win.MouseMove(x0, y0)
		if bad > 0 {
			os.Exit(1)
		}
		return
	}
	fmt.Println("uia root control type (pane = 50033):", win.RootElementType())
	if f, ok := win.FocusedElement(); ok {
		fmt.Printf("focused: type %d editable %v password %v terminal %v rect %v caret %v (%v)\n", f.Type, f.Editable, f.Password, f.Terminal, f.Rect, f.Caret, f.HasCaret)
	}
	shape, vis, cx, cy := win.Cursor()
	fmt.Printf("cursor: %s visible=%v at (%d,%d)\n", shape, vis, cx, cy)
	t0 := time.Now()
	apps := win.Apps()
	fmt.Printf("apps: %d in %v\n", len(apps), time.Since(t0).Round(time.Millisecond))
	dir := filepath.Join(os.TempDir(), "palmdesk-selftest")
	_ = os.RemoveAll(dir)
	_ = os.MkdirAll(dir, 0o755)
	t0 = time.Now()
	var failed, faint []string
	for i, a := range apps {
		b, err := win.IconPNG(a.Path, 96)
		if err != nil {
			failed = append(failed, a.Name+": "+err.Error())
			continue
		}
		if img, err := png.Decode(bytes.NewReader(b)); err == nil && mostlyClear(img) {
			faint = append(faint, a.Name)
		}
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("icon%03d.png", i)), b, 0o644)
	}
	fmt.Printf("icons: %d rendered in %v, %d failed, %d almost invisible; written to %s\n", len(apps)-len(failed), time.Since(t0).Round(time.Millisecond), len(failed), len(faint), dir)
	for _, f := range failed {
		fmt.Println("  no icon:", f)
	}
	for _, f := range faint {
		fmt.Println("  faint:", f)
	}
	for i, w := range win.TopWindows() {
		if i >= 3 {
			break
		}
		b, err := win.WindowThumb(w.ID, 360)
		if err != nil {
			fmt.Println("  thumb error:", w.Title, err)
			continue
		}
		fmt.Printf("  thumb %d: %d bytes, exe %s\n", i, len(b), win.WindowExePath(w.ID))
	}
}

// mostlyClear reports an image with under 3% visible pixels.
func mostlyClear(img image.Image) bool {
	b := img.Bounds()
	n, vis := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			n++
			if _, _, _, a := img.At(x, y).RGBA(); a > 0x4000 {
				vis++
			}
		}
	}
	return n > 0 && vis*100 < n*3
}

// probe captures the primary monitor for a few seconds through the same
// pipeline a session uses and reports how it went. Nothing is stored.
func probe(secs int, h265 bool) {
	st, err := host.Open(host.DataDir, warnf)
	if err != nil {
		fatal(err.Error())
	}
	var mon win.Monitor
	for _, m := range win.Monitors() {
		if m.Primary {
			mon = m
		}
	}
	if mon.Handle == 0 {
		fatal("no primary monitor")
	}
	t0 := time.Now()
	o := host.EncoderOptions(st.Cfg, mon.Handle)
	o.Bitrate, o.High = st.Cfg.Bitrate, true
	if h265 {
		o.Codec = capture.CodecH265
	}
	enc, err := capture.Start(o)
	if err != nil {
		fatal(err.Error())
	}
	fmt.Printf("capture: %s (adapter %d, output %d)\n", o.Source, o.Adapter, o.Output)
	var first time.Time
	var frames, keys, pkts, size int
	deadline := time.After(time.Duration(secs)*time.Second + 3*time.Second)
loop:
	for {
		select {
		case p, ok := <-enc.Packets():
			if !ok {
				break loop
			}
			if first.IsZero() {
				first = p.At
				fmt.Printf("monitor %s %dx%d: first packet after %v\n", mon.Device, mon.Rect.W(), mon.Rect.H(), first.Sub(t0).Round(time.Millisecond))
				deadline = time.After(time.Duration(secs) * time.Second)
			}
			pkts++
			size += len(p.Data)
			if capture.KeyframeStart(enc.Codec(), capture.Payload(p.Data)) && (len(p.Data) > 12) {
				keys++
			}
			if p.Data[1]&0x80 != 0 {
				frames++
			}
		case <-deadline:
			break loop
		}
	}
	enc.Stop()
	if err := enc.Err(); err != nil {
		fmt.Println("encoder error:", err)
	}
	el := time.Since(first).Seconds()
	fmt.Printf("%d frames (%.1f fps), %d keyframe packets, %d packets, %.2f Mbps\n", frames, float64(frames)/el, keys, pkts, float64(size)*8/el/1e6)
}

// hostID is the ID this PC goes by on the server (what its hosts file
// lists), from the key at path, read as the host reads it
// (proto.LoadOrCreateKey). Nothing is made when there is no key: the host
// makes it when it first starts.
func hostID(path string) (string, error) {
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("no key at %s yet: the host makes it when it first starts", path)
	case errors.Is(err, fs.ErrPermission):
		return "", fmt.Errorf("cannot read %s; run this from an administrator prompt", path)
	case err != nil:
		return "", err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return "", errors.New("bad key file " + path)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return "", errors.New(path + ": the key is not ECDSA")
	}
	return proto.IDOf(proto.PubB64(&ec.PublicKey)), nil
}

// controlWait is how long a control command waits for the running host's
// answer. Status answers at once unless something holds the host's display
// lock (a display switch, a call into Explorer that hangs); the others may
// take a while by themselves: router-check runs a test on the phone (about
// 9.4 s), pair waits for the server (up to 3 s for each code it tries),
// disconnect puts the display and the desktop's icons back.
func controlWait(path string) time.Duration {
	if path == "/status" {
		return 15 * time.Second
	}
	return 30 * time.Second
}

func control(method, path string) {
	tok, err := host.ReadControlToken()
	if err != nil {
		fatal("cannot read the control token; run this from an administrator prompt (" + err.Error() + ")")
	}
	req, _ := http.NewRequest(method, "http://"+host.ControlAddr+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	wait := controlWait(path)
	resp, err := (&http.Client{Timeout: wait}).Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			fatal(fmt.Sprintf("the host did not answer within %v: it may be stuck (see host.log)", wait))
		}
		fatal("host is not running: " + err.Error())
	}
	defer resp.Body.Close()
	_, _ = io.Copy(os.Stdout, resp.Body)
	if resp.StatusCode != http.StatusOK {
		os.Exit(1)
	}
}

func installDriver(dir string) {
	st, err := host.Open(host.DataDir, warnf)
	if err != nil {
		fatal(err.Error())
	}
	id, err := win.InstallVDD(dir, win.VDDSettings(st.Cfg.GPU, [][2]int{{1080, 2400}, {2400, 1080}}, nil))
	if err != nil {
		fatal("install failed: " + err.Error())
	}
	fmt.Println("virtual display driver installed:", id)
}

func testDisplay(args []string) {
	if len(args) < 4 {
		fatal("usage: test-display W H SCALE SECONDS [HZ]")
	}
	w, _ := strconv.Atoi(args[0])
	h, _ := strconv.Atoi(args[1])
	scale, _ := strconv.Atoi(args[2])
	secs, _ := strconv.Atoi(args[3])
	rate := 60
	if len(args) > 4 {
		rate, _ = strconv.Atoi(args[4])
	}
	st, err := host.Open(host.DataDir, warnf)
	if err != nil {
		fatal(err.Error())
	}
	id, err := win.FindVDD()
	if err != nil || id == "" {
		fatal("driver not installed")
	}
	vd := &win.VirtualDisplay{InstanceID: id, GPU: st.Cfg.GPU, ModesFile: filepath.Join(host.DataDir, "modes.json")}
	if rate > 60 {
		vd.High = rate // the driver is asked to offer every mode at this rate too
	}
	vd.Logf = func(f string, a ...any) { fmt.Println(fmt.Sprintf(f, a...)) }
	t0 := time.Now()
	if err := vd.Init(); err != nil {
		fatal("init: " + err.Error())
	}
	fmt.Printf("driver ready in %v\n", time.Since(t0).Round(time.Millisecond))
	t0 = time.Now()
	mon, applied, hz, err := vd.Activate(w, h, scale, rate)
	if err != nil {
		_ = vd.Deactivate()
		fatal("activate: " + err.Error())
	}
	fmt.Printf("active in %v: %s rect %v work %v scale %d%% at %d Hz handle %#x\n", time.Since(t0).Round(time.Millisecond), mon.Device, mon.Rect, mon.Work, applied, hz, mon.Handle)
	time.Sleep(time.Duration(secs) * time.Second)
	if err := vd.Deactivate(); err != nil {
		fatal("deactivate: " + err.Error())
	}
	fmt.Println("deactivated")
}
