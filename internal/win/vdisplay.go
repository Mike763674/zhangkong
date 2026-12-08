//go:build windows

package win

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// VirtualDisplay controls the monitor shown on the phone.
//
// The driver device stays enabled, so turning the phone screen on and off
// never changes which monitors are connected (that makes Windows re-arrange
// every screen). Two situations are handled:
//
//   - The PC has other monitors (a real screen, or another remote tool's
//     virtual screen): the virtual monitor is detached from the desktop when
//     idle, invisible on the PC, and attached off the primary monitor's
//     bottom-right corner while a phone is connected.
//   - The virtual monitor is the PC's only monitor (a headless PC): it is
//     the desktop. Idle, it runs a normal desktop mode; while a phone is
//     connected it takes the phone's size.
//
// Only a phone size the driver has never offered needs a driver reload; the
// layout is restored right after.
type VirtualDisplay struct {
	InstanceID string
	GPU        string
	ModesFile  string // remembered list of modes offered by the driver

	// Desktop mode used when the virtual monitor is the only monitor.
	IdleW, IdleH, IdleScale int

	// High is a refresh rate above 60 Hz the driver is asked to offer every
	// mode at as well (0: 60 Hz only), for phones that take more pictures a
	// second. When the driver does not take it, it is set up for 60 Hz alone
	// again, and High is left alone until a phone that asks for more connects
	// a while later (see reload and highDue). When the driver got the
	// settings that way and did not come back with its modes, but then does
	// at 60 Hz alone, that is noted in NoHighFile, and the while grows with
	// each time in a row (see noHighUntil); deleting the file has High tried
	// at the next such phone.
	High       int
	NoHighFile string
	Logf       func(string, ...any)

	mu       sync.Mutex
	modes    [][2]int
	rates    map[[2]int]int // sizes whose higher refresh rate is not High (a phone with a 90 Hz screen)
	inUse    bool
	headless bool

	// off: the driver is set up for 60 Hz alone, whatever NoHighFile says
	// (see reload); offUntil: not to be tried again before then. retry: a
	// connecting phone's Activate has High tried again (see highDue).
	off      bool
	offUntil time.Time
	retry    bool
}

// high is the higher refresh rate the driver is set up for (0: none).
func (v *VirtualDisplay) high() int {
	if v.High <= 60 {
		return 0
	}
	if v.retry {
		return v.High
	}
	if v.off {
		return 0
	}
	if v.NoHighFile != "" {
		// Past the time it says as well: High is tried again only as a
		// phone connects (see highDue).
		if _, err := os.Stat(v.NoHighFile); err == nil {
			return 0
		}
	}
	return v.High
}

// highDue reports whether High, off for now, is to be tried again: once
// NoHighFile says so (see noHighUntil), or the file is gone; an hour after
// the driver could not be asked for it (see reload).
func (v *VirtualDisplay) highDue() bool {
	if v.High <= 60 {
		return false
	}
	now := time.Now()
	if v.off && now.Before(v.offUntil) {
		return false
	}
	if times := v.noHigh(); len(times) > 0 {
		return !now.Before(noHighUntil(times))
	}
	return v.off
}

// noHigh reads NoHighFile: when the driver did not take the higher refresh
// rate, the times in a row since it last did (none: no file).
func (v *VirtualDisplay) noHigh() []time.Time {
	if v.NoHighFile == "" {
		return nil
	}
	fi, err := os.Stat(v.NoHighFile)
	if err != nil {
		return nil
	}
	b, _ := os.ReadFile(v.NoHighFile)
	return noHighTimes(b, fi.ModTime())
}

// noHighTimes reads NoHighFile's content: one RFC 3339 time a line. A file
// without any (cut short, or made by hand) counts once, when it was written.
func noHighTimes(b []byte, written time.Time) []time.Time {
	var out []time.Time
	for _, line := range strings.Split(string(b), "\n") {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(line)); err == nil {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		out = append(out, written)
	}
	return out
}

