//go:build windows

package host

import (
	"errors"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"palmdesk/internal/win"
)

// The phone's input (the pointer, touches, scrolling, keys, text, its
// clipboard, the windows it brings over or minimizes) is carried out by a
// worker of the session's own, one message after another in the order they
// came (Session.onCtrl). It used to be carried out on the control channel's
// read loop, where a call that waited for another program (a busy window, a
// clipboard whose owner renders a format for a paste) held up everything
// after it, pings too: the phone took the PC for gone, and the session
// ended after 20 s. Now such a call holds up only the input after it, and
// not for good (see inputSlow).

// inputQueue is how many input messages may wait for the worker. A move
// (inputMove) is taken only while fewer than three quarters of that wait;
// anything else while there is room; what finds none is dropped, and the
// read loop never waits. A finger sends 60 to 240 messages a second, so by
// then the worker has been stuck for seconds: the moves that come say
// nothing the next one will not, and the room left keeps a button or a
// touch going down or up, keys and text for as long again. Waiting for room
// instead would hold up the read loop as before; a queue without a bound
// would grow for as long as a program keeps the worker waiting.
const inputQueue = 1024

// inputMsg reports the messages the input worker carries out.
func inputMsg(t string) bool {
	switch t {
	case "pt", "sp", "sc", "mv", "mb", "wh", "text", "key", "paste", "clip", "focus", "winact":
		return true
	}
	return false
}

// inputMove reports input that only says where something is now, or how
// far it moved: one dropped is made up for by the next (or costs a little
// of a scroll).
func inputMove(m ctrlMsg) bool {
	switch m.T {
	case "mv", "wh":
		return true
	case "pt", "sp", "sc":
		return m.A == "m"
	}
	return false
}

// offerInput puts m in ch for the input worker without waiting, and reports
// whether there was room (see inputQueue).
func offerInput(ch chan ctrlMsg, m ctrlMsg) bool {
	if inputMove(m) && len(ch) >= cap(ch)*3/4 {
		return false
	}
	select {
	case ch <- m:
		return true
	default:
		return false
	}
}

// queueInput hands input from the phone to the session's input worker,
// which the first starts, with what watches it. It never waits.
func (s *Session) queueInput(m ctrlMsg) {
	s.mu.Lock()
	if s.inputs == nil {
		s.inputs = make(chan ctrlMsg, inputQueue)
		go s.inputWorker(s.inputs)
		go s.watchInput(s.inputs)
	}
	ch := s.inputs
	s.mu.Unlock()
	if offerInput(ch, m) {
		return
	}
	if s.inDropped.Add(1) == 1 {
		s.log.Printf("input: %d messages from the phone wait to be carried out: input is dropped until they are", len(ch))
		s.sendCtrl(map[string]any{"t": "toast", "s": "电脑忙，刚才的部分操作没有执行"})
	}
}

// inputWorker carries out the phone's input until the session ends (what
// still waits then is dropped), or until the message it is carrying out is
// given up on (see inputSlow): then it stops once that is through.
func (s *Session) inputWorker(ch <-chan ctrlMsg) {
	r := runInputs(s.done, ch, &s.inRun, s.inputOne, func() {
		if s.inDropped.Load() == 0 {
			return
		}
		if n := s.inDropped.Swap(0); n > 0 {
			s.log.Printf("input: caught up; %d messages were dropped meanwhile", n)
		}
	})
	if r != nil {
		s.inLeft.Add(-1)
		s.log.Printf("input: the %q given up on is through after all, after %v", r.t, time.Since(r.since).Round(time.Second))
	}
}

// inputRun is a message an input worker is carrying out, and since when.
type inputRun struct {
	t     string // its type
	since time.Time
}

// runInputs hands the messages of ch to handle one at a time, in their
// order, until done is closed; caughtUp hears each time none is left
// waiting. cur holds the message being handled. When it no longer does
// once handle is through, the message was given up on meanwhile (see
// inputWatch.look) and another worker has taken over: runInputs returns
// its run then, and takes no more.
func runInputs(done <-chan struct{}, ch <-chan ctrlMsg, cur *atomic.Pointer[inputRun], handle func(ctrlMsg), caughtUp func()) *inputRun {
	for {
		select {
		case <-done:
			return nil
		case m := <-ch:
			select {
			case <-done:
				return nil // the session ended while it waited
			default:
			}
			r := &inputRun{t: m.T, since: time.Now()}
			cur.Store(r)
			handle(m)
			if !cur.CompareAndSwap(r, nil) {
				return r
			}
			if len(ch) == 0 {
				caughtUp()
			}
		}
	}
}

