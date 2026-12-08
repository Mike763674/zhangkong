//go:build windows

package host

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"palmdesk/internal/win"
)

func TestInputMsg(t *testing.T) {
	for _, k := range []string{"pt", "sp", "sc", "mv", "mb", "wh", "text", "key", "paste", "clip", "focus", "winact"} {
		if !inputMsg(k) {
			t.Errorf("%q is input: it goes to the input worker", k)
		}
	}
	// Pings, the app's comings and goings and the rest are answered on the
	// read loop: a busy window or clipboard must not hold them up.
	for _, k := range []string{"ping", "vis", "end", "log", "reach", "display", "launch", "wins", "apps", "icons", "quality", "audio", "ime", "scale", ""} {
		if inputMsg(k) {
			t.Errorf("%q is not input: it is handled on the read loop", k)
		}
	}
}

func TestOfferInputMovesGiveWayFirst(t *testing.T) {
	ch := make(chan ctrlMsg, 8)
	down := ctrlMsg{T: "mb", A: "d", B: "l"}
	move := ctrlMsg{T: "mv"}
	for i := 0; i < 5; i++ {
		if !offerInput(ch, down) {
			t.Fatalf("message %d refused with %d of 8 waiting", i, len(ch))
		}
	}
	if !offerInput(ch, move) {
		t.Fatal("a move refused with 5 of 8 waiting")
	}
	// Three quarters wait: moves give way, the rest still go in.
	for _, m := range []ctrlMsg{move, {T: "pt", A: "m"}, {T: "sp", A: "m"}, {T: "sc", A: "m"}, {T: "wh"}} {
		if offerInput(ch, m) {
			t.Errorf("%+v taken with 6 of 8 waiting: moves give way to what they cannot make up for", m)
		}
	}
	for _, m := range []ctrlMsg{{T: "pt", A: "u"}, {T: "key", K: "a"}} {
		if !offerInput(ch, m) {
			t.Errorf("%+v refused with room left", m)
		}
	}
	// Full: dropped, never waited for.
	done := make(chan bool)
	go func() { done <- offerInput(ch, ctrlMsg{T: "text", S: "x"}) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("a message taken by a full queue")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("offerInput waited for room")
	}
}

func TestRunInputsInOrderUntilDone(t *testing.T) {
	ch := make(chan ctrlMsg, 16)
	done := make(chan struct{})
	var mu sync.Mutex
	var got []string
	stuck := make(chan struct{})
	first := make(chan struct{})
	handle := func(m ctrlMsg) {
		if m.S == "0" {
			close(first)
			<-stuck // a call that waits for another program
		}
		mu.Lock()
		got = append(got, m.S)
		mu.Unlock()
	}
	caught := 0
	ended := make(chan struct{})
	var cur atomic.Pointer[inputRun]
	go func() {
		if r := runInputs(done, ch, &cur, handle, func() { caught++ }); r != nil {
			t.Errorf("the worker stopped as if %q had been given up on", r.t)
		}
		close(ended)
	}()
	for i := 0; i < 5; i++ {
		if !offerInput(ch, ctrlMsg{T: "key", S: fmt.Sprint(i)}) {
			t.Fatalf("message %d refused", i)
		}
	}
	<-first
	close(stuck)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d of 5 messages carried out", n)
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	if !reflect.DeepEqual(got, []string{"0", "1", "2", "3", "4"}) {
		t.Errorf("carried out in the order %v", got)
	}
	mu.Unlock()

	// The session ends while the worker is stuck: what waits is dropped.
	stuck2 := make(chan struct{})
	busy := make(chan struct{})
	handle2 := func(m ctrlMsg) {
		if m.S == "stuck" {
			close(busy)
			<-stuck2
		}
		mu.Lock()
		got = append(got, m.S)
		mu.Unlock()
	}
	close(done)
	<-ended
	if caught == 0 {
		t.Error("caughtUp never heard that the queue was empty")
	}
	done2 := make(chan struct{})
	ended2 := make(chan struct{})
	ch2 := make(chan ctrlMsg, 16)
	var cur2 atomic.Pointer[inputRun]
	go func() {
		runInputs(done2, ch2, &cur2, handle2, func() {})
		close(ended2)
	}()
	offerInput(ch2, ctrlMsg{T: "mb", S: "stuck"})
	<-busy
	offerInput(ch2, ctrlMsg{T: "mb", S: "after"})
	close(done2)
	close(stuck2)
	select {
	case <-ended2:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not end with the session")
	}
	mu.Lock()
	defer mu.Unlock()
	if got[len(got)-1] != "stuck" {
		t.Errorf("input carried out after the session ended: %v", got)
	}
}

