//go:build windows

package host

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"palmdesk/internal/win"
)

// fakeClip stands in for the PC's clipboard where the phone's copies come
// (clipHooks): its change counter, whether text goes on it, and what went
// on it and what was pasted, in order. The real one is never touched.
type fakeClip struct {
	mu      sync.Mutex
	seq     uintptr
	fail    error  // what putting text on it comes to (nil: it goes on)
	onShare func() // called as text is put on, before it goes or fails
	did     []string
}

func (f *fakeClip) hooks() clipHooks {
	return clipHooks{
		seq: func() uintptr {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.seq
		},
		share: func(text string, private bool) error {
			f.mu.Lock()
			on := f.onShare
			f.mu.Unlock()
			if on != nil {
				on()
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if private {
				text += " (private)"
			}
			if f.fail != nil {
				f.did = append(f.did, "not put "+text)
				return f.fail
			}
			f.seq++
			f.did = append(f.did, "put "+text)
			return nil
		},
		paste: func() error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.did = append(f.did, "paste")
			return nil
		},
	}
}

// set has the clipboard at change seq, and putting text on it come to fail.
func (f *fakeClip) set(seq uintptr, fail error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq, f.fail = seq, fail
}

// took is what went on the clipboard and was pasted since last asked.
func (f *fakeClip) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.did
	f.did = nil
	return d
}

func wantDid(t *testing.T, f *fakeClip, why string, want ...string) {
	t.Helper()
	if got := f.took(); !slices.Equal(got, want) {
		t.Fatalf("%s: %q, want %q", why, got, want)
	}
}

// clipSession is a session whose clipboard is f, logging to logged, and
// sending on p's control channel (p nil: nothing goes).
func clipSession(p *pair, f *fakeClip, logged io.Writer) *Session {
	s := &Session{log: log.New(logged, "", 0), done: make(chan struct{}), clipKick: make(chan struct{}, 1), clipHooks: f.hooks()}
	if p != nil {
		s.pc, s.ctrl = p.host, p.ctrl
	}
	return s
}

// phoneNote is what these tests look at of a message on the phone's end:
// also marks that none of the messages they want has ("noclip" is a
// message of its own, see noClip).
type phoneNote struct {
	T      string `json:"t"`
	S      string `json:"s"`
	NoClip bool   `json:"noclip"`
	Clip   bool   `json:"clip"`
}

// nextNote is the next message on p's phone end, or none (T "") when none
// comes within wait.
func nextNote(t *testing.T, p *pair, wait time.Duration) (m phoneNote) {
	t.Helper()
	select {
	case b := <-p.got:
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%.80q: %v", b, err)
		}
	case <-time.After(wait):
	}
	return m
}

// kicked reports whether the clipboard watcher was kicked (kickClip), and
// takes the kick.
func kicked(s *Session) bool {
	select {
	case <-s.clipKick:
		return true
	default:
		return false
	}
}