// What watchInput does about a message the input worker has been carrying
// out for long. A move, a key or a click takes milliseconds; a paste, which
// first saves what the clipboard holds, a second or so; but a call that
// waits for a program that does not answer (the clipboard's owner, asked
// for a format it makes only when asked, and stuck) may never come back.
// After inputSlow the phone hears that its input waits (once for each such
// message), and the log what for. After inputGiveUp another worker carries
// out the input after it, and the message is left to finish by itself: if
// it ever does, what it does comes late and out of order (a paste lands in
// whatever window is in front by then), where otherwise all the input that
// waited behind it would have come at once after it. Not while inputLeftMax
// messages given up on before still run: something every message waits for
// (a lock they all take) would have one worker after another stuck on it.
const (
	inputSlow    = 10 * time.Second
	inputGiveUp  = 30 * time.Second
	inputLeftMax = 3
)

// watchInput watches the session's input worker, which reads ch, until the
// session ends (see inputSlow).
func (s *Session) watchInput(ch <-chan ctrlMsg) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	w := inputWatch{cur: &s.inRun, left: &s.inLeft}
	for {
		select {
		case <-s.done:
			return
		case now := <-t.C:
			r, warn, giveUp, wait := w.look(now)
			if r == nil {
				continue
			}
			took := now.Sub(r.since).Round(time.Second)
			if giveUp {
				s.log.Printf("input: a %q from the phone has taken %v: given up on (it finishes when it does); another worker goes on with the %d messages waiting", r.t, took, len(ch))
				go s.inputWorker(ch)
				s.sendCtrl(map[string]any{"t": "toast", "s": "不再等没有响应的程序了，之后的操作照常执行"})
				continue
			}
			if warn {
				s.log.Printf("input: a %q from the phone has taken %v so far: the %d messages after it wait", r.t, took, len(ch))
				s.sendCtrl(map[string]any{"t": "toast", "s": "电脑上有程序没有响应，刚才的操作还在等它"})
			}
			if wait {
				s.log.Printf("input: a %q from the phone has taken %v, and %d given up on before still run: the %d messages after it wait for it", r.t, took, s.inLeft.Load(), len(ch))
			}
		}
	}
}

// inputWatch is what watchInput knows of the input worker.
type inputWatch struct {
	cur  *atomic.Pointer[inputRun] // the message the worker is carrying out (runInputs)
	left *atomic.Int32             // messages given up on that still run
	told *inputRun                 // the last message the phone heard of
	kept *inputRun                 // the last message not given up on for inputLeftMax
}

// look looks at the input worker at now: r is the message it is carrying
// out, if any. warn: it has taken inputSlow, and is to be told of (once).
// giveUp: it has taken inputGiveUp, and is given up on, taken out of cur
// (so its worker stops once it is through, see runInputs) and counted in
// left (until then); another worker is to carry out the input after it.
// wait: it has taken that long, and is not given up on, inputLeftMax given
// up on before still running (said once).
func (w *inputWatch) look(now time.Time) (r *inputRun, warn, giveUp, wait bool) {
	r = w.cur.Load()
	if r == nil {
		return nil, false, false, false
	}
	d := now.Sub(r.since)
	if d >= inputSlow && w.told != r {
		w.told, warn = r, true
	}
	switch {
	case d < inputGiveUp:
	case w.left.Load() >= inputLeftMax:
		if w.kept != r {
			w.kept, wait = r, true
		}
	default:
		w.left.Add(1) // before its worker can take it off
		if giveUp = w.cur.CompareAndSwap(r, nil); !giveUp {
			w.left.Add(-1) // it is through just now
		}
	}
	return r, warn, giveUp, wait
}

// inputOne carries out one input message. A panic is logged, and the input
// after it goes on.
func (s *Session) inputOne(m ctrlMsg) {
	defer s.survivePanic("input")
	s.handleCtrl(m)
}

// survivePanic, deferred in a callback pion makes on a goroutine of its
// own, where nothing recovers (a panic there ended the whole host and every
// session), and in the input worker, logs a panic with where it happened;
// the session goes on.
func (s *Session) survivePanic(what string) {
	if r := recover(); r != nil {
		s.log.Printf("%s: panic: %v\n%s", what, r, debug.Stack())
	}
}

// releaseInput lets go of what the session holds down on the PC as it ends
// (see heldButtons), for good: a drag cut off with its connection left the
// button down, its "u" lost, and the next thing the PC's mouse did was a
// drag. The worker stops with the session; input that comes later is
// dropped.
func (s *Session) releaseInput() {
	if b := s.buttons.end(); len(b) > 0 {
		s.log.Printf("input: let go of the mouse button(s) %v held for the phone", b)
	}
}

