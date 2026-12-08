//go:build windows

package win

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

// None of these tests touch the clipboard: they check the code around it.
// Those that run code that does (the watcher's look, the phone's copies
// and files going on) hold clipOwn, which keeps it from getting that far
// (clipOwnHeld). Should it get there all the same, then or later (on a
// timer, in a goroutine it leaves running), it finds the stand-ins below,
// in place from the start of the run to its end, and no clipboard.

// clipCalls counts the calls of the stand-ins for what reads the
// clipboard's sequence number or opens it. No test here has code get as
// far as them: a test whose code does fails, and so does the run
// (TestMain), also for calls that came after their test was over.
var clipCalls atomic.Int32

func init() {
	// The clipboard's own calls are not to be found: a call of one panics
	// ("Failed to find ..."), even one that goes round the stand-ins. Not
	// RegisterClipboardFormatW and GetClipboardFormatNameW, which only name
	// formats. A clipboard call this package comes to make belongs here.
	for _, p := range []**windows.LazyProc{
		&pOpenClipboard, &pCloseClipboard, &pEmptyClipboard, &pGetClipboardData, &pSetClipboardData,
		&pIsClipboardFormatAvailable, &pCountClipboardFormats, &pEnumClipboardFormats, &pGetClipboardSequenceNumber,
	} {
		*p = user32.NewProc((*p).Name + " (no clipboard in tests: see clip_test.go)")
	}
	// The sequence number is heldSeq, and the clipboard does not open, as
	// though another program had it open.
	clipboardSeq = func() uintptr { clipCalls.Add(1); return heldSeq }
	openClipboard = func() (func(), error) { clipCalls.Add(1); return nil, errClipboardBusy }
	clipPaste.seq = clipboardSeq // which took the real one before init ran
}

// TestMain fails the run if code the tests ran called the clipboard's
// stand-ins (clipCalls), even after its test was over (not after the run
// was: such a call is not seen, nor does it get to the clipboard).
func TestMain(m *testing.M) {
	code := m.Run()
	if n := clipCalls.Load(); n != 0 {
		fmt.Fprintf(os.Stderr, "FAIL: code the tests ran called the clipboard's stand-ins %d times, maybe after its test was over (see clipCalls in clip_test.go)\n", n)
		code = max(code, 1)
	}
	os.Exit(code)
}

// The clipboard is closed on the thread that opened it, however much the
// goroutine allocates while it is open. (Unlocked, the goroutine moved to
// another thread in most of these spans when tried, and CloseClipboard
// would then have failed, leaving the clipboard open.)
func TestOpenOnThreadKeepsTheThread(t *testing.T) {
	for i := 0; i < 20; i++ {
		var opened, closed uint32
		closes := 0
		closeClip, err := openOnThread(func() bool {
			opened = windows.GetCurrentThreadId()
			return true
		}, func() {
			closed = windows.GetCurrentThreadId()
			closes++
		})
		if err != nil {
			t.Fatal(err)
		}
		var keep [][]byte
		for j := 0; j < 16; j++ {
			keep = append(keep, make([]byte, 2<<20))
			runtime.Gosched()
		}
		runtime.GC()
		closeClip()
		closeClip() // does nothing: closed once, unlocked once
		if closes != 1 {
			t.Fatalf("closed %d times", closes)
		}
		if opened != closed {
			t.Fatalf("opened on thread %d, closed on thread %d (%d MB in between)", opened, closed, len(keep)*2)
		}
	}
}

func TestOpenOnThreadTriesFor200ms(t *testing.T) {
	tries := 0
	closeClip, err := openOnThread(func() bool { tries++; return false }, func() { t.Error("closed what never opened") })
	if !errors.Is(err, errClipboardBusy) || closeClip != nil {
		t.Fatalf("got %v", err)
	}
	if tries != 20 {
		t.Fatalf("tried %d times, want 20", tries)
	}
	tries = 0
	closeClip, err = openOnThread(func() bool { tries++; return tries == 3 }, func() {})
	if err != nil || tries != 3 {
		t.Fatalf("got %v after %d tries", err, tries)
	}
	closeClip()
}

// backWithin is how long clipOwnHeld waits for what it runs to come back:
// well past the clipOwnWait the share tests give it.
const backWithin = 3 * time.Second

// heldSeq is the clipboard's sequence number as the stand-in has it.
const heldSeq = 7

// atOnce is how soon what does not wait for clipOwn is back from it, at
// the most: time to spare on a machine busy with other work, yet half of
// what a put-back waits for it (putBackPause).
const atOnce = 200 * time.Millisecond

// clipOwnHeld runs f in a goroutine with clipOwn held, as the clipboard
// watcher or a paste holds it while the program that copied is slow to
// make what they asked for, and clipOwnWait set to wait. f is not to get
// past clipOwn: calls is how many times the clipboard's stand-ins were
// called meanwhile (clipCalls), took how long f took. It changes package
// variables: not for parallel tests.
//
// If f is not back within backWithin, the test fails, leaving clipOwn held
// and clipOwnWait at wait for the rest of the run: f, waiting for clipOwn,
// never gets past it. A test after it that takes clipOwn fails rather than
// waits, as this one does at the start.
func clipOwnHeld(t *testing.T, wait time.Duration, f func()) (calls int32, took time.Duration) {
	t.Helper()
	if !lockWithin(&clipOwn.Mutex, time.Second) {
		t.Fatal("clipOwn held: a test before this one failed, leaving it so")
	}
	before, w := clipCalls.Load(), clipOwnWait
	clipOwnWait = wait
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		f()
		done <- time.Since(start)
	}()
	select {
	case took = <-done:
	case <-time.After(backWithin):
		t.Fatalf("not back after %v: it waits for clipOwn", backWithin)
	}
	calls = clipCalls.Load() - before
	clipOwnWait = w
	if clipOwn.TryLock() {
		t.Error("clipOwn let go of, though the test held it")
	}
	clipOwn.Unlock()
	return calls, took
}