// The phone's copy does not go over the PC's when older than a copy the
// user made there, as the watcher accounted for the clipboard last. It
// does when the clipboard changed since (not known to be the user's),
// holds what this program put there or what was there before the session,
// or where the change counter cannot be read.
func TestPCNewer(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name            string
		cur, seq        uintptr
		userAt, phoneAt time.Time
		want            bool
	}{
		{"the user's copy on the PC is newer", 7, 7, t0, t0.Add(-time.Second), true},
		{"the phone's copy is newer", 7, 7, t0, t0.Add(time.Second), false},
		{"made at the same moment", 7, 7, t0, t0, false},
		{"this program's own, or there before the session", 7, 7, time.Time{}, t0.Add(-time.Hour), false},
		{"changed since the watcher looked", 8, 7, t0, t0.Add(-time.Second), false},
		{"the counter cannot be read", 0, 0, t0, t0.Add(-time.Second), false},
	} {
		if got := pcNewer(c.cur, c.seq, c.userAt, c.phoneAt); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// What the watcher looks at is a copy of the user's but for this
// program's own change, and the clipboard emptied (a password manager
// clearing its copy), which is no copy newer than the phone's.
func TestUserCopy(t *testing.T) {
	for kind, want := range map[win.ClipKind]bool{
		win.ClipSame:    false,
		win.ClipText:    true,
		win.ClipNoText:  true,
		win.ClipPrivate: true,
		win.ClipLong:    true,
		win.ClipEmpty:   false,
	} {
		if got := userCopy(kind); got != want {
			t.Errorf("kind %d: %v, want %v", kind, got, want)
		}
	}
}

// The watcher looks at what the clipboard holds even when it did not
// change (from 0) when the phone is to hear of it again, unless the phone
// heard of that very change.
func TestLookFrom(t *testing.T) {
	for _, c := range []struct {
		name            string
		seq, seen, told uintptr
		again           bool
		want            uintptr
	}{
		{"a look as any", 5, 6, 0, false, 5},
		{"again, of a change the phone did not hear of", 6, 6, 5, true, 0},
		{"again, the phone heard of nothing yet", 6, 6, 0, true, 0},
		{"again, of the change the phone heard of", 6, 6, 6, true, 6},
	} {
		if got := lookFrom(c.seq, c.seen, c.told, c.again); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// The account of whose copy the clipboard holds, and since when: what was
// there as the watcher starts is no copy of the user's; a change noted
// while the app is away is taken for one, and a look tells what it is;
// what the phone sent that went on is this program's own, at the change
// counter the watcher reads next. What the watcher found before that went
// on does not count.
func TestClipAccounting(t *testing.T) {
	s := &Session{log: log.New(io.Discard, "", 0)}
	want := func(why string, seq uintptr, userAt time.Time, ownNew bool) {
		t.Helper()
		s.mu.Lock()
		gs, gu, gn := s.clipSeq, s.clipUserAt, s.clipOwnNew
		s.mu.Unlock()
		if gs != seq || !gu.Equal(userAt) || gn != ownNew {
			t.Fatalf("%s: at %d, the user's copy of %v, own change waiting %v; want %d, %v, %v", why, gs, gu, gn, seq, userAt, ownNew)
		}
	}
	gen := func() int { return s.clipMarkNow().gen }
	t0 := time.Now()
	var never time.Time

	s.clipStart(10, gen())
	want("as the watcher starts", 10, never, false)
	s.clipNoted(11, t0, gen())
	want("a change while the app is away", 11, t0, false)
	s.clipNoted(11, t0.Add(time.Second), gen())
	want("no change since", 11, t0, false)
	s.clipNoted(0, t0.Add(time.Second), gen())
	want("a counter that cannot be read", 11, t0, false)
	s.clipLooked(12, false, t0.Add(time.Second), gen())
	want("this program's own, or emptied", 12, never, false)
	t1 := t0.Add(2 * time.Second)
	s.clipLooked(13, true, t1, gen())
	want("the user's copy", 13, t1, false)

	was := gen()
	s.clipTook(keyOf("the phone's"))
	want("the phone's copy went on", 13, never, true)
	s.clipNoted(14, t1.Add(time.Second), was)
	s.clipLooked(14, true, t1.Add(time.Second), was)
	s.clipOwnSeen(14, was)
	want("found before it went on", 13, never, true)
	s.clipOwnSeen(14, gen())
	want("its change counter read", 14, never, false)
	s.clipNoted(14, t1.Add(time.Second), gen())
	want("no change since it went on", 14, never, false)
	s.clipOwnSeen(15, gen())
	want("nothing of its own waits", 14, never, false)
	t2 := t1.Add(2 * time.Second)
	s.clipNoted(15, t2, gen())
	want("a change after it, while the app is away", 15, t2, false)

	// Files from the phone that go on as the watcher starts: the counter
	// it reads may be from before, and the one of its first look counts.
	s = &Session{}
	start := gen()
	s.clipTook(clipKey{})
	s.clipStart(20, start)
	want("files went on as the watcher started", 20, never, true)
	s.clipOwnSeen(21, gen())
	want("the watcher's first look", 21, never, false)
	// Files that went on before it started: the counter it reads is theirs.
	s = &Session{}
	s.clipTook(clipKey{})
	s.clipStart(30, gen())
	want("files went on before the watcher started", 30, never, false)
}

// Text from the phone that could not go on the clipboard is older than a
// copy the user makes on the PC after it: it is not tried again then. A
// copy of the user's from before it, this program's own change, or the
// clipboard emptied leave it.
func TestUnputOlderThanAPCCopy(t *testing.T) {
	s := &Session{log: log.New(io.Discard, "", 0)}
	t0 := time.Now()
	c := &phoneCopy{text: "x", at: t0}
	s.mu.Lock()
	s.unput = c
	s.mu.Unlock()
	kept := func(why string, want bool) {
		t.Helper()
		s.mu.Lock()
		got := s.unput == c
		s.mu.Unlock()
		if got != want {
			t.Fatalf("%s: kept %v, want %v", why, got, want)
		}
	}
	gen := s.clipMarkNow().gen
	s.clipLooked(1, true, t0.Add(-time.Second), gen)
	kept("the user's copy, made before", true)
	s.clipLooked(2, false, t0.Add(time.Second), gen)
	kept("this program's own, or emptied", true)
	s.clipNoted(3, t0.Add(time.Second), gen)
	kept("a change noted while the app is away, after it", false)
}

// A copy from the phone that crossed a newer one the user made on the PC
// (pushed before the phone heard of that) does not go over it: the PC
// keeps its own, and the watcher looks at once, to tell the phone of it
// again. A newer one goes on, as do one that says no age (phones before
// core 19, text shared to the phone), one where the clipboard changed
// since the watcher looked or holds this program's own, and one of an age
// below 0; the largest age overflows nothing (a copy that old is older
// than the PC's).
func TestPhoneCopyCrossing(t *testing.T) {
	p := newPair(t, 262144, 0)
	f := &fakeClip{}
	var logged syncBuffer
	s := clipSession(p, f, &logged)
	age := func(ms int64) *int64 { return &ms }
	// pcCopy is the watcher finding at change seq the user's copy, made a
	// second ago.
	pcCopy := func(seq uintptr) {
		f.set(seq, nil)
		s.clipLooked(seq, true, time.Now().Add(-time.Second), s.clipMarkNow().gen)
	}

	pcCopy(6)
	s.clipHeard(keyOf("the PC's"), s.clipMarkNow().gen)
	s.phoneCopied("older", false, age(3000))
	wantDid(t, f, "copied on the phone before the PC's copy")
	if !kicked(s) {
		t.Fatal("the watcher was not kicked")
	}
	if !s.takeClipAgain() {
		t.Fatal("the phone is not to hear of the PC's copy again")
	}
	if s.takeClipAgain() {
		t.Fatal("the phone is to hear of the PC's copy again twice")
	}
	if s.clipMarkNow().last != (clipKey{}) {
		t.Fatal("clipLast is still the PC's text: the phone, which takes the PC to have its own copy now, would not hear of it")
	}
	if l := logged.String(); !strings.Contains(l, "clipboard: the phone's copy (5 bytes, made 3s ago) not put on the clipboard: the user copied on the PC since, which the phone is to have") {
		t.Fatalf("the log: %q", l)
	}

	s.phoneCopied("newer", false, age(200))
	wantDid(t, f, "copied on the phone after the PC's copy", "put newer")
	if s.clipMarkNow().last != keyOf("newer") {
		t.Fatal("clipLast is not the phone's text")
	}
	s.phoneCopied("older still", false, age(60_000))
	wantDid(t, f, "over this program's own", "put older still")

	pcCopy(10)
	s.phoneCopied("no age", true, nil)
	wantDid(t, f, "no age", "put no age (private)")

	pcCopy(20)
	f.set(21, nil)
	s.phoneCopied("changed", false, age(3000))
	wantDid(t, f, "the clipboard changed since the watcher looked", "put changed")

	pcCopy(30)
	s.phoneCopied("future", false, age(-5000))
	wantDid(t, f, "an age below 0", "put future")

	pcCopy(40)
	s.phoneCopied("ancient", false, age(math.MaxInt64))
	wantDid(t, f, "the oldest age")
	if !kicked(s) || !s.takeClipAgain() {
		t.Fatal("the oldest age: the phone is not to hear of the PC's copy again")
	}

	s.phoneCopied(strings.Repeat("x", maxClipText+1), false, nil)
	wantDid(t, f, "too big")
	if m := nextNote(t, p, 150*time.Millisecond); m.T != "" {
		t.Fatalf("the phone was sent %+v", m)
	}
}

// Text from the phone that cannot go on the clipboard (busy) is kept, and
// the phone hears so; a paste tries it again first, and pastes nothing
// while it still cannot go on (the clipboard holds something older), and
// the phone hears that. Each time in a "noclip" of its own, which has a
// phone from core 19 on send its copy again: also two failures within
// notPastedEvery, the toast of the second held back (a toast says it at
// most once in that time). The toast is not marked "clip" (shown also
// where the phone does not share its clipboard: shared text comes too).
func TestPhoneCopyNotPut(t *testing.T) {
	p := newPair(t, 262144, 0)
	busy := errors.New("the clipboard is busy")
	f := &fakeClip{seq: 1, fail: busy}
	var logged syncBuffer
	s := clipSession(p, f, &logged)
	// wantNoClip has the phone hear that its text did not go on, and see
	// toast (none: "").
	wantNoClip := func(why, toast string) {
		t.Helper()
		if m := nextNote(t, p, 5*time.Second); m != (phoneNote{T: "noclip"}) {
			t.Fatalf("%s: %+v came, want a noclip", why, m)
		}
		if toast == "" {
			if m := nextNote(t, p, 150*time.Millisecond); m.T != "" {
				t.Fatalf("%s: %+v came after the noclip, want nothing", why, m)
			}
			return
		}
		if m := nextNote(t, p, 5*time.Second); m != (phoneNote{T: "toast", S: toast}) {
			t.Fatalf("%s: %+v came after the noclip, want a toast %q", why, m, toast)
		}
	}
	wantNothing := func(why string) {
		t.Helper()
		if m := nextNote(t, p, 150*time.Millisecond); m.T != "" {
			t.Fatalf("%s: %+v came", why, m)
		}
	}

	s.phoneCopied("first", false, nil)
	wantDid(t, f, "busy", "not put first")
	wantNoClip("busy", unputToast)
	s.phoneCopied("second", true, nil)
	wantDid(t, f, "busy again", "not put second (private)")
	wantNoClip("busy again, right after", "")

	s.pasteFromPhone()
	wantDid(t, f, "pasted while busy", "not put second (private)")
	wantNoClip("pasted while busy", unpastedToast)
	if l := logged.String(); !strings.Contains(l, "paste: the phone's copy could not go on the clipboard (the clipboard is busy): not pasted") {
		t.Fatalf("the log: %q", l)
	}
	s.pasteFromPhone()
	wantDid(t, f, "pasted again while busy", "not put second (private)")
	wantNoClip("pasted again while busy, right after", "")

	f.set(1, nil)
	s.pasteFromPhone()
	wantDid(t, f, "pasted once it is free", "put second (private)", "paste")
	if s.clipMarkNow().last != keyOf("second") {
		t.Fatal("clipLast is not the phone's text")
	}
	if l := logged.String(); !strings.Contains(l, "paste: the phone's copy went on the clipboard when tried again") {
		t.Fatalf("the log: %q", l)
	}
	s.pasteFromPhone()
	wantDid(t, f, "pasted again", "paste")
	wantNothing("once free")

	f.set(2, busy)
	s.mu.Lock()
	s.unputSaid = s.unputSaid.Add(-notPastedEvery)
	s.mu.Unlock()
	s.phoneCopied("third", false, nil)
	wantDid(t, f, "busy, later", "not put third")
	wantNoClip("busy, later", unputToast)
}

// Text from the phone that could not go on the clipboard is tried again
// for unputKeep after it last failed to, and not once something newer went
// on: files from the phone, a copy from it that went on, the user's copy
// on the PC (after it), or the PC's copy kept over an older one from the
// phone. Then a paste pastes what the clipboard holds, also when that went
// on while the text was tried again.
func TestUnputDropped(t *testing.T) {
	busy := errors.New("busy")
	f := &fakeClip{seq: 1, fail: busy}
	var logged syncBuffer
	s := clipSession(nil, f, &logged)
	unput := func() *phoneCopy {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.unput
	}
	notPut := func(text string) {
		t.Helper()
		f.set(1, busy)
		s.phoneCopied(text, false, nil)
		wantDid(t, f, text, "not put "+text)
		if c := unput(); c == nil || c.text != text {
			t.Fatalf("%s: not kept", text)
		}
	}
	dropped := func(why string) {
		t.Helper()
		if unput() != nil {
			t.Fatalf("%s: still kept", why)
		}
		s.pasteFromPhone()
		wantDid(t, f, why, "paste")
	}

	notPut("stale")
	s.mu.Lock()
	s.unput.tried = s.unput.tried.Add(-unputKeep - time.Second)
	s.mu.Unlock()
	s.pasteFromPhone()
	wantDid(t, f, "kept too long", "paste")
	if l := logged.String(); !strings.Contains(l, "paste: the phone's copy that could not go on the clipboard 1m1s ago is not tried again: what the clipboard holds is pasted") {
		t.Fatalf("the log: %q", l)
	}
	dropped("kept too long, pasted again")

	notPut("before files")
	s.clipTook(clipKey{})
	dropped("files went on")

	notPut("before a copy")
	f.set(1, nil)
	s.phoneCopied("a copy", false, nil)
	wantDid(t, f, "a copy from the phone", "put a copy")
	dropped("a copy from the phone went on")

	notPut("before the PC's")
	s.clipLooked(50, true, time.Now().Add(time.Second), s.clipMarkNow().gen)
	dropped("the user copied on the PC after it")

	notPut("before the PC's kept")
	s.keepPCCopy(1, 0)
	dropped("the PC's copy kept over the phone's")
	kicked(s)
	s.takeClipAgain()

	notPut("before files, while tried")
	f.mu.Lock()
	f.onShare = func() { s.clipTook(clipKey{}) }
	f.mu.Unlock()
	s.pasteFromPhone()
	wantDid(t, f, "files went on while it was tried again", "not put before files, while tried", "paste")
	if strings.Contains(logged.String(), "not pasted") {
		t.Fatal("logged as not pasted")
	}
}

// Text from the phone that could not go on the clipboard (a password,
// maybe) is dropped by a timer unputKeep after it last failed to, also
// when the phone neither pastes nor copies meanwhile, and the log says so.
// Not before, nor when a paste tried it since: the timer is set again
// then, and what it runs looks again whether the text is stale, as it may
// go off just as a paste keeps the text again. Nothing is kept once the
// session ended, and a paste whose try the end overtook pastes nothing.
//
// It runs in a synctest bubble (see nudger_test.go), whose clock moves on
// only while everything in it waits: the timer goes off unputKeep after it
// was set, to the moment, without the test waiting a minute for it.
func TestUnputTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		busy := errors.New("busy")
		f := &fakeClip{seq: 1, fail: busy}
		var logged syncBuffer
		s := clipSession(nil, f, &logged)
		unput := func() *phoneCopy {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.unput
		}
		// stopped reports whether the timer is set, and stops it.
		stopped := func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.unputTimer != nil && s.unputTimer.Stop()
		}
		// after lets d go by on the bubble's clock, and waits for what the
		// timer runs meanwhile to be over.
		after := func(d time.Duration) {
			time.Sleep(d)
			synctest.Wait()
		}
		// want fails the test unless the text is kept (keep) or not, and
		// the log tells of n dropped in all, each unputKeep after it was
		// last kept (to the second).
		want := func(why string, keep bool, n int) {
			t.Helper()
			l := logged.String()
			if kept := unput() != nil; kept != keep || strings.Count(l, "no longer kept") != n ||
				strings.Count(l, "clipboard: the phone's copy that could not go on the clipboard 1m0s ago is no longer kept: a paste pastes what the clipboard holds\n") != n {
				t.Fatalf("%s: kept %v, want %v; the log %q, want it to tell of %d dropped", why, kept, keep, l, n)
			}
		}

		// Set as the text fails to go on (time.AfterFunc).
		s.phoneCopied("secret", true, nil)
		wantDid(t, f, "busy", "not put secret (private)")
		after(unputKeep - time.Millisecond)
		want("just before unputKeep passed", true, 0)
		after(time.Millisecond)
		want("once unputKeep passed", false, 1)
		s.pasteFromPhone()
		wantDid(t, f, "pasted once it was dropped", "paste")

		// Set again (Reset) as text fails to go on again, and as a paste
		// tries it again, which waits for the clipboard (see
		// win.ShareClipboardText) and fails once more, pasting nothing: the
		// text goes unputKeep after that try failed, not after the text
		// came, nor after the try began.
		s.phoneCopied("another secret", true, nil)
		wantDid(t, f, "busy again", "not put another secret (private)")
		after(unputKeep - time.Millisecond)
		f.mu.Lock()
		f.onShare = func() { time.Sleep(5 * time.Second) }
		f.mu.Unlock()
		s.pasteFromPhone()
		f.mu.Lock()
		f.onShare = nil
		f.mu.Unlock()
		wantDid(t, f, "pasted while busy", "not put another secret (private)")
		after(unputKeep - time.Millisecond)
		want("just before unputKeep passed since the try failed", true, 1)
		after(time.Millisecond)
		want("once unputKeep passed since the try failed", false, 2)

		// The timer goes off as a paste that began just before keeps the
		// text again (unputFor, under mu): what it runs waits for mu
		// meanwhile, finds the text kept, and leaves it, for unputKeep
		// from then. Dropped, the paste's try, failing, would have what the
		// clipboard holds pasted (see TestUnputKeptWhileTried).
		s.phoneCopied("a third secret", true, nil)
		wantDid(t, f, "busy once more", "not put a third secret (private)")
		after(unputKeep - time.Millisecond)
		now := time.Now() // the paste begins (pasteFromPhone)
		s.mu.Lock()
		// The timer goes off as this sleep ends, not before: what it runs
		// would wait for mu, which keeps the bubble's clock from moving on.
		time.Sleep(time.Millisecond)
		s.keepUnputLocked(s.unput, now)
		s.mu.Unlock()
		synctest.Wait()
		want("the timer went off as a paste kept it again", true, 2)
		after(unputKeep)
		want("unputKeep after the paste kept it again", false, 3)

		close(s.done)
		s.phoneCopied("after the end", false, nil)
		wantDid(t, f, "busy after the end", "not put after the end")
		if unput() != nil || stopped() {
			t.Fatal("kept after the session ended")
		}

		s = clipSession(nil, f, &logged)
		s.phoneCopied("at the end", false, nil)
		wantDid(t, f, "busy in another session", "not put at the end")
		if !stopped() {
			t.Fatal("no timer set in another session")
		}
		f.mu.Lock()
		f.onShare = func() {
			// The session ends as the text is tried again: CloseWith drops it.
			close(s.done)
			s.mu.Lock()
			s.unput = nil
			s.unputTimer.Stop()
			s.mu.Unlock()
		}
		f.mu.Unlock()
		s.pasteFromPhone()
		wantDid(t, f, "the session ended while it was tried", "not put at the end")
	})
}