// A message the worker carries out for long (a call that waits for a
// program that does not answer): the phone hears of it after inputSlow;
// after inputGiveUp another worker carries out the input after it, in
// order, and the stuck one stops once its call is through, taking nothing
// more.
func TestStuckInputGivenUpOn(t *testing.T) {
	ch := make(chan ctrlMsg, 16)
	done := make(chan struct{})
	defer close(done)
	var cur atomic.Pointer[inputRun]
	var left atomic.Int32
	stuck := make(chan struct{})
	handled := make(chan string, 16)
	handle := func(m ctrlMsg) {
		if m.S == "stuck" {
			handled <- "stuck: waits"
			<-stuck
		}
		handled <- m.S
	}
	next := func(what string) string {
		t.Helper()
		select {
		case s := <-handled:
			return s
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: nothing carried out", what)
			return ""
		}
	}
	w := inputWatch{cur: &cur, left: &left}
	if got, warn, giveUp, wait := w.look(time.Now().Add(time.Hour)); got != nil || warn || giveUp || wait {
		t.Errorf("nothing carried out, yet looked at %+v: warn %v, give up %v, wait %v", got, warn, giveUp, wait)
	}
	stopped := make(chan *inputRun, 2)
	worker := func() { stopped <- runInputs(done, ch, &cur, handle, func() {}) }
	go worker()
	offerInput(ch, ctrlMsg{T: "text", S: "stuck"})
	if got := next("the paste"); got != "stuck: waits" {
		t.Fatalf("carried out %q first", got)
	}
	offerInput(ch, ctrlMsg{T: "key", S: "a"})
	offerInput(ch, ctrlMsg{T: "key", S: "b"})
	r := cur.Load()
	if r == nil || r.t != "text" {
		t.Fatalf("the message being carried out is %+v, want the text", r)
	}

	look := func(after time.Duration) (warn, giveUp, wait bool) {
		t.Helper()
		got, warn, giveUp, wait := w.look(r.since.Add(after))
		if got != r {
			t.Errorf("looked at %+v, want %+v", got, r)
		}
		return warn, giveUp, wait
	}
	if warn, giveUp, wait := look(inputSlow - time.Millisecond); warn || giveUp || wait {
		t.Errorf("before inputSlow: warn %v, give up %v, wait %v", warn, giveUp, wait)
	}
	if warn, giveUp, wait := look(inputSlow); !warn || giveUp || wait {
		t.Errorf("at inputSlow: warn %v, give up %v, wait %v; want the phone told", warn, giveUp, wait)
	}
	if warn, giveUp, _ := look(inputGiveUp - time.Millisecond); warn || giveUp {
		t.Errorf("before inputGiveUp: warn %v (told again), give up %v", warn, giveUp)
	}
	select {
	case s := <-handled:
		t.Fatalf("%q carried out while the message before it runs", s)
	default:
	}

	// Given up on: another worker carries out the input after it, in order.
	if _, giveUp, wait := look(inputGiveUp); !giveUp || wait || cur.Load() != nil || left.Load() != 1 {
		t.Fatalf("at inputGiveUp: give up %v, wait %v, still current %v, %d left; want it given up on", giveUp, wait, cur.Load() != nil, left.Load())
	}
	go worker()
	if a, b := next("the input after it"), next("the input after it"); a != "a" || b != "b" {
		t.Errorf("then carried out %q, %q; want a, b", a, b)
	}
	// Its call comes back: the message is through, and its worker stops.
	close(stuck)
	if got := next("the stuck paste"); got != "stuck" {
		t.Errorf("%q carried out, want the stuck paste", got)
	}
	select {
	case got := <-stopped:
		if got != r {
			t.Errorf("the worker given up on stopped with %+v, want %+v", got, r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker given up on did not stop")
	}
	offerInput(ch, ctrlMsg{T: "key", S: "c"})
	if got := next("the next key"); got != "c" {
		t.Errorf("then %q, want c", got)
	}
	select {
	case got := <-stopped:
		t.Errorf("the worker that took over stopped too (%+v)", got)
	default:
	}
}

// No more than inputLeftMax messages given up on run at once: past that the
// input waits for the message (and the log hears so once), until one of
// them is through.
func TestStuckInputGiveUpCapped(t *testing.T) {
	var cur atomic.Pointer[inputRun]
	var left atomic.Int32
	left.Store(inputLeftMax)
	r := &inputRun{t: "clip", since: time.Now()}
	cur.Store(r)
	w := inputWatch{cur: &cur, left: &left}
	if _, warn, giveUp, wait := w.look(r.since.Add(inputGiveUp)); !warn || giveUp || !wait || cur.Load() != r {
		t.Errorf("with %d left: warn %v, give up %v, wait %v; want told, and waited for", inputLeftMax, warn, giveUp, wait)
	}
	if _, warn, giveUp, wait := w.look(r.since.Add(inputGiveUp + time.Second)); warn || giveUp || wait {
		t.Errorf("looked again: warn %v, give up %v, wait %v; want nothing new", warn, giveUp, wait)
	}
	left.Add(-1) // one of them is through
	if _, _, giveUp, wait := w.look(r.since.Add(inputGiveUp + 2*time.Second)); !giveUp || wait || cur.Load() != nil || left.Load() != inputLeftMax {
		t.Errorf("one through: give up %v, wait %v, %d left; want it given up on", giveUp, wait, left.Load())
	}
}

func TestOnCtrlQueuesInputAndDropsItOnceClosed(t *testing.T) {
	s := &Session{done: make(chan struct{}), log: log.New(io.Discard, "", 0), inputs: make(chan ctrlMsg, 8)}
	for _, m := range []string{`{"t":"mv","x":0.1,"y":0.2}`, `{"t":"mb","b":"l","a":"d"}`, `{"t":"ping","ts":5}`, `{"t":"text","s":"hi"}`} {
		s.onCtrl([]byte(m))
	}
	if s.lastCtrl.IsZero() {
		t.Error("the phone's word not noted (watchAlive)")
	}
	var got []string
	for len(s.inputs) > 0 {
		m := <-s.inputs
		got = append(got, m.T+m.A)
	}
	if want := []string{"mv", "mbd", "text"}; !reflect.DeepEqual(got, want) {
		t.Errorf("queued %v, want %v (a ping is answered on the read loop)", got, want)
	}
	close(s.done)
	s.onCtrl([]byte(`{"t":"mb","b":"l","a":"d"}`))
	if len(s.inputs) != 0 {
		t.Error("input queued after the session ended")
	}
}

// The phone hears that text it sent was not pasted (it keeps no copy), for
// whatever kept the paste from the clipboard (all of it in an error that
// wraps win.ErrNotPasted), once for text that fails in a row, and again
// for text that fails once that toast has had its time; never for text
// that went in, or failed otherwise.
func TestNotPastedSay(t *testing.T) {
	t0 := time.Now()
	busy := errors.New("clipboard busy")
	unsaved := fmt.Errorf("%w: saving what is on the clipboard: %w", win.ErrNotPasted, busy)
	for _, c := range []struct {
		why       string
		err       error
		last, now time.Time
		want      bool
	}{
		{"typed or pasted", nil, time.Time{}, t0, false},
		{"typing failed", errors.New("SendInput: access denied"), time.Time{}, t0, false},
		{"pasted, Ctrl+V failed", fmt.Errorf("pressing Ctrl+V: %w", errors.New("SendInput: 0 of 4")), time.Time{}, t0, false},
		{"the clipboard busy, not said of a paste", busy, time.Time{}, t0, false},
		{"not pasted, the first", unsaved, time.Time{}, t0, true},
		{"not pasted, the error itself", win.ErrNotPasted, time.Time{}, t0, true},
		{"not pasted, wrapped again", fmt.Errorf("text: %w", unsaved), time.Time{}, t0, true},
		{"not pasted, joined", errors.Join(errors.New("other"), unsaved), time.Time{}, t0, true},
		{"not pasted, with the last", unsaved, t0, t0, false},
		{"not pasted, right after the last", unsaved, t0, t0.Add(notPastedEvery - time.Millisecond), false},
		{"not pasted, the last long gone", unsaved, t0, t0.Add(notPastedEvery), true},
		{"typing failed, the last long gone", errors.New("SendInput"), t0, t0.Add(time.Hour), false},
	} {
		if got := notPastedSay(c.err, c.last, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", c.why, got, c.want)
		}
	}
}

// Text not pasted in a row makes one toast on the phone, and more of it,
// once that has had its time, another. Text that went in, or failed
// otherwise, makes none, with no toast before as with one long gone, nor
// keeps the next text not pasted from making one.
func TestTextNotPastedToast(t *testing.T) {
	p := newPair(t, 262144, 0)
	s := p.session()
	notPasted := fmt.Errorf("%w: putting the text on the clipboard: %w", win.ErrNotPasted, errors.New("clipboard busy"))
	typingFailed := errors.New("SendInput: access denied")
	toastAt := func() time.Time {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.notPastedAt
	}
	wantToast := func(why string) {
		t.Helper()
		if m := p.nextMsg(t, 5*time.Second); m.T != "toast" || m.S != notPastedToast {
			t.Fatalf("%s: %+v came, want the toast %q", why, m, notPastedToast)
		}
	}
	wantNothing := func(why string) {
		t.Helper()
		if m := p.nextMsg(t, 300*time.Millisecond); m.T != "" {
			t.Fatalf("%s: %+v came, want nothing", why, m)
		}
	}

	s.textNotPasted(nil)
	s.textNotPasted(typingFailed)
	if at := toastAt(); !at.IsZero() {
		t.Fatalf("typed, or typing failed: the phone heard of text not pasted at %v", at)
	}
	wantNothing("typed, or typing failed")

	for i := 0; i < 5; i++ {
		s.textNotPasted(notPasted)
	}
	wantToast("five not pasted in a row")
	wantNothing("five not pasted in a row, after the toast")

	s.mu.Lock()
	s.notPastedAt = s.notPastedAt.Add(-notPastedEvery) // the toast has had its time
	s.mu.Unlock()
	last := toastAt()
	s.textNotPasted(typingFailed)
	if at := toastAt(); !at.Equal(last) {
		t.Fatalf("typing failed, the toast long gone: the phone heard of text not pasted at %v", at)
	}
	wantNothing("typing failed, the toast long gone")
	s.textNotPasted(notPasted)
	wantToast("not pasted again, the toast long gone")
	wantNothing("not pasted again, after the toast")
}

func TestSurvivePanic(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{log: log.New(&buf, "", 0)}
	func() {
		defer s.survivePanic("control channel")
		var m map[string]int
		m["x"]++ // a nil map: panics
	}()
	if out := buf.String(); !strings.Contains(out, "control channel: panic:") || !strings.Contains(out, "TestSurvivePanic") {
		t.Errorf("logged %q; want the panic and where it happened", out)
	}
}

// fakeMouse records what heldButtons does with the mouse and the keys.
type fakeMouse struct {
	ev   []string
	fail map[string]bool // buttons whose press fails
}

func (f *fakeMouse) buttons() *heldButtons {
	return &heldButtons{
		button: func(b string, down bool) error {
			if down && f.fail[b] {
				return errors.New("refused")
			}
			f.ev = append(f.ev, fmt.Sprintf("%s %v", b, map[bool]string{true: "down", false: "up"}[down]))
			return nil
		},
		hold: func(mods []string) func() {
			f.ev = append(f.ev, strings.Join(mods, "+")+" down")
			return func() { f.ev = append(f.ev, strings.Join(mods, "+")+" up") }
		},
	}
}

func (f *fakeMouse) took(t *testing.T, what string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(f.ev, want) && !(len(f.ev) == 0 && len(want) == 0) {
		t.Errorf("%s: %q, want %q", what, f.ev, want)
	}
	f.ev = nil
}

func TestHeldButtonsKeepModifiersToTheDrop(t *testing.T) {
	f := &fakeMouse{}
	h := f.buttons()
	if err := h.press("l", []string{"ctrl"}); err != nil {
		t.Fatal(err)
	}
	f.took(t, "a Ctrl+drag picked up", "ctrl down", "l down")
	if err := h.lift("l"); err != nil {
		t.Fatal(err)
	}
	// Ctrl is still down when the drag is dropped: a copy, not a move.
	f.took(t, "dropped", "l up", "ctrl up")
	if err := h.lift("l"); err != nil {
		t.Fatal(err)
	}
	f.took(t, "an up for a button not held")
}

func TestHeldButtonsLostUp(t *testing.T) {
	f := &fakeMouse{}
	h := f.buttons()
	_ = h.press("l", []string{"shift"})
	f.ev = nil
	// Its "u" was lost: the next press lets go of it first.
	_ = h.press("l", nil)
	f.took(t, "pressed again", "l up", "shift up", "l down")
	// And a click too.
	_ = h.click("r", []string{"alt"})
	f.took(t, "a click while it is held", "l up", "alt down", "r down", "r up", "alt up")
	_ = h.lift("l")
	f.took(t, "its late up")
}

// With an "u" lost, what is held goes up, its keys too, before the pointer
// moves for the next press or click: else the move drags it, Ctrl and all,
// to where that one goes, and drops it there.
func TestHeldButtonsLetGoBeforeThePointerMoves(t *testing.T) {
	f := &fakeMouse{}
	h := f.buttons()
	move := func() { f.ev = append(f.ev, "move") }
	if err := h.event("d", "l", []string{"ctrl"}, move); err != nil {
		t.Fatal(err)
	}
	f.took(t, "a Ctrl+drag picked up", "move", "ctrl down", "l down")
	// Its "u" was lost: the next click lets go of it where it is.
	if err := h.event("c", "r", nil, move); err != nil {
		t.Fatal(err)
	}
	f.took(t, "a click while it is held", "l up", "ctrl up", "move", "r down", "r up")
	// And the next press.
	_ = h.event("d", "l", []string{"shift"}, move)
	f.ev = nil
	_ = h.event("d", "m", nil, move)
	f.took(t, "a press while one is held", "l up", "shift up", "move", "m down")
	// An "u" is dropped where the finger lifts: the pointer goes there
	// first, the button still down.
	_ = h.event("u", "m", nil, move)
	f.took(t, "dropped", "move", "m up")
	// Without a position the pointer stays.
	_ = h.event("c", "l", []string{"ctrl"}, nil)
	f.took(t, "a click where the pointer is", "ctrl down", "l down", "l up", "ctrl up")
}

func TestHeldButtonsEnd(t *testing.T) {
	f := &fakeMouse{}
	h := f.buttons()
	_ = h.press("l", []string{"ctrl", "shift"})
	f.ev = nil
	if got := h.end(); !reflect.DeepEqual(got, []string{"l"}) {
		t.Errorf("end let go of %v, want [l]", got)
	}
	f.took(t, "the session ended mid-drag", "l up", "ctrl+shift up")
	// Input carried out after the end presses nothing.
	_ = h.press("l", []string{"ctrl"})
	_ = h.click("l", nil)
	_ = h.lift("l")
	f.took(t, "after the end")
	if got := h.end(); len(got) != 0 {
		t.Errorf("a second end let go of %v", got)
	}
}

func TestHeldButtonsFailedPress(t *testing.T) {
	f := &fakeMouse{fail: map[string]bool{"x": true}}
	h := f.buttons()
	if err := h.press("x", []string{"ctrl"}); err == nil {
		t.Error("a failed press said nothing")
	}
	f.took(t, "a press that failed", "ctrl down", "ctrl up")
	if got := h.end(); len(got) != 0 {
		t.Errorf("a press that failed is held: %v", got)
	}
}

func TestPutBackGoesWhereThePhoneHasThePointer(t *testing.T) {
	s := &Session{mon: win.Monitor{Rect: win.RECT{Left: 100, Top: 0, Right: 1101, Bottom: 501}}}
	start := [2]int32{7, 7} // where a scroll began, for a phone that never said
	seq := s.nextBack()
	if to, ok := s.backTarget(seq, start); !ok || to != start {
		t.Errorf("the phone never said: back to %v %v, want %v", to, ok, start)
	}
	s.lastSet = [2]int32{300, 200}
	if to, ok := s.backTarget(seq, start); !ok || to != s.lastSet {
		t.Errorf("back to %v %v, want where the phone has it, %v", to, ok, s.lastSet)
	}
	// The phone moved the pointer since the scroll (a palm called off two
	// fingers, the one left moves on): it goes there, not back.
	s.lastSet = [2]int32{640, 410}
	if to, ok := s.backTarget(seq, start); !ok || to != s.lastSet {
		t.Errorf("after the phone moved it: back to %v %v, want %v", to, ok, s.lastSet)
	}
	// A later put back takes over.
	seq2 := s.nextBack()
	if _, ok := s.backTarget(seq, start); ok {
		t.Error("an earlier put back still goes")
	}
	// The fingers grip again at the screen's edge ("u" then "d"): the put
	// back of the "u" is called off, and the next one goes where the phone
	// puts the new touch, its pointer.
	x, y := 0.5, 0.25
	s.panDown(&x, &y)
	if _, ok := s.backTarget(seq2, start); ok {
		t.Error("the put back of the grip before still goes")
	}
	want := [2]int32{100 + 500, 125}
	if s.lastSet != want {
		t.Errorf("the scroll began at %v, want %v", s.lastSet, want)
	}
	seq3 := s.nextBack()
	if to, ok := s.backTarget(seq3, start); !ok || to != want {
		t.Errorf("after the regrip: back to %v %v, want %v", to, ok, want)
	}
	// A "d" without a position keeps where the phone has the pointer.
	s.panDown(nil, nil)
	if s.lastSet != want {
		t.Errorf("a d without a position moved the home to %v", s.lastSet)
	}
}