// The clipboard watcher does not wait for clipOwn (see there). Held, by a
// paste saving the clipboard or by the phone's copy going on, whose program
// that copied may be slow to make what they asked for or never make it, it
// tells of no change and looks again at its next tick, without looking at
// the clipboard meanwhile. Waiting, it would hold up the PC's copies going
// to the phone for as long as clipOwn is held.
func TestClipboardWatcherDoesNotWaitForClipOwn(t *testing.T) {
	// Not waiting, it is back at once (atOnce): in less than half the
	// watcher's tick (400 ms, watchClipboard in internal/host). clipOwnWait
	// is an hour: a watcher that waited for it, as a share does, would not
	// be back within backWithin at all.
	var (
		now  uintptr
		u    []uint16
		text string
		kind ClipKind
	)
	calls, took := clipOwnHeld(t, time.Hour, func() { now, u, kind = clipboardChange(heldSeq) })
	if now != heldSeq || u != nil || kind != ClipSame || calls != 0 || took > atOnce {
		t.Errorf("clipboardChange: %d, %d units, kind %v, %d calls, after %v; want %d, no text, ClipSame, none, at once", now, len(u), kind, calls, took, heldSeq)
	}
	// The same through ClipboardLook, which the host calls.
	calls, took = clipOwnHeld(t, time.Hour, func() { now, text, kind = ClipboardLook(heldSeq) })
	if now != heldSeq || text != "" || kind != ClipSame || calls != 0 || took > atOnce {
		t.Errorf("ClipboardLook: %d, %q, kind %v, %d calls, after %v; want %d, no text, ClipSame, none, at once", now, text, kind, calls, took, heldSeq)
	}
}