// windowLeft tells the phone when a window it asked to bring over or to
// minimize was left alone: its program is not responding (nothing waited
// for it), or the window has closed (its card is out of date).
func (s *Session) windowLeft(what string, id uint64, err error) {
	switch {
	case errors.Is(err, win.ErrWindowHung):
		s.log.Printf("%s: window 0x%x is not responding: left alone", what, id)
		s.sendCtrl(map[string]any{"t": "toast", "s": "该窗口没有响应，请稍后再试"})
	case errors.Is(err, win.ErrWindowGone) && what == "focus":
		go s.sendWindowsFull()
	}
}

// notPastedToast is what the phone shows when text it sent was not pasted:
// text of more than one line (only that) goes in through the PC's
// clipboard (see win.TypeOrPaste), which a paste borrows for a moment, and
// could not borrow then. What it says, and has the user do, holds whatever
// kept it (see win.ErrNotPasted). Some of that passes: another program had
// the clipboard open for a moment. Some does not, and every text of more
// than one line sent after it is lost as well: what is on the clipboard
// cannot be saved to be put back (too big, say), for as long as it is
// there; a paste before is stuck, for as long as it is. So the toast does
// not only say to send it again later: text of one line is typed, without
// the clipboard, and goes in whatever is on it.
const notPastedToast = "刚才的多行文字没有粘贴：电脑剪贴板用不了。请稍后再发，或去掉换行再发"

// notPastedEvery is how often at most the phone hears that text it sent was
// not pasted. What keeps one paste from the clipboard keeps the ones right
// after it too (a program that holds it, what cannot be saved, a paste that
// is stuck), and a toast said of the first says it of them; the phone
// shows one for 2 s, and a burst would have it show them one after another
// for long after.
const notPastedEvery = 3 * time.Second

// notPastedSay reports whether the phone is to hear of err, what a "text"
// it sent came to, at now, when it last heard of one at last (zero:
// never): when nothing was pasted and the text is lost unless sent again
// (win.ErrNotPasted), no sooner than notPastedEvery after the last time.
func notPastedSay(err error, last, now time.Time) bool {
	return errors.Is(err, win.ErrNotPasted) && (last.IsZero() || now.Sub(last) >= notPastedEvery)
}

// textNotPasted tells the phone, when err (what a "text" it sent came to)
// says nothing was pasted, as notPastedSay has it. It may run on two input
// workers at once (see inputGiveUp).
func (s *Session) textNotPasted(err error) {
	now := time.Now()
	s.mu.Lock()
	say := notPastedSay(err, s.notPastedAt, now)
	if say {
		s.notPastedAt = now
	}
	s.mu.Unlock()
	if say {
		s.sendCtrl(map[string]any{"t": "toast", "s": notPastedToast})
	}
}

// heldButtons is what the session holds down on the PC's mouse: the
// buttons the phone pressed ("mb d", a drag) and has not let go of, each
// with the modifier keys pressed with it, which stay down until it goes up:
// what a drag does is decided when it is dropped (a Ctrl+drag in Explorer
// copies; with Ctrl let go of right after the press it moved). A button is
// let go of, then its keys, when the phone says ("u"), when it presses or
// clicks again (it holds one button at a time: an "u" was lost), before the
// pointer moves for that (see event), and when the session ends (end), for
// good. A button it does not hold is not let go of: its "d" never went out.
// The zero value is ready to use.
type heldButtons struct {
	mu   sync.Mutex
	held map[string]func() // by button ("l", "r", "m"): lets go of its keys
	off  bool              // ended: nothing is pressed any more
	// For tests: what presses or lets go of a button, and what holds keys
	// down (nil: win.MouseButton, win.HoldModifiers).
	button func(b string, down bool) error
	hold   func(mods []string) func()
}

func (h *heldButtons) fns() (func(string, bool) error, func([]string) func()) {
	button, hold := h.button, h.hold
	if button == nil {
		button = win.MouseButton
	}
	if hold == nil {
		hold = win.HoldModifiers
	}
	return button, hold
}

// event carries out the phone's "mb" a for button b: "d" presses it, "u"
// lets go of it, anything else ("c") clicks it, with the modifier keys mods;
// move (nil: none) first brings the pointer to where that happens. A press
// or a click lets go of what is held before the pointer moves: with its "u"
// lost, the move would drag it, its keys still down, to where this one
// goes, and drop it there (with Ctrl down: a copy).
func (h *heldButtons) event(a, b string, mods []string, move func()) error {
	if a != "u" {
		h.release()
	}
	if move != nil {
		move()
	}
	switch a {
	case "d":
		return h.press(b, mods)
	case "u":
		return h.lift(b)
	}
	return h.click(b, mods)
}

// release lets go of what is held: each button, then its keys.
func (h *heldButtons) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	button, _ := h.fns()
	h.letGoLocked(button)
}