// noHighUntil is when the higher refresh rate is tried again after the
// driver did not take it the given times in a row: a day after the first
// (a driver that did not answer for a while, as on 2026-12-05, then costs a
// day of 60 Hz, no more), a week after the second, a month after more.
func noHighUntil(times []time.Time) time.Time {
	last := latest(times)
	switch len(times) {
	case 1:
		return last.Add(24 * time.Hour)
	case 2:
		return last.Add(7 * 24 * time.Hour)
	}
	return last.Add(30 * 24 * time.Hour)
}

func latest(times []time.Time) time.Time {
	last := times[0]
	for _, t := range times[1:] {
		if t.After(last) {
			last = t
		}
	}
	return last
}

// noteNoHigh notes that the driver did not take the higher refresh rate
// (high) once more.
func (v *VirtualDisplay) noteNoHigh(high int) {
	if v.NoHighFile == "" {
		v.High = 0
		v.logf("virtual display: 60 Hz only from now on")
		return
	}
	times := append(v.noHigh(), time.Now())
	if len(times) > 3 {
		times = times[len(times)-3:]
	}
	var b strings.Builder
	for _, t := range times {
		b.WriteString(t.Format(time.RFC3339) + "\n")
	}
	_ = writeFileWhole(v.NoHighFile, []byte(b.String()))
	v.logf("virtual display: 60 Hz only: %d Hz was not taken %d time(s) in a row, and is tried again when a phone that asks for more connects after %s (delete %s to have it tried at the next one)",
		high, len(times), noHighUntil(times).Format("2006-01-02 15:04"), v.NoHighFile)
}

// clearNoHigh forgets earlier refusals: the driver took the higher rate.
func (v *VirtualDisplay) clearNoHigh(high int) {
	if v.NoHighFile != "" && os.Remove(v.NoHighFile) == nil {
		v.logf("virtual display: the driver offers its modes at %d Hz as well again", high)
	}
}

// sayNoHigh tells the log, when the host starts, that the higher refresh
// rate is left off for now, and when it is tried again.
func (v *VirtualDisplay) sayNoHigh() {
	times := v.noHigh()
	if v.High <= 60 || len(times) == 0 {
		return
	}
	if until := noHighUntil(times); time.Now().Before(until) {
		v.logf("virtual display: 60 Hz only: the driver did not offer its modes at %d Hz as well %d time(s) in a row; that is tried again when a phone that asks for more connects after %s (delete %s to have it tried at the next one)",
			v.High, len(times), until.Format("2006-01-02 15:04"), v.NoHighFile)
		return
	}
	v.logf("virtual display: 60 Hz only for now: %d Hz is tried again when a phone that asks for more connects (the driver did not offer its modes at it %d time(s) in a row, last on %s)",
		v.High, len(times), latest(times).Format("2006-01-02 15:04"))
}

// settings is the driver's settings file as it should be now.
func (v *VirtualDisplay) settings() []byte { return VDDSettings(v.GPU, v.modes, v.rateOf) }

// rateOf is the refresh rate a size is offered at besides 60 Hz (60: at
// none): High, or what a phone asked for at that size.
func (v *VirtualDisplay) rateOf(m [2]int) int {
	high := v.high()
	if high == 0 {
		return 60
	}
	if r := v.rates[m]; r > 60 {
		return r
	}
	return high
}

// ratesFile is where the sizes with a rate of their own are remembered.
func (v *VirtualDisplay) ratesFile() string {
	if v.ModesFile == "" {
		return ""
	}
	return strings.TrimSuffix(v.ModesFile, ".json") + "-rates.json"
}

func (v *VirtualDisplay) loadRates() {
	v.rates = map[[2]int]int{}
	if f := v.ratesFile(); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			var l [][3]int
			if json.Unmarshal(b, &l) == nil {
				for _, e := range l {
					if e[2] > 60 {
						v.rates[[2]int{e[0], e[1]}] = e[2]
					}
				}
			}
		}
	}
}

func (v *VirtualDisplay) saveRates() {
	f := v.ratesFile()
	if f == "" {
		return
	}
	l := make([][3]int, 0, len(v.rates))
	for _, m := range v.modes { // in the modes' order, and only for sizes still offered
		if r := v.rates[m]; r > 60 {
			l = append(l, [3]int{m[0], m[1], r})
		}
	}
	if b, err := json.Marshal(l); err == nil {
		_ = writeFileWhole(f, b)
	}
}