// A change of the clipboard for the phone (its copy, files it sent) waits
// for clipOwn clipOwnWait and no longer: held by the watcher or a paste,
// whose program that copied may never make what they asked for, it gives
// up as on a busy clipboard, and writes nothing. Waiting without end, each
// copy on the phone would hold up the session's input until the host gave
// up on it, and the phone would never hear back about files it sent. Nor
// does it wait again once it gave up: waiting twice, a copy would hold up
// the input as long as the host waits before it tells the phone that its
// input is slow (inputSlow in internal/host).
func TestShareGivesUpOnClipOwn(t *testing.T) {
	// Long enough that a share that waited twice (tried again once it gave
	// up, or waited longer) is told from one that waited once by its time
	// alone, with time to spare on a machine busy with other work.
	const wait = 300 * time.Millisecond
	var b bytes.Buffer
	if err := png.Encode(&b, testImages(8, 8)["rgba"]); err != nil {
		t.Fatal(err)
	}
	pic := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(pic, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if dib, _ := loadPicture(pic); dib == nil {
		t.Fatal("the picture does not load: it would not go on as one anyway")
	}
	for _, c := range []struct {
		name  string
		share func() (pictured bool, err error)
	}{
		{"text", func() (bool, error) { return false, ShareClipboardText("copied on the phone") }},
		{"private text", func() (bool, error) { return false, ShareClipboardTextPrivate("copied in a password manager") }},
		{"files", func() (bool, error) { return ShareFilesPictured([]string{pic}, pic) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			var (
				pictured bool
				err      error
			)
			calls, took := clipOwnHeld(t, wait, func() { pictured, err = c.share() })
			if !errors.Is(err, errClipboardBusy) || pictured || calls != 0 {
				t.Errorf("%v, pictured %v, %d calls; want the clipboard busy, nothing called", err, pictured, calls)
			}
			// It waited clipOwnWait, not a while of its own: not less, nor
			// as long as waiting twice, and its error tells of clipOwnWait
			// (ownClipboard's).
			if took < wait || took >= 2*wait {
				t.Errorf("gave up after %v, not after clipOwnWait (%v)", took, wait)
			}
			if err != nil && !strings.Contains(err.Error(), " "+wait.String()) {
				t.Errorf("%v: not after clipOwnWait (%v)", err, wait)
			}
		})
	}
}

func TestCutText(t *testing.T) {
	units := func(s string) []uint16 {
		var u []uint16
		for _, c := range s {
			if c == '0' {
				c = 0
			}
			u = append(u, uint16(c))
		}
		return u
	}
	for _, c := range []struct {
		in   string // "0" is a NUL
		max  int
		want string
		ok   bool
	}{
		{"abc0xyz", 10, "abc", true},
		{"abc", 10, "abc", true}, // no NUL: all of it
		{"abcd0", 4, "abcd", true},
		{"abcd", 4, "abcd", true},
		{"abcde0", 4, "", false},
		{"abcde", 4, "", false},
		{"ab0cdefghijk", 4, "ab", true}, // a big block with short text
		{"abcdefgh0", -1, "abcdefgh", true},
		{"0abc", 4, "", true},
		{"", 4, "", true},
	} {
		in := units(c.in)
		got, ok := cutText(in, c.max)
		if ok != c.ok || string(utf16.Decode(got)) != c.want {
			t.Errorf("cutText(%q, %d) = %q, %v; want %q, %v", c.in, c.max, string(utf16.Decode(got)), ok, c.want, c.ok)
		}
		if len(got) > 0 && len(in) > 0 && &got[0] == &in[0] {
			t.Errorf("cutText(%q, %d) did not copy", c.in, c.max)
		}
	}
}

func TestWithMarks(t *testing.T) {
	marks := []clipItem{{0xC001, []byte{0}}, {0xC002, []byte{0, 0, 0, 0}}, {0, []byte{0}}}
	items := []clipItem{{13, []byte{'a', 0, 0, 0}}, {0xC002, []byte{1, 0, 0, 0}}, {0xC003, []byte("x")}}
	got := withMarks(items, marks)
	want := []clipItem{{13, []byte{'a', 0, 0, 0}}, {0xC003, []byte("x")}, {0xC001, []byte{0}}, {0xC002, []byte{0, 0, 0, 0}}}
	if !slices.EqualFunc(got, want, func(a, b clipItem) bool { return a.format == b.format && bytes.Equal(a.data, b.data) }) {
		t.Errorf("got %v, want %v", got, want)
	}
	if items[1].format != 0xC002 || len(items) != 3 || marks[2].format != 0 {
		t.Errorf("changed its arguments: %v %v", items, marks)
	}
	if got := withMarks(nil, marks); got != nil {
		t.Errorf("nothing marked became %v", got)
	}
}

func TestPasteSnapshotFormats(t *testing.T) {
	for _, n := range []string{"Embed Source", "Embedded Object", "Link Source", "Link Source Descriptor", "Object Descriptor", "Native", "OwnerLink", "ObjectLink", "embed source"} {
		if !oleFormat(n) {
			t.Errorf("%q is not left out of a paste's snapshot", n)
		}
	}
	for _, n := range []string{"", "HTML Format", "Rich Text Format", "Biff12", "PNG", "Link", "XML Spreadsheet"} {
		if oleFormat(n) {
			t.Errorf("%q is left out of a paste's snapshot", n)
		}
	}
	for _, c := range []struct {
		f    uint32
		name string
		want bool
	}{
		{13, "", true}, {15, "", true}, {16, "", true}, // UNICODETEXT, HDROP, LOCALE
		{0xC0F0, "Preferred DropEffect", true}, {0xC0F0, "preferred dropeffect", true},
		{1, "", false}, {7, "", false}, // TEXT, OEMTEXT: Windows makes them
		{8, "", false}, {17, "", false}, {0xC0F1, "HTML Format", false}, {0xC0F2, "Performed DropEffect", false},
	} {
		if lateClipFormat(c.f, c.name) != c.want {
			t.Errorf("lateClipFormat(%d, %q) = %v", c.f, c.name, !c.want)
		}
	}
	for _, c := range []struct {
		f    uint32
		name string
		skip bool
	}{
		{2, "", true}, {14, "", true}, {0x82, "", true}, {0x200, "", true},
		{13, "", false}, {8, "", false}, {15, "", false},
		{0xC010, "Ole Private Data", true}, {0xC011, "DataObject", true},
		{0xC012, "HTML Format", false}, {0xC013, "Embed Source", false}, // kept by a full snapshot
	} {
		if skipClipFormat(c.f, c.name) != c.skip {
			t.Errorf("skipClipFormat(%#x, %q) = %v", c.f, c.name, !c.skip)
		}
	}
}

// Which formats each kind of snapshot takes, and which a paste's leaves out
// for time.
func TestSnapshotTake(t *testing.T) {
	inTime, outOfTime := pasteSnapshotTime, pasteSnapshotTime+time.Millisecond
	for _, c := range []struct {
		f    uint32
		name string
		// taken by a full snapshot, by a paste's in time, and by a paste's
		// out of time
		full, paste, late bool
	}{
		{13, "", true, true, true}, // UNICODETEXT
		{16, "", true, true, true}, // LOCALE
		{15, "", true, true, true}, // HDROP
		{0xC0A0, "Preferred DropEffect", true, true, true},
		{1, "", true, true, false}, // TEXT
		{7, "", true, true, false}, // OEMTEXT
		{8, "", true, true, false}, // DIB
		{0xC0A1, "HTML Format", true, true, false},
		{0xC0A2, "Biff12", true, true, false},
		{0xC0A3, "Embed Source", true, false, false},
		{0xC0A4, "Object Descriptor", true, false, false},
		{2, "", false, false, false}, // BITMAP
		{0xC0A5, "Ole Private Data", false, false, false},
		{0xC0A6, "DataObject", false, false, false},
	} {
		for _, k := range []struct {
			forPaste bool
			elapsed  time.Duration
			take     bool
		}{
			{false, outOfTime, c.full},
			{true, inTime, c.paste},
			{true, outOfTime, c.late},
		} {
			take, late := snapshotTake(c.f, c.name, k.forPaste, k.elapsed)
			// Late is what a paste's snapshot would take but for time.
			wantLate := k.forPaste && k.elapsed > pasteSnapshotTime && c.paste && !c.late
			if take != k.take || late != wantLate {
				t.Errorf("snapshotTake(%#x, %q, %v, %v) = %v, %v; want %v, %v", c.f, c.name, k.forPaste, k.elapsed, take, late, k.take, wantLate)
			}
		}
	}
}

func TestSnapshotNote(t *testing.T) {
	if n := snapshotNote(pasteSnapshotTime, []string{"HTML Format"}); n != "" {
		t.Errorf("in time: %q", n)
	}
	const slow = "clipboard: saving it to put back after a paste took 1.235s"
	if n := snapshotNote(1234567*time.Microsecond, nil); n != slow {
		t.Errorf("slow, nothing left out: %q", n)
	}
	if n, want := snapshotNote(1234567*time.Microsecond, []string{"#8", "HTML Format"}), slow+"; left out for time: #8, HTML Format"; n != want {
		t.Errorf("got %q, want %q", n, want)
	}
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
	for n, want := range map[int]string{
		8:  "a, b, c, d, e, f, g, h",
		9:  "a, b, c, d, e, f, g, h, 1 more",
		11: "a, b, c, d, e, f, g, h, 3 more",
	} {
		if got := snapshotNote(1234567*time.Microsecond, names[:n]); got != slow+"; left out for time: "+want {
			t.Errorf("%d left out: %q", n, got)
		}
	}
	if names[8] != "i" || len(names) != 11 {
		t.Errorf("changed the names it was given: %q", names)
	}
}

func TestShownFormat(t *testing.T) {
	for _, c := range []struct {
		f    uint32
		name string
		want string
	}{
		{8, "", "CF_DIB"}, {14, "", "CF_ENHMETAFILE"}, {13, "", "CF_UNICODETEXT"},
		{0x82, "", "#130"}, {0xC123, "HTML Format", "HTML Format"},
	} {
		if got := shownFormat(c.f, c.name); got != c.want {
			t.Errorf("shownFormat(%#x, %q) = %q, want %q", c.f, c.name, got, c.want)
		}
	}
}

// A snapshot keeps snapshotMax in all, and one picture besides of up to
// snapshotPictureMax: the first CF_DIB or CF_DIBV5, which the other is
// made from.
func TestSnapshotRoom(t *testing.T) {
	const mb = 1 << 20
	type step struct {
		f    uint32
		n    int
		want bool
	}
	for name, steps := range map[string][]step{
		"formats up to snapshotMax in all": {
			{13, 40 * mb, true}, {0xC100, 24 * mb, true}, {0xC101, 1, false}, {16, 4, false}},
		"a photo bigger than snapshotMax, and its other format": {
			{8, 72 * mb, true}, {0xC100, 10 * mb, true}, {17, 96 * mb, false}, {0xC101, 54 * mb, true}},
		"a picture as big as there is room for": {
			{17, snapshotPictureMax, true}, {8, 3 * mb, true}},
		"a picture too big": {
			{8, snapshotPictureMax + 1, false}, {17, snapshotPictureMax + 1, false}, {13, 10, true}},
		"a small picture, and its other format in the rest": {
			{8, 10 * mb, true}, {17, 13 * mb, true}, {0xC100, 51 * mb, true}, {0xC101, 1, false}},
		"no room for a second picture": {
			{8, 100 * mb, true}, {17, 100 * mb, false}},
		"a size that is no size": {
			{13, -1, false}},
	} {
		var r snapshotRoom
		for i, s := range steps {
			if got := r.keep(s.f, s.n); got != s.want {
				t.Errorf("%s: step %d: keep(%d, %d) = %v", name, i, s.f, s.n, got)
			}
		}
		if r.total > snapshotMax {
			t.Errorf("%s: %d bytes kept in all", name, r.total)
		}
	}
}

// Putting back what a snapshot kept must not lose what was on the
// clipboard: all of it (nothing kept of a clipboard that was not empty),
// or a format left out for its size that Windows does not make from one
// kept. Formats left out as no memory, as OLE's or for time are lost
// knowingly, when something is kept.
func TestSnapshotLoss(t *testing.T) {
	item := func(f uint32) clipItem { return clipItem{f, []byte{1}} }
	big := func(f uint32, name string) tooBig { return tooBig{f, name, 300 << 20} }
	for _, c := range []struct {
		name   string
		kept   []clipItem
		missed []string
		big    []tooBig
		lost   string // in the error; "" for none
	}{
		{"empty", nil, nil, nil, ""},
		{"nothing to be had", nil, nil, nil, ""},
		{"only formats that are not memory", nil, []string{"CF_ENHMETAFILE", "CF_METAFILEPICT"}, nil, "none of it can be (CF_ENHMETAFILE, CF_METAFILEPICT)"},
		{"only a picture too big", nil, []string{"CF_BITMAP"}, []tooBig{big(8, "CF_DIB"), big(17, "CF_DIBV5")}, "none of it can be (CF_DIB, CF_DIBV5, CF_BITMAP)"},
		{"text kept, a metafile not", []clipItem{item(13)}, []string{"CF_ENHMETAFILE", "Embed Source"}, nil, ""},
		{"a picture kept, its other format too big", []clipItem{item(8), item(0xC100)}, nil, []tooBig{big(17, "CF_DIBV5")}, ""},
		{"the other way round", []clipItem{item(17)}, nil, []tooBig{big(8, "CF_DIB")}, ""},
		{"a picture too big, its link kept", []clipItem{item(0xC100)}, nil, []tooBig{big(8, "CF_DIB"), big(17, "CF_DIBV5")}, "CF_DIB (300 MB) is too big"},
		{"ANSI text too big, made from the Unicode kept", []clipItem{item(13)}, nil, []tooBig{big(1, "CF_TEXT"), big(7, "CF_OEMTEXT")}, ""},
		{"Unicode text too big, ANSI kept", []clipItem{item(1)}, nil, []tooBig{big(13, "CF_UNICODETEXT")}, "CF_UNICODETEXT (300 MB) is too big"},
		{"a workbook too big", []clipItem{item(13)}, nil, []tooBig{{0xC100, "Biff12", 70<<20 + 1}}, "Biff12 (71 MB) is too big"},
	} {
		err := snapshotLoss(c.kept, c.missed, c.big)
		switch {
		case c.lost == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.lost != "" && (!errors.Is(err, errClipboardUnsaved) || !strings.Contains(err.Error(), c.lost)):
			t.Errorf("%s: %v, want %q", c.name, err, c.lost)
		}
	}
}

// What clip-save writes, clip-restore reads back. A save that fails (the
// clipboard busy, or not to be saved whole) leaves no file, not even one
// from a save before, so that a restore after it fails and leaves the
// clipboard alone, rather than putting an old one back over it.
func TestClipboardFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.bin")
	items := []clipItem{{13, []byte{'h', 0, 'i', 0, 0, 0}}, {0xC100, []byte("<b>hi</b>")}, {16, nil}}
	if err := writeClipboardFile(path, items, nil); err != nil {
		t.Fatal(err)
	}
	got, err := readClipboardFile(path)
	if err != nil || !slices.EqualFunc(got, items, func(a, b clipItem) bool { return a.format == b.format && bytes.Equal(a.data, b.data) }) {
		t.Fatalf("read back %v, %v; want %v", got, err, items)
	}
	for _, failed := range []error{errClipboardBusy, fmt.Errorf("%w: none of it can be (CF_ENHMETAFILE)", errClipboardUnsaved)} {
		if err := writeClipboardFile(path, nil, failed); err != failed {
			t.Errorf("a failed save returned %v, want %v", err, failed)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after a failed save (%v): %v", failed, err)
		}
		if got, err := readClipboardFile(path); err == nil {
			t.Errorf("read %v after a failed save", got)
		}
	}
	// An empty clipboard saved is put back empty.
	if err := writeClipboardFile(path, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := readClipboardFile(path); err != nil || len(got) != 0 {
		t.Errorf("an empty clipboard read back as %v, %v", got, err)
	}
}

// Clipboard text becomes the string utf16.Decode made of it: a surrogate
// out of its pair (an emoji cut in half) is one U+FFFD, valid UTF-8.
func TestClipString(t *testing.T) {
	for _, u := range [][]uint16{
		nil,
		{'a', 'b', 'c'},
		utf16.Encode([]rune("中文 and 😀 émoji")),
		{'a', 0xD83D, 'b', 0xDE00, 'c'}, // a lone high and a lone low surrogate
		{0xD83D, 0xD83D, 0xDE00},        // a lone one, then a pair
		{0xDE00, 0xD83D},                // a low, then a high: no pair
		{0xD83D, 0xD83D},                // two lone ones side by side
		{'x', 0xD83D},                   // a high at the end
	} {
		got, want := clipString(u), string(utf16.Decode(u))
		if got != want || !utf8.ValidString(got) {
			t.Errorf("clipString(%04x) = %q, want %q", u, got, want)
		}
	}
}

// dibByAt is how loadPicture made its DIB until 2026-12-07, every pixel
// through At. toDIB must give the same bytes, faster.
func dibByAt(img image.Image) []byte {
	r := img.Bounds()
	w, h := r.Dx(), r.Dy()
	step := 1
	for max(w, h)/step > 4096 {
		step++
	}
	ow, oh := w/step, h/step
	if ow < 1 || oh < 1 {
		return nil
	}
	stride := (ow*3 + 3) &^ 3
	dib := make([]byte, 40+stride*oh)
	binary.LittleEndian.PutUint32(dib[0:], 40)
	binary.LittleEndian.PutUint32(dib[4:], uint32(ow))
	binary.LittleEndian.PutUint32(dib[8:], uint32(oh))
	binary.LittleEndian.PutUint16(dib[12:], 1)
	binary.LittleEndian.PutUint16(dib[14:], 24)
	binary.LittleEndian.PutUint32(dib[20:], uint32(stride*oh))
	px := dib[40:]
	n := uint32(step * step)
	for y := 0; y < oh; y++ {
		row := px[(oh-1-y)*stride:]
		for x := 0; x < ow; x++ {
			var sr, sg, sb uint32
			for dy := 0; dy < step; dy++ {
				for dx := 0; dx < step; dx++ {
					cr, cg, cb, _ := img.At(r.Min.X+x*step+dx, r.Min.Y+y*step+dy).RGBA()
					sr, sg, sb = sr+cr>>8, sg+cg>>8, sb+cb>>8
				}
			}
			row[x*3], row[x*3+1], row[x*3+2] = byte(sb/n), byte(sg/n), byte(sr/n)
		}
	}
	return dib
}

// testImages are images of every kind the decoders make, and some they do
// not (those go through At), full of random pixels, not at the origin.
func testImages(w, h int) map[string]image.Image {
	rng := rand.New(rand.NewPCG(uint64(w), uint64(h)))
	fill := func(b []byte) {
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
	}
	r := image.Rect(3, 5, 3+w, 5+h)
	imgs := map[string]image.Image{}
	for _, s := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		m := image.NewYCbCr(r, s)
		fill(m.Y)
		fill(m.Cb)
		fill(m.Cr)
		imgs[s.String()] = m
	}
	rgba := image.NewRGBA(r)
	fill(rgba.Pix)
	imgs["rgba"] = rgba
	nrgba := image.NewNRGBA(r)
	fill(nrgba.Pix)
	imgs["nrgba"] = nrgba
	gray := image.NewGray(r)
	fill(gray.Pix)
	imgs["gray"] = gray
	var pal color.Palette
	for i := 0; i < 100; i++ {
		pal = append(pal, color.NRGBA{byte(rng.Uint32()), byte(rng.Uint32()), byte(rng.Uint32()), byte(rng.Uint32())})
	}
	pal[7] = color.RGBA{1, 2, 3, 255}
	paletted := image.NewPaletted(r, pal)
	for i := range paletted.Pix {
		paletted.Pix[i] = byte(rng.IntN(len(pal)))
	}
	imgs["paletted"] = paletted
	cmyk := image.NewCMYK(r)
	fill(cmyk.Pix)
	imgs["cmyk"] = cmyk
	rgba64 := image.NewNRGBA64(r)
	fill(rgba64.Pix)
	imgs["nrgba64"] = rgba64
	// Inside a bigger picture: rows start mid-buffer, longer than the picture.
	if w > 4 && h > 4 {
		sub := image.Rect(r.Min.X+1, r.Min.Y+2, r.Max.X-2, r.Max.Y-1)
		imgs["rgba part"] = rgba.SubImage(sub)
		imgs["nrgba part"] = nrgba.SubImage(sub)
		imgs["ycbcr part"] = imgs[image.YCbCrSubsampleRatio420.String()].(*image.YCbCr).SubImage(sub)
		imgs["paletted part"] = paletted.SubImage(sub)
	}
	return imgs
}

