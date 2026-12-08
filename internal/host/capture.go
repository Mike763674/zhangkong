//go:build windows

package host

import (
	"sync"
	"time"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// Which way the screen is captured (see package capture). Desktop
// Duplication is the way unless config.json says "capture": "wgc", the
// monitor is not found among the adapters' outputs, or it does not start:
// it can fail where Windows Graphics Capture works (a desktop it may not
// read, such as the lock screen).
//
// An encoder that used it and ended with an error before its first packet
// is a failed start. Where it has never sent a picture since the host
// started, ddaTries of them in a row turn it off for ddaRest (twice as long
// each time that happens again). Where it has worked, failing is usually
// passing: for a couple of seconds after the display was set up anew (the
// driver reloaded for a size it did not know) every start fails. So there
// it is given ddaGiveUp of failed starts before the host captures the old
// way for ddaRest.
const (
	ddaTries   = 2
	ddaGiveUp  = 4 * time.Second
	ddaRest    = 10 * time.Minute
	ddaRestMax = 24 * time.Hour
	ddaForget  = 30 * time.Second // failed starts further apart do not add up
)

type ddaHealth struct {
	sync.Mutex
	worked   bool          // it has sent pictures since the host started
	failed   int           // starts that failed, in a row
	since    time.Time     // the first of them
	last     time.Time     // the latest
	rest     time.Duration // how long it was turned off for the last time
	offUntil time.Time
}

var ddaState ddaHealth

func ddaAllowed() bool { return ddaState.allowed(time.Now()) }

func (d *ddaHealth) allowed(now time.Time) bool {
	d.Lock()
	defer d.Unlock()
	return !now.Before(d.offUntil)
}

// works hears that an encoder capturing this way sent its first packet.
func (d *ddaHealth) works() {
	d.Lock()
	d.worked, d.failed, d.rest = true, 0, 0
	d.Unlock()
}

// failedStart hears that one ended with an error before its first packet;
// it returns for how long the way is turned off now (0: it stays on).
func (d *ddaHealth) failedStart(now time.Time) time.Duration {
	d.Lock()
	defer d.Unlock()
	if d.failed == 0 || now.Sub(d.last) > ddaForget {
		d.failed, d.since = 0, now
	}
	d.failed++
	d.last = now
	if d.failed < ddaTries || (d.worked && now.Sub(d.since) < ddaGiveUp) {
		return 0
	}
	rest := ddaRest
	if !d.worked && d.rest > 0 {
		rest = min(2*d.rest, ddaRestMax)
	}
	d.rest, d.failed = rest, 0
	d.offUntil = now.Add(rest)
	return rest
}

// noteCaptureWorks hears that an encoder sent its first packet.
func noteCaptureWorks(enc *capture.Encoder) {
	if enc.Source() == capture.SourceDDA {
		ddaState.works()
	}
}

// noteCaptureEnd hears how an encoder ended: seen says whether it ever sent
// a packet, err why FFmpeg exited (nil when the host stopped it).
func noteCaptureEnd(enc *capture.Encoder, seen bool, err error, logf func(string, ...any)) {
	if err == nil || seen || enc.Source() != capture.SourceDDA {
		return
	}
	if rest := ddaState.failedStart(time.Now()); rest > 0 && logf != nil {
		logf("capture: Desktop Duplication does not start; using Windows Graphics Capture for %v", rest)
	}
}

// EncoderOptions is the encoder for a monitor as config.json and the
// capture's state have it; the caller adds the bitrate, the codec and what
// else differs between encoders.
func EncoderOptions(cfg Config, mon uintptr) capture.Options {
	o := capture.Options{FFmpeg: cfg.FFmpeg, HMonitor: mon, FPS: 60, GOP: 300, Encoder: cfg.Encoder, Source: capture.SourceWGC}
	if cfg.Capture != capture.SourceWGC && ddaAllowed() {
		if a, out, ok := win.DXGIOutputOf(mon); ok {
			o.Source, o.Adapter, o.Output = capture.SourceDDA, a, out
		}
	}
	return o
}