// setRate notes the higher refresh rate a phone wants a size (either way
// up) offered at; it reports whether that changes what the driver offers.
func (v *VirtualDisplay) setRate(w, h, hz int) bool {
	if v.high() == 0 || hz <= 60 {
		return false
	}
	changed := false
	for _, m := range [][2]int{{w, h}, {h, w}} {
		if v.rateOf(m) == hz {
			continue
		}
		changed = true
		if hz == v.high() {
			delete(v.rates, m)
		} else {
			v.rates[m] = hz
		}
	}
	return changed
}

func (v *VirtualDisplay) logf(f string, a ...any) {
	if v.Logf != nil {
		v.Logf(f, a...)
	}
}

func waitFor(cond func() bool, d time.Duration) bool { return pollFor(cond, d, 150*time.Millisecond) }

// pollFor waits for d at most until cond holds, looking every step.
func pollFor(cond func() bool, d, step time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(step)
	}
	return cond()
}

func hasMode(modes [][2]int, w, h int) bool {
	for _, m := range modes {
		if m[0] == w && m[1] == h {
			return true
		}
	}
	return false
}

func (v *VirtualDisplay) idle() (int, int, int) {
	if v.IdleW == 0 {
		return 3840, 2160, 150
	}
	return v.IdleW, v.IdleH, v.IdleScale
}

// maxModes caps how many resolutions the driver offers. One folding phone
// brings about fourteen (both screens, both ways up, with and without the
// system bars), so 24 held one phone only: a second phone pushed the
// first one's sizes out, and each then had the driver reloaded when it
// connected (a second longer, and Desktop Duplication breaks off once or
// twice in the two seconds after a reload).
const maxModes = 48

func (v *VirtualDisplay) loadModes() {
	iw, ih, _ := v.idle()
	v.modes = [][2]int{{iw, ih}, {1920, 1080}}
	v.loadRates()
	if v.ModesFile != "" {
		if b, err := os.ReadFile(v.ModesFile); err == nil {
			var m [][2]int
			if json.Unmarshal(b, &m) == nil && len(m) > 0 {
				v.modes = m
			}
		}
	}
	v.trimModes()
}

// trimModes keeps at most maxModes resolutions, newest phone sizes first,
// and always keeps the idle desktop mode and 1920×1080: dropping the idle
// mode would leave a headless PC stuck at the last phone's size.
func (v *VirtualDisplay) trimModes() {
	iw, ih, _ := v.idle()
	pinned := [][2]int{{iw, ih}, {1920, 1080}}
	out := make([][2]int, 0, maxModes)
	for _, m := range v.modes {
		if hasMode(pinned, m[0], m[1]) || hasMode(out, m[0], m[1]) {
			continue
		}
		if len(out) < maxModes-len(pinned) {
			out = append(out, m)
		}
	}
	v.modes = append(out, pinned...)
}

// useMode moves a mode (and the same size turned) to the front of the list.
func (v *VirtualDisplay) useMode(w, h int) {
	front := [][2]int{{w, h}}
	if w != h {
		front = append(front, [2]int{h, w})
	}
	out := make([][2]int, 0, len(v.modes))
	for _, m := range front {
		if hasMode(v.modes, m[0], m[1]) {
			out = append(out, m)
		}
	}
	for _, m := range v.modes {
		if !hasMode(front, m[0], m[1]) {
			out = append(out, m)
		}
	}
	v.modes = out
}

func (v *VirtualDisplay) saveModes() {
	if v.ModesFile == "" {
		return
	}
	if b, err := json.Marshal(v.modes); err == nil {
		_ = writeFileWhole(v.ModesFile, b)
	}
}

// offersAll reports whether the driver's monitor currently offers every
// mode; with rates, each at its higher refresh rate as well. (After a reload
// the monitor with the old modes stays for a moment: a size that was there
// before says nothing, a new rate does.)
func (v *VirtualDisplay) offersAll(modes [][2]int, rates bool) bool {
	dev := FindVirtualDisplay()
	if dev == "" {
		return false
	}
	for _, m := range modes {
		hz := 0
		if r := v.rateOf(m); rates && r > 60 {
			hz = r
		}
		if !ModeAvailableAt(dev, m[0], m[1], hz) {
			return false
		}
	}
	return true
}