func TestToDIBMatchesAt(t *testing.T) {
	for _, sz := range [][2]int{
		{37, 23},   // as it is
		{4097, 5},  // halved
		{9001, 7},  // a third
		{6, 8193},  // halved, standing
		{1, 5000},  // too thin for a DIB at half
		{4096, 1},  // as it is, one row
		{4100, 11}, // halved, a column and a row left over
	} {
		for name, img := range testImages(sz[0], sz[1]) {
			got, want := toDIB(img), dibByAt(img)
			if !bytes.Equal(got, want) {
				t.Errorf("%dx%d %s: DIBs differ (%d and %d bytes)", sz[0], sz[1], name, len(got), len(want))
			}
		}
	}
}

func TestLoadPicture(t *testing.T) {
	dir := t.TempDir()
	src := testImages(300, 200)["nrgba"]
	for _, c := range []struct {
		name string
		enc  func(*bytes.Buffer) error
		png  bool
	}{
		{"a.png", func(b *bytes.Buffer) error { return png.Encode(b, src) }, true},
		{"a.jpg", func(b *bytes.Buffer) error { return jpeg.Encode(b, src, nil) }, false},
		{"a.gif", func(b *bytes.Buffer) error { return gif.Encode(b, src, nil) }, false},
	} {
		var b bytes.Buffer
		if err := c.enc(&b); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, c.name)
		if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		decoded, _, err := image.Decode(bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		dib, pngData := loadPicture(p)
		if !bytes.Equal(dib, dibByAt(decoded)) {
			t.Errorf("%s: wrong DIB (%d bytes)", c.name, len(dib))
		}
		if c.png != (pngData != nil) || c.png && !bytes.Equal(pngData, b.Bytes()) {
			t.Errorf("%s: PNG bytes %d, the file %d", c.name, len(pngData), b.Len())
		}
	}
	p := filepath.Join(dir, "not.png")
	if err := os.WriteFile(p, []byte("not a picture at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dib, pngData := loadPicture(p); dib != nil || pngData != nil {
		t.Errorf("not a picture: %d, %d bytes", len(dib), len(pngData))
	}
	// A file over maxPictureFile is not read, whatever picture it starts
	// with.
	var b bytes.Buffer
	if err := png.Encode(&b, src); err != nil {
		t.Fatal(err)
	}
	p = filepath.Join(dir, "long.png")
	if err := os.WriteFile(p, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(p, maxPictureFile+1); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	dib, pngData := loadPicture(p)
	runtime.ReadMemStats(&after)
	if dib != nil || pngData != nil {
		t.Errorf("a file of %d bytes: %d, %d bytes", maxPictureFile+1, len(dib), len(pngData))
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 4<<20 {
		t.Errorf("a file of %d bytes: %d MB taken", maxPictureFile+1, n>>20)
	}
}

// A picture whose header asks for more than maxPictureMemory is not
// decoded: the decoders take memory for all the pixels a file says it has
// before reading any (a 68-byte PNG asking for 6000×6000 took 138 MB).
func TestLoadPictureChecksTheSizeFirst(t *testing.T) {
	const w, h = 50000, 50000 // 2.5 billion pixels: 2.5 GB at a byte each
	small := testImages(8, 8)["gray"]
	var pngB, jpgB, gifB, colorB bytes.Buffer
	if png.Encode(&pngB, small) != nil || jpeg.Encode(&jpgB, small, nil) != nil || gif.Encode(&gifB, small, nil) != nil ||
		jpeg.Encode(&colorB, testImages(16, 16)["rgba"], nil) != nil {
		t.Fatal("encode")
	}
	dir := t.TempDir()
	for _, c := range []struct {
		name string
		data []byte
		w, h int
	}{
		{"big.png", pngSize(pngB.Bytes(), w, h), w, h},
		{"big.jpg", jpegSize(jpgB.Bytes(), w, h), w, h},
		{"big.gif", gifSize(gifB.Bytes(), w, h), w, h},
		// 100 MP, which a pixel count let through: 1.9 GB as a progressive
		// JPEG, and 2.4 GB as a progressive CMYK one of 28 bytes.
		{"progressive.jpg", jpegProgressiveOf(jpegSize(colorB.Bytes(), 10000, 10000)), 10000, 10000},
		{"cmyk.jpg", progressiveCMYK(10000, 10000), 10000, 10000},
	} {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(c.data)); err != nil || cfg.Width != c.w || cfg.Height != c.h {
			t.Fatalf("%s: %v %dx%d", c.name, err, cfg.Width, cfg.Height)
		}
		p := filepath.Join(dir, c.name)
		if err := os.WriteFile(p, c.data, 0o600); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		dib, pngData := loadPicture(p)
		runtime.ReadMemStats(&after)
		if dib != nil || pngData != nil {
			t.Errorf("%s: decoded (%d, %d bytes)", c.name, len(dib), len(pngData))
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 4<<20 {
			t.Errorf("%s: %d MB taken", c.name, n>>20)
		}
	}
}

// pngSize changes the size in a PNG's header (and the header's checksum).
func pngSize(b []byte, w, h int) []byte {
	b = slices.Clone(b)
	binary.BigEndian.PutUint32(b[16:], uint32(w))
	binary.BigEndian.PutUint32(b[20:], uint32(h))
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	return b
}

// jpegSize changes the size in a baseline JPEG's frame header.
func jpegSize(b []byte, w, h int) []byte {
	b = slices.Clone(b)
	i := bytes.Index(b, []byte{0xFF, 0xC0})
	binary.BigEndian.PutUint16(b[i+5:], uint16(h))
	binary.BigEndian.PutUint16(b[i+7:], uint16(w))
	return b
}

// gifSize changes a GIF's screen size, which the frames must fit in.
func gifSize(b []byte, w, h int) []byte {
	b = slices.Clone(b)
	binary.LittleEndian.PutUint16(b[6:], uint16(w))
	binary.LittleEndian.PutUint16(b[8:], uint16(h))
	return b
}

// jpegProgressiveOf makes a baseline JPEG's frame header say progressive
// (SOF2): its header still reads, its data no longer decodes.
func jpegProgressiveOf(b []byte) []byte {
	b = slices.Clone(b)
	b[bytes.Index(b, []byte{0xFF, 0xC0})+1] = 0xC2
	return b
}

// progressiveCMYK is the start of a progressive CMYK JPEG that says it is
// w×h: all that image.DecodeConfig reads, up to the first scan.
func progressiveCMYK(w, h int) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xC2, 0, 20, 8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), 4}
	for id := byte(1); id <= 4; id++ {
		b = append(b, id, 0x11, 0)
	}
	return append(b, 0xFF, 0xDA, 0, 12)
}