// press presses button b with the modifier keys mods held down until it
// goes up, after letting go of what is held.
func (h *heldButtons) press(b string, mods []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.off {
		return nil
	}
	button, hold := h.fns()
	h.letGoLocked(button)
	release := func() {}
	if len(mods) > 0 {
		release = hold(mods)
	}
	if err := button(b, true); err != nil {
		release()
		return err
	}
	if h.held == nil {
		h.held = map[string]func(){}
	}
	h.held[b] = release
	return nil
}

// lift lets go of button b, then of the keys held with it.
func (h *heldButtons) lift(b string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	release, ok := h.held[b]
	if !ok {
		return nil
	}
	delete(h.held, b)
	button, _ := h.fns()
	err := button(b, false)
	release()
	return err
}

// click presses and lets go of button b with mods held down meanwhile,
// after letting go of what is held.
func (h *heldButtons) click(b string, mods []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.off {
		return nil
	}
	button, hold := h.fns()
	h.letGoLocked(button)
	if len(mods) > 0 {
		defer hold(mods)()
	}
	if err := button(b, true); err != nil {
		return err
	}
	return button(b, false)
}

// end lets go of what is held, and has nothing pressed from now on; it
// returns the buttons it let go of.
func (h *heldButtons) end() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.off = true
	button, _ := h.fns()
	return h.letGoLocked(button)
}

func (h *heldButtons) letGoLocked(button func(string, bool) error) []string {
	var out []string
	for b := range h.held {
		out = append(out, b)
	}
	sort.Strings(out)
	for _, b := range out {
		_ = button(b, false)
		h.held[b]()
	}
	h.held = nil
	return out
}

// backAfter is how long after a touch lifts the pointer it carried along is
// put back (putBack): the lift is through by then.
const backAfter = 80 * time.Millisecond

// putBack puts the pointer back where the phone has it (lastSet; at (x, y)
// while the phone has not said) once a touch that carried the hidden
// pointer along has lifted: a scroll by touch ("sp", or a web page's in
// wheelScroller). Where the phone has it is looked up when the time comes:
// a phone that moved the pointer meanwhile (two fingers' scroll called off
// for a palm, and the finger left moving the pointer on) has it go there,
// not back to where the scroll began, and its own pointer stays where it
// is. A later put back, or a scroll by touch that begins meanwhile
// (panDown), calls it off.
func (s *Session) putBack(x, y int32) {
	seq := s.nextBack()
	time.AfterFunc(backAfter, func() {
		s.ptrMu.Lock()
		defer s.ptrMu.Unlock()
		if to, ok := s.backTarget(seq, [2]int32{x, y}); ok {
			_ = win.MouseMove(to[0], to[1])
		}
	})
}

// nextBack numbers a put back of the pointer, calling off the ones before.
func (s *Session) nextBack() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backSeq++
	return s.backSeq
}

// backTarget says where put back seq takes the pointer: where the phone has
// it, or fallback while it has not said; nowhere when it was called off.
func (s *Session) backTarget(seq int, fallback [2]int32) ([2]int32, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case seq != s.backSeq:
		return [2]int32{}, false
	case s.lastSet == ([2]int32{}):
		return fallback, true
	}
	return s.lastSet, true
}

// panDown begins a scroll by touch at (x, y) of the phone's display: the
// phone puts the touch where it has the pointer, so that is where the
// pointer goes back when the scroll ends (putBack). A put back still to
// come is called off: the fingers ran out of room at the screen's edge and
// gripped again ("u" and "d" back to back), the pointer is still where the
// last touch took it, and the new touch is down already; the next put back
// takes it to the same place.
func (s *Session) panDown(x, y *float64) {
	s.ptrMu.Lock()
	defer s.ptrMu.Unlock()
	s.mu.Lock()
	s.backSeq++
	r, set := s.mon.Rect, s.lastSet
	s.mu.Unlock()
	var p [2]int32
	switch {
	case x != nil && y != nil && r.W() > 0 && r.H() > 0:
		p[0], p[1] = toPixel(r, *x, *y)
	case set == ([2]int32{}):
		_, _, p[0], p[1] = win.Cursor() // the phone has not said: where it is, before the touch takes it
	default:
		return
	}
	s.mu.Lock()
	s.lastSet = p
	s.mu.Unlock()
}

// pointerHome is where the phone has the pointer, which a scroll begins at
// (wheelScroller); while the phone has not said, where the pointer is.
func (s *Session) pointerHome() (int32, int32) {
	s.mu.Lock()
	p := s.lastSet
	s.mu.Unlock()
	if p == ([2]int32{}) {
		_, _, x, y := win.Cursor()
		return x, y
	}
	return p[0], p[1]
}