// offersAny reports whether the driver's monitor offers any of the modes,
// at whatever refresh rate.
func (v *VirtualDisplay) offersAny(modes [][2]int) bool {
	dev := FindVirtualDisplay()
	if dev == "" {
		return false
	}
	for _, m := range modes {
		if ModeAvailable(dev, m[0], m[1]) {
			return true
		}
	}
	return false
}

// unoffered lists the modes that are not offered.
func unoffered(modes [][2]int, offered func(w, h int) bool) [][2]int {
	var out [][2]int
	for _, m := range modes {
		if !offered(m[0], m[1]) {
			out = append(out, m)
		}
	}
	return out
}

// reload rewrites the driver's modes and restarts it, putting the PC's
// layout back afterwards. need lists the modes that must be offered after,
// fresh the modes the new settings add (see reloadWith).
func (v *VirtualDisplay) reload(need, fresh [][2]int) error {
	high := v.high()
	err := v.reloadWith(need, fresh, high, high > 0, false)
	v.retry = false // tried: what came of it says from here on
	if high == 0 {
		return err
	}
	return v.afterHigh(high, err, func(restart bool) error { return v.reloadWith(need, fresh, 0, false, restart) })
}

// afterHigh settles a reload with the higher refresh rate high that ended
// with err; alone reloads at 60 Hz alone (restart: by restarting the driver's
// device, without asking it through its pipe).
func (v *VirtualDisplay) afterHigh(high int, err error, alone func(restart bool) error) error {
	if err == nil {
		v.off = false
		v.clearNoHigh(high)
		return nil
	}
	// At 60 Hz alone, as before, and it stays so in this process until a
	// phone that asks for more connects (see highDue): with the driver set
	// up for 60 Hz alone, every change of display would have it reloaded
	// for the higher rate again otherwise, restarting the device each time
	// where its pipe cannot be opened. Only a driver that got the settings
	// with the higher rate and did not come back with its modes, but then
	// does at 60 Hz, counts against the higher rate (NoHighFile): settings
	// that could not be written or a pipe that did not take the first request
	// say nothing about it, and neither does a driver that does not come back
	// at 60 Hz either. (A driver whose pipe took the first request is taken to
	// have got the settings, whether or not its pipe then took the next: that
	// counts.)
	var no noModesError
	refused := errors.As(err, &no)
	v.off = true
	if refused {
		v.offUntil = time.Time{} // when NoHighFile says
		v.logf("virtual display: the driver did not offer its modes at %d Hz as well (%v): trying 60 Hz alone", high, err)
	} else {
		v.offUntil = time.Now().Add(time.Hour)
		v.logf("virtual display: the driver could not be asked for its modes at %d Hz as well (%v): 60 Hz alone for now (tried again when a phone that asks for more connects, in an hour at the earliest)", high, err)
	}
	// Where the driver got the settings with the higher rate, it is not asked
	// through its pipe again: it may still be on that reload (its pipe did
	// not take the next request, see askPipe, or it is slow), or have come
	// back from it with the sizes but not the rate. A request taken then has
	// the monitor that reload brings (with the sizes needed, and maybe those
	// added) taken for the one with the new settings, which the driver is
	// about to replace: the phone's mode would be set on the monitor going
	// away. Its device is restarted instead, which leaves no monitor from
	// before.
	if err := alone(refused); err != nil {
		return err
	}
	if refused {
		v.noteNoHigh(high)
	}
	return nil
}

// noModesError is a reload the driver got (through its pipe, or by starting
// with the new settings) that did not bring the modes in time.
type noModesError string

func (e noModesError) Error() string { return string(e) }

// signWait is how long the last request for a reload (or a restart of the
// device) is looked for in the modes it adds, when the modes needed were
// offered before already (see reloadWith); and, with pipeWait, how much
// longer than its 3 s a request is looked for in them when the pipe does not
// take the next one at once (see askPipe).
const signWait = 3 * time.Second