func TestJPEGProgressive(t *testing.T) {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, testImages(16, 16)["rgba"], nil); err != nil {
		t.Fatal(err)
	}
	base := b.Bytes()
	soi, rest := base[:2], base[2:]
	for _, c := range []struct {
		name        string
		data        []byte
		progressive bool
		bad         bool
	}{
		{"baseline", base, false, false},
		{"progressive", jpegProgressiveOf(base), true, false},
		{"CMYK", progressiveCMYK(100, 100), true, false},
		// A comment holding a progressive frame header, bytes that are no
		// marker, an escaped 0xFF, a restart marker and fill bytes, all
		// before the real header, which image/jpeg looks past too.
		{"in the way", slices.Concat(soi,
			[]byte{0xFF, 0xFE, 0, 8, 0xFF, 0xC2, 0, 17, 8, 1},
			[]byte{1, 2, 3, 0xFF, 0, 0xFF, 0xD3, 0xFF, 0xFF}, rest), false, false},
		{"no SOI", rest, false, true},
		{"cut short", base[:bytes.Index(base, []byte{0xFF, 0xC0})], false, true},
		{"a scan first", slices.Concat(soi, []byte{0xFF, 0xDA, 0, 2}, rest), false, true},
		{"short length", slices.Concat(soi, []byte{0xFF, 0xE1, 0, 1}, rest), false, true},
	} {
		if !c.bad {
			if _, err := jpeg.DecodeConfig(bytes.NewReader(c.data)); err != nil {
				t.Fatalf("%s: image/jpeg cannot read it: %v", c.name, err)
			}
		}
		got, err := jpegProgressive(bytes.NewReader(c.data))
		if (err != nil) != c.bad || got != c.progressive {
			t.Errorf("%s: %v, %v", c.name, got, err)
		}
	}
	// The baseline one in the way of things still decodes: image/jpeg sees
	// the same header.
	data := slices.Concat(soi, []byte{0xFF, 0xFE, 0, 8, 0xFF, 0xC2, 0, 17, 8, 1}, []byte{1, 2, 3, 0xFF, 0, 0xFF, 0xD3, 0xFF, 0xFF}, rest)
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		t.Errorf("in the way: %v", err)
	}
}

