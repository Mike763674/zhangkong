//go:build windows

package host

import (
	"fmt"
	"io"
	"math/rand"
	"os/exec"
	"runtime"
	"sort"
	"sync"
	"syscall"
	"time"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// LatencySelfTest measures how long a change on screen takes to come out of
// the capture, the way a session captures (the same source, the nudger),
// without a phone and without the encoder. It shows a 64x64 square on top
// of the monitor's left edge for about a minute, steps its colour through
// 16 nearly equal dark shades (so each captured picture says which change
// it shows), and reads FFmpeg's raw pictures of that square:
//
//   - a change now and then (like typing or a click): how soon each one
//     comes out, with the nudger and without it;
//   - steady motion (a change every 17 ms): how far behind the output runs.
//
// What the rest of the screen does matters without the nudger: a change
// then waits for the next thing to change anywhere on screen.
func LatencySelfTest(cfg Config, mon win.Monitor, logf func(string, ...any)) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const side, shades = 64, 16
	x, y := mon.Rect.Left, mon.Rect.Top+mon.Rect.H()/3
	patch, err := win.NewPatch(x, y, side, shades)
	if err != nil {
		return err
	}
	defer patch.Close()
	win.KeepDisplayOn(true)
	defer win.KeepDisplayOn(false)
	wait := func(ms float64) {
		for end := win.NowMs() + ms; win.NowMs() < end; {
			patch.Pump()
			time.Sleep(time.Millisecond)
		}
	}
	wait(300)

	o := EncoderOptions(cfg, mon.Handle)
	region := capture.Region{X: int(x - mon.Rect.Left), Y: int(y - mon.Rect.Top), W: side, H: side, MonW: int(mon.Rect.W()), MonH: int(mon.Rect.H())}
	logf("capture: %s; a %dx%d square at (%d,%d) of %s", o.Source, side, side, x, y, mon.Device)
	shade := 0

	type frame struct {
		at    float64
		shade int
	}
	// run plays one variant: flips changes, every ms apart (0: at random,
	// 350 to 650 ms apart).
	run := func(label string, nudged bool, flips int, every float64) error {
		cmd := exec.Command(cfg.FFmpeg, capture.RawArgs(o, region)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		var n *nudger
		if nudged {
			n = newNudger(win.Nudge)
			win.NudgeAt(mon.Rect)
			defer win.NudgeOff()
		}
		var mu sync.Mutex
		var frames []frame
		done := make(chan struct{})
		go func() {
			defer close(done)
			buf := make([]byte, side*side*4)
			prev := -1
			for {
				if _, err := io.ReadFull(out, buf); err != nil {
					return
				}
				t := win.NowMs()
				blue := int(buf[(side/2*side+side/2)*4])
				s := (blue - win.PatchBlue(0) + 3) / 6
				mu.Lock()
				frames = append(frames, frame{t, s})
				mu.Unlock()
				// To the nudger a picture that shows something new is a
				// frame with content, any other an empty one.
				size := 100
				if s != prev {
					size = 4000
				}
				prev = s
				n.frame(size, time.Now())
			}
		}()
		stop := func() {
			n.pause()
			_ = cmd.Process.Kill()
			<-done
			_ = cmd.Wait()
		}
		count := func() int {
			mu.Lock()
			defer mu.Unlock()
			return len(frames)
		}
		// The square keeps changing until the first picture is out.
		for t0 := win.NowMs(); count() == 0 && win.NowMs()-t0 < 8000; {
			shade = (shade + 1) % shades
			patch.Paint(shade)
			wait(100)
		}
		if count() == 0 {
			stop()
			return fmt.Errorf("%s: no picture from FFmpeg in 8 s", label)
		}
		n.start()
		wait(1200)
		var flipAt []float64
		var flipShade []int
		for i := 0; i < flips; i++ {
			shade = (shade + 1) % shades
			patch.Paint(shade)
			flipAt = append(flipAt, win.NowMs())
			flipShade = append(flipShade, shade)
			if every > 0 {
				wait(every)
			} else {
				wait(350 + rand.Float64()*300)
			}
		}
		wait(1500)
		stop()

		// Each picture shows the latest change with its shade (the shades
		// repeat every 16 changes).
		var lat []float64
		never := 0
		for k := range flipAt {
			found := false
			for _, f := range frames {
				if f.at <= flipAt[k] {
					continue
				}
				last := sort.SearchFloat64s(flipAt, f.at) - 1 // the change on screen when the picture came out
				showed := -1
				for m := last; m >= 0 && m > last-shades; m-- {
					if flipShade[m] == f.shade {
						showed = m
						break
					}
				}
				if showed >= k {
					lat = append(lat, f.at-flipAt[k])
					found = true
					break
				}
			}
			if !found {
				never++
			}
		}
		if len(lat) == 0 {
			return fmt.Errorf("%s: no change came out", label)
		}
		sort.Float64s(lat)
		q := func(p float64) float64 { return lat[int(p*float64(len(lat)-1)+0.5)] }
		tail := ""
		if never > 0 {
			tail = fmt.Sprintf("; %d change(s) never came out", never)
		}
		logf("%s: change to picture, median %.0f ms, 9 in 10 within %.0f ms, slowest %.0f ms (%d changes)%s", label, q(0.5), q(0.9), lat[len(lat)-1], len(lat), tail)
		return nil
	}
	if err := run("a change now and then, no nudge", false, 14, 0); err != nil {
		return err
	}
	if err := run("a change now and then", true, 14, 0); err != nil {
		return err
	}
	return run("steady motion (a change every 17 ms)", true, 180, 17)
}