// reloadShows says whether a reload shows (see reloadWith): need, whether
// the modes needed are offered; signs, whether there are modes it adds to
// look for (the modes needed were offered before already), and signed,
// whether one of them is offered; last, whether the request waited for is
// the last one (or a restart of the device), made waited ago. Where there
// are signs to look for, the modes needed alone do only for the last request
// after signWait.
func reloadShows(need, signs, signed, last bool, waited time.Duration) bool {
	return need && (!signs || signed || last && waited >= signWait)
}

// reloadVia says whether reloadWith asks the running driver through its pipe
// to reload, and else why its device is restarted: on, whether the device is
// enabled (where it is not, it is enabled, and reads the settings as it
// starts); monitor, whether the driver's monitor is there; restart, whether
// the reload follows one at the higher refresh rate that the driver got and
// did not come back from with its modes (see afterHigh).
func reloadVia(on, monitor, restart bool) (pipe bool, why string) {
	switch {
	case !on:
		return false, ""
	case restart:
		return false, "the driver did not come back with its modes at the higher rate, and may still be on that reload"
	case !monitor:
		return false, "its monitor is not there"
	}
	return true, ""
}

// reloadWith is reload with the higher refresh rate given (0: none). quick:
// give up when the driver does not answer its pipe with the modes, without
// restarting the device (the caller has another way to try). restart: restart
// the device without asking the driver through its pipe (see afterHigh). A
// noModesError means the driver got the settings and did not come back with
// the modes in time; any other error, that the settings did not get to it.
func (v *VirtualDisplay) reloadWith(need, fresh [][2]int, high int, quick, restart bool) error {
	snap, _ := SnapshotDisplays()
	rate := v.rateOf
	if high == 0 {
		rate = nil // 60 Hz alone
	}
	rates := high > 0
	// The monitor with the old modes stays for a moment after a reload (see
	// offersAll), so need offered already says nothing: then the reload
	// shows when one of the fresh modes it does not offer yet comes, and a
	// request that brings none within its 3 s is made again. They are not
	// required, though (the driver may leave out a size it was given): after
	// the last request (or a restart of the device) has had signWait, need
	// alone will do. Not where the pipe did not take a request made again:
	// the driver may still be on the one before then, or its monitor on the
	// way (see askPipe), and without a sign the device is restarted (quick:
	// the reload is given up, and the one at 60 Hz alone that follows
	// restarts it, see afterHigh).
	var signs [][2]int
	if len(fresh) > 0 && v.offersAll(need, rates) {
		if dev := FindVirtualDisplay(); dev != "" {
			signs = unoffered(fresh, func(w, h int) bool {
				// A size the list no longer has (see trimModes) shows nothing.
				return !hasMode(v.modes, w, h) || ModeAvailable(dev, w, h)
			})
		}
	}
	// shown: the reload shows, for the request made at asked (last: the
	// last one, or a restart of the device).
	shown := func(asked time.Time, last bool) bool {
		offered := v.offersAll(need, rates)
		return reloadShows(offered, len(signs) > 0, offered && len(signs) > 0 && v.offersAny(signs), last, time.Since(asked))
	}
	if err := WriteVDDSettings(VDDSettings(v.GPU, v.modes, rate)); err != nil {
		return err
	}
	on, _ := DeviceEnabled(v.InstanceID)
	pipe, why := reloadVia(on, on && FindVirtualDisplay() != "", restart)
	reloaded := false
	if pipe {
		// The driver is asked through its pipe, up to three times: a request
		// can go unanswered (seen 2026-12-05, a few seconds after an earlier
		// reload: the new size was not offered for 10 s, and the device had
		// to be restarted, 11 s in all). It normally answers within a second.
		tries, ok, pipeErr := askPipe(ReloadVDD, shown, waitFor, time.Now)
		reloaded = ok
		switch {
		case reloaded:
		case tries == 0: // with the pipe's error
			if quick {
				return pipeErr
			}
			why = fmt.Sprint(pipeErr)
		default:
			why = fmt.Sprintf("no modes after %d reload request(s)", tries)
			if pipeErr != nil {
				why += ", the next one not taken: " + pipeErr.Error()
			}
			if quick {
				return noModesError(why)
			}
		}
	}
	if !reloaded {
		var err error
		if on {
			v.logf("virtual display: restarting the driver's device: %s", why)
			err = RestartDevice(v.InstanceID)
		} else {
			err = SetDeviceEnabled(v.InstanceID, true)
		}
		if err != nil {
			return err
		}
		asked := time.Now()
		if !waitFor(func() bool { return shown(asked, true) }, 15*time.Second) {
			return noModesError("virtual display did not come back with the new modes")
		}
	}
	time.Sleep(500 * time.Millisecond)
	// The layout goes back where there are other monitors, and where it is
	// not known whether there are.
	if others, err := OtherDisplays(); others || err != nil {
		_ = snap.Apply()
	}
	return nil
}