func TestPictureFits(t *testing.T) {
	ycc, gray, cmyk, nrgba, nrgba64 := color.YCbCrModel, color.GrayModel, color.CMYKModel, color.NRGBAModel, color.NRGBA64Model
	pal := color.Palette{color.Black, color.White}
	for _, c := range []struct {
		size        int64
		kind        string
		model       color.Model
		w, h        int
		progressive bool
		ok          bool
	}{
		{40 << 20, "jpeg", ycc, 16320, 12240, false, true}, // a 200 MP photo: 1.4 GB counted
		{30 << 20, "jpeg", ycc, 12000, 9000, false, true},  // 108 MP
		{1 << 20, "jpeg", ycc, 17000, 13000, false, true},  // 7 bytes a pixel: 1.55 GB
		{1 << 20, "jpeg", ycc, 18000, 13000, false, false}, // 1.64 GB
		{1 << 20, "jpeg", color.RGBAModel, 17000, 13000, false, true},
		{1 << 20, "jpeg", ycc, 9000, 9000, true, true},        // 19 bytes a pixel: 1.55 GB
		{1 << 20, "jpeg", ycc, 10000, 10000, true, false},     // 1.9 GB
		{1 << 20, "jpeg", cmyk, 14000, 14000, false, true},    // 8 bytes a pixel: 1.57 GB
		{1 << 20, "jpeg", cmyk, 8000, 8000, true, true},       // 24 bytes a pixel: 1.55 GB
		{1 << 20, "jpeg", cmyk, 10000, 10000, true, false},    // 2.4 GB
		{1 << 20, "jpeg", gray, 30000, 30000, false, true},    // a byte a pixel
		{1 << 20, "jpeg", gray, 50000, 50000, false, false},   // 2.5 GB
		{1 << 20, "jpeg", gray, 17000, 17000, true, true},     // 5 bytes a pixel: 1.45 GB
		{1 << 20, "jpeg", gray, 18000, 18000, true, false},    // 1.62 GB
		{1 << 20, "png", nrgba, 14000, 14000, false, true},    // 8 bytes a pixel: 1.57 GB
		{1 << 20, "png", nrgba, 15000, 15000, false, false},   // 1.8 GB
		{1 << 20, "png", gray, 15000, 15000, false, false},    // made NRGBA if it has a transparent color
		{1 << 20, "png", nrgba64, 9000, 9000, false, true},    // 16 bytes a pixel: 1.3 GB
		{1 << 20, "png", nrgba64, 11000, 11000, false, false}, // 1.9 GB
		{1 << 20, "png", color.Gray16Model, 11000, 11000, false, false},
		{1 << 20, "png", pal, 25000, 25000, false, true},  // 2 bytes a pixel: 1.25 GB
		{1 << 20, "gif", pal, 25000, 25000, false, true},  // the same
		{1 << 20, "gif", pal, 30000, 30000, false, false}, // 1.8 GB
		{maxPictureFile, "png", nrgba, 100, 100, false, true},
		{maxPictureFile + 1, "png", nrgba, 100, 100, false, false},
		{1 << 20, "bmp", nrgba, 100, 100, false, false}, // a kind not counted
		{1 << 20, "png", nrgba, 0, 100, false, false},
		{1 << 20, "png", nrgba, 100, -1, false, false},
		{1 << 20, "png", nrgba, math.MaxInt32, math.MaxInt32, false, false}, // pixels times bytes overflow
		{1 << 20, "jpeg", cmyk, math.MaxInt32, math.MaxInt32, true, false},
		{1 << 20, "png", nrgba, math.MaxInt, math.MaxInt, false, false},
	} {
		cfg := image.Config{ColorModel: c.model, Width: c.w, Height: c.h}
		if got := pictureFits(c.size, c.kind, cfg, c.progressive); got != c.ok {
			t.Errorf("pictureFits(%d, %s %dx%d, progressive %v) = %v (%d MB to decode)", c.size, c.kind, c.w, c.h, c.progressive, got, decodeMemory(c.kind, cfg, c.progressive)>>20)
		}
	}
}

// A photo of 12 MP (as it is) and one of 50 MP (halved).
func BenchmarkToDIB(b *testing.B) {
	for _, sz := range [][2]int{{4000, 3000}, {8160, 6120}} {
		img := image.NewYCbCr(image.Rect(0, 0, sz[0], sz[1]), image.YCbCrSubsampleRatio420)
		for i := range img.Y {
			img.Y[i] = byte(i * 7)
		}
		for i := range img.Cb {
			img.Cb[i], img.Cr[i] = byte(i*3), byte(i*5)
		}
		name := fmt.Sprintf("%dx%d", sz[0], sz[1])
		b.Run(name+"/direct", func(b *testing.B) {
			for b.Loop() {
				toDIB(img)
			}
		})
		b.Run(name+"/At", func(b *testing.B) {
			for b.Loop() {
				dibByAt(img)
			}
		})
	}
}