// The timer does not drop text from the phone while a paste tries it again
// (which may wait for the clipboard for seconds): a try that then failed
// would have what the clipboard holds pasted. The try keeps it for
// unputKeep from when it began.
func TestUnputKeptWhileTried(t *testing.T) {
	f := &fakeClip{seq: 1, fail: errors.New("busy")}
	var logged syncBuffer
	s := clipSession(nil, f, &logged)
	s.phoneCopied("almost stale", false, nil)
	wantDid(t, f, "busy", "not put almost stale")
	s.mu.Lock()
	c := s.unput
	c.tried = c.tried.Add(-unputKeep + time.Second) // to go in a second
	s.mu.Unlock()
	f.mu.Lock()
	f.onShare = func() {
		// The try waits for the clipboard for seconds (see clipOwnWait),
		// past when the text was to go; then the timer runs.
		s.mu.Lock()
		c.tried = c.tried.Add(-5 * time.Second)
		s.mu.Unlock()
		s.dropStaleUnput()
	}
	f.mu.Unlock()
	s.pasteFromPhone()
	wantDid(t, f, "tried as it was to go", "not put almost stale")
	s.mu.Lock()
	kept := s.unput == c
	s.unputTimer.Stop()
	s.mu.Unlock()
	if !kept {
		t.Fatal("dropped while it was tried")
	}
	if l := logged.String(); strings.Contains(l, "no longer kept") || !strings.Contains(l, "not pasted") {
		t.Fatalf("the log: %q", l)
	}
}

// The app back in front has the clipboard watcher look at once, so that
// the phone hears of a copy made on the PC meanwhile before it pushes its
// own; nothing else does.
func TestVisKicksClipboardWatcher(t *testing.T) {
	s := &Session{log: log.New(io.Discard, "", 0), done: make(chan struct{}), clipKick: make(chan struct{}, 1), paused: true}
	defer close(s.done)
	s.handleCtrl(ctrlMsg{T: "vis", On: true})
	if !kicked(s) {
		t.Fatal("back in front: the watcher was not kicked")
	}
	s.handleCtrl(ctrlMsg{T: "vis", On: true})
	if kicked(s) {
		t.Fatal("in front still: the watcher was kicked")
	}
	s.handleCtrl(ctrlMsg{T: "vis", On: false})
	s.mu.Lock()
	if s.bgTimer != nil {
		s.bgTimer.Stop()
	}
	s.mu.Unlock()
	if kicked(s) {
		t.Fatal("to the background: the watcher was kicked")
	}
}