// askPipe asks the running driver through its pipe to reload, up to three
// times, and gives each request 3 s to show. ask sends one request, as
// ReloadVDD does, waiting for the pipe up to the time it is given; shown says
// whether the reload shows, given when the request it waits for was made and
// whether that one is the last (see reloadWith); wait waits for a condition
// for a while at most (waitFor); now is the time (time.Now). It returns how
// many requests got to the driver, whether the reload showed, and the error
// of a request the pipe did not take (nil: none).
//
// The driver takes a request only while it is on none (see pipeWait), and
// the monitor with the new settings comes only after it let go of it:
// Driver.cpp of 26.12.3 reads the modes from its settings only as its device
// is added (VirtualDisplayDriverDeviceAdd: loadSettings), not in ReloadDriver
// (which looks its context up from the pipe's handle) or InitAdapter. So the
// new modes come with the driver started again; how, only the real PC shows.
// Where it is loaded anew for that, its pipe is gone till then, and back
// before its monitor comes (DriverEntry starts the pipe's thread, before the
// device is added).
//
// Only the first request waits for the pipe. One made again goes only where
// the pipe takes it at once: waited for, it would be taken the moment the
// pipe is back, while the monitor the one before brings is on its way, and
// that monitor would be taken for the new request's, which the driver then
// brings in its place. The price: where the pipe does not take one made
// again, and the one before then brings no sign of the reload (it went
// unanswered, or its monitor leaves out the sizes added), the device is
// restarted 8 s after that one (see reloadWith; at the higher rate, with
// 60 Hz alone, which may count against it: see afterHigh), where one made
// again once the pipe took it might have done. A limit: where the pipe is
// back and takes one made again before the monitor the one before brings has
// come, that monitor is taken for the new request's all the same.
func askPipe(ask func(time.Duration) error, shown func(asked time.Time, last bool) bool, wait func(func() bool, time.Duration) bool, now func() time.Time) (int, bool, error) {
	tries := 0
	var asked time.Time // when the last request that got to the driver was made
	for tries < 3 {
		patience := time.Duration(0)
		if tries == 0 {
			patience = pipeWait
		}
		if err := ask(patience); err != nil {
			if tries == 0 {
				return 0, false, err
			}
			// The pipe did not take this one at once: the driver is on a
			// request (busy: most likely the last one it took), or has not
			// made its pipe again since one (gone: between two, or while it
			// is started again), or serves none. Nothing more got to it, so
			// the monitor the last request brings, if it comes, is not
			// replaced by one for a request after it. The modes needed alone
			// say nothing, though (the monitor it is to replace offers them),
			// so that request is not taken for the last one (see shown):
			// only a sign of the reload will do, for pipeWait+signWait more,
			// 8 s in all since the request was made. Without one the reload
			// did not show, and reloadWith restarts the device, as where the
			// driver does not answer at all (or, when quick, gives up, and
			// the reload at 60 Hz alone that follows restarts it: see
			// afterHigh).
			return tries, wait(func() bool { return shown(asked, false) }, pipeWait+signWait), err
		}
		tries++
		asked = now()
		last := tries == 3
		if wait(func() bool { return shown(asked, last) }, 3*time.Second) {
			return tries, true, nil
		}
	}
	return tries, false, nil
}

// Init makes sure the driver is running with every mode it needs, then
// applies the idle policy.
func (v *VirtualDisplay) Init() error {
	v.mu.Lock()
	v.loadModes()
	// Off while NoHighFile is there, and still when it is deleted: tried
	// again as a phone connects (see highDue).
	v.off, v.offUntil = len(v.noHigh()) > 0, time.Time{}
	v.sayNoHigh()
	var err error
	have, _ := os.ReadFile(filepath.Join(VDDDir, "vdd_settings.xml"))
	if on, e := DeviceEnabled(v.InstanceID); e != nil {
		err = e
	} else if !on || FindVirtualDisplay() == "" || !bytes.Equal(have, v.settings()) || !v.offersAll(v.modes, true) {
		err = v.reload(v.modes, nil)
	}
	v.mu.Unlock()
	if err != nil {
		return err
	}
	return v.Idle()
}

// Idle applies the no-phone policy. It is a no-op while a phone is
// connected, and cheap when nothing needs to change. After an error the
// monitor may still be as a phone had it (at its size, and the whole
// desktop where there is no other monitor; when Windows does not say which
// monitors there are, nothing is changed at all), until a later call
// returns nil with no phone connected.
func (v *VirtualDisplay) Idle() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.inUse {
		return nil
	}
	dev := FindVirtualDisplay()
	if dev == "" {
		return nil
	}
	others, err := OtherDisplays()
	if err != nil {
		// Which way to go is not known: nothing is changed this time.
		return fmt.Errorf("the monitors are left as they are: %w", err)
	}
	if others {
		if !IsAttached(dev) {
			return nil
		}
		if isPrimary(dev) {
			// Bring the other monitors back before letting go of the primary.
			if err := ExtendAll(); err != nil {
				return err
			}
			time.Sleep(500 * time.Millisecond)
			if other := firstOtherAttached(dev); other != "" {
				if w, h, _, _, ok := CurrentMode(other); ok {
					return MakePrimary(other, w, h, 0, dev)
				}
			}
			return errors.New("no other monitor came up")
		}
		return Detach(dev)
	}
	// Headless: the virtual monitor is the desktop.
	iw, ih, is := v.idle()
	if w, h, _, _, ok := CurrentMode(dev); ok && IsAttached(dev) && w == iw && h == ih && CurrentRate(dev) <= 60 {
		return nil
	}
	if err := MakePrimary(dev, iw, ih, 60); err != nil {
		return err
	}
	_, err = SetScale(dev, is)
	return err
}

func isPrimary(device string) bool {
	for _, d := range Displays() {
		if strings.EqualFold(d.Name, device) {
			return d.Primary
		}
	}
	return false
}

func firstOtherAttached(except string) string {
	for _, d := range Displays() {
		if d.Attached && !strings.EqualFold(d.Name, except) {
			return d.Name
		}
	}
	return ""
}

// Headless reports whether the current session took over the whole desktop.
func (v *VirtualDisplay) Headless() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.headless
}

// Activate shows a w×h monitor at the given scale (percent) and refresh
// rate for a phone and returns it with the scale Windows accepted and the
// refresh rate it runs at (60 Hz when the driver does not offer hz).
func (v *VirtualDisplay) Activate(w, h, scale, hz int, extraModes ...[2]int) (_ Monitor, _, _ int, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if w < 320 || h < 320 || w > 7680 || h > 7680 {
		return Monitor{}, 0, 0, fmt.Errorf("bad size %dx%d", w, h)
	}
	if v.modes == nil {
		v.loadModes()
	}
	// The higher refresh rate, off for now, is tried again as a phone that
	// asks for it connects, never while a phone uses the monitor (turning,
	// folding, another rate): a driver that does not take it has the
	// monitor gone for seconds before 60 Hz alone brings it back (seen
	// 2026-12-06).
	if !v.inUse && hz > 60 && v.highDue() {
		v.retry = true // until reload has tried it, or it turns out on (below)
		v.logf("virtual display: %d Hz is tried again", v.High)
	}
	var added [][2]int
	for _, m := range append([][2]int{{w, h}, {h, w}}, extraModes...) {
		if m[0] >= 320 && m[1] >= 320 && m[0] <= 7680 && m[1] <= 7680 && !hasMode(v.modes, m[0], m[1]) {
			v.modes = append([][2]int{m}, v.modes...)
			added = append(added, m)
		}
	}
	// The size in use goes to the front: when the list is full, the sizes a
	// phone only passed through (while folding) fall off its end, not the
	// ones it keeps coming back to.
	before := append([][2]int(nil), v.modes...)
	v.useMode(w, h)
	v.trimModes()
	moved := len(before) != len(v.modes)
	for i := 0; !moved && i < len(before); i++ {
		moved = before[i] != v.modes[i]
	}
	// The size at the rate the phone asks for: a phone with a 90 Hz screen
	// has its sizes offered at 90 instead of High (a reload, the first time).
	rated := v.setRate(w, h, hz)
	if len(added) > 0 || rated || !v.offersAll([][2]int{{w, h}}, true) {
		v.saveModes()
		v.saveRates()
		// When w×h is offered already, only the sizes added (the same size
		// turned, the phone's other sizes) show that the reload is done.
		if err := v.reload([][2]int{{w, h}}, added); err != nil {
			return Monitor{}, 0, 0, err
		}
	} else if moved {
		// Only the order changed: remembered, and written where the driver
		// reads it next time (it offers the same modes now, no reload).
		v.saveModes()
		_ = WriteVDDSettings(v.settings())
	}
	if v.retry {
		// No reload, so the driver offers the size at the higher rate
		// already: it is on.
		v.retry, v.off = false, false
		v.clearNoHigh(v.High)
	}
	dev := FindVirtualDisplay()
	if dev == "" {
		return Monitor{}, 0, 0, errors.New("virtual display not found")
	}
	if hz <= 60 || !ModeAvailableAt(dev, w, h, hz) {
		hz = 60
	}
	// The monitor is the phone's from here on. When it does not take the
	// phone's mode, it is marked again as it was found: not in use (so that
	// Idle puts it back), or in use by the session it was changing for.
	inUse, headless := v.inUse, v.headless
	defer func() {
		if err != nil {
			v.inUse, v.headless = inUse, headless
		}
	}()
	others, oerr := OtherDisplays()
	if oerr != nil {
		v.logf("virtual display: Windows did not say which monitors there are (%v): going by what it said last (other monitors: %v)", oerr, others)
	}
	v.inUse = true
	v.headless = !others
	for i := 0; i < 20; i++ {
		if v.headless {
			err = MakePrimary(dev, w, h, hz)
		} else {
			// Park it diagonally off the primary monitor's bottom-right
			// corner, so the mouse practically never wanders onto it.
			pr := PrimaryRect()
			if isPrimary(dev) {
				pr = RECT{}
			}
			err = SetMode(dev, w, h, int(pr.Right), int(pr.Bottom), hz)
		}
		if err == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil {
		return Monitor{}, 0, 0, err
	}
	var mon Monitor
	if !waitFor(func() bool {
		m, ok := MonitorOf(dev)
		if ok && int(m.Rect.W()) == w && int(m.Rect.H()) == h {
			mon = m
			return true
		}
		return false
	}, 8*time.Second) {
		return Monitor{}, 0, 0, fmt.Errorf("virtual display did not take %dx%d", w, h)
	}
	applied, changed, serr := setScale(dev, scale)
	if serr != nil {
		applied = 0
	}
	if changed {
		// The taskbar takes its height for the new scaling a moment later:
		// the work area is read once it has changed (it does not where
		// there is no taskbar; 300 ms at most).
		work := mon.Work
		pollFor(func() bool {
			m, ok := MonitorOf(dev)
			return ok && m.Work != work
		}, 300*time.Millisecond, 25*time.Millisecond)
	}
	if m, ok := MonitorOf(dev); ok {
		mon = m
	}
	if r := CurrentRate(dev); r > 0 {
		hz = r
	}
	return mon, applied, hz, nil
}

// Deactivate ends the phone's use of the monitor and returns to the idle
// policy (after an error the monitor may still be as a phone had it: see
// Idle).
func (v *VirtualDisplay) Deactivate() error {
	v.mu.Lock()
	v.inUse = false
	v.headless = false
	v.mu.Unlock()
	return v.Idle()
}
