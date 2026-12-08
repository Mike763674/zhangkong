//go:build windows

package win

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"
)

// TypeOrPaste sends text the way a keyboard would: a lone "\n" is Enter,
// single-line text is typed as Unicode keystrokes (bypassing the PC's input
// method), and multi-line text is pasted so apps that send on Enter (chat
// windows) get it in one piece.
func TypeOrPaste(s string) error {
	switch {
	case s == "":
		return nil
	case s == "\n" || s == "\r\n":
		return PressKey("enter")
	case strings.ContainsAny(strings.TrimRight(s, "\r\n"), "\r\n"):
		return PasteText(s)
	default:
		return TypeText(s)
	}
}

// --- Touch injection through a synthetic touch digitizer (Windows 10 1809+).
// Apps receive real touch input: taps, pans with inertia, pinch, and
// press-and-hold for the context menu.

type pointerInfo struct {
	PointerType           uint32
	PointerID             uint32
	FrameID               uint32
	PointerFlags          uint32
	SourceDevice          uintptr
	HwndTarget            uintptr
	PtPixelLocation       POINT
	PtHimetricLocation    POINT
	PtPixelLocationRaw    POINT
	PtHimetricLocationRaw POINT
	DwTime                uint32
	HistoryCount          uint32
	InputData             int32
	DwKeyStates           uint32
	PerformanceCount      uint64
	ButtonChangeType      uint32
	_                     uint32
}

type pointerTouchInfo struct {
	PointerInfo  pointerInfo
	TouchFlags   uint32
	TouchMask    uint32
	RcContact    RECT
	RcContactRaw RECT
	Orientation  uint32
	Pressure     uint32
}

type pointerTypeInfo struct {
	Type  uint32
	_     uint32
	Touch pointerTouchInfo
}

const (
	ptTouch = 2

	pointerFlagInRange   = 0x2
	pointerFlagInContact = 0x4
	pointerFlagPrimary   = 0x2000
	pointerFlagCanceled  = 0x8000
	pointerFlagDown      = 0x10000
	pointerFlagUpdate    = 0x20000
	pointerFlagUp        = 0x40000

	touchMaskContactArea = 0x1
	touchMaskOrientation = 0x2
	touchMaskPressure    = 0x4

	pointerFeedbackNone = 0x3 // no touch circles in the picture
	maxContacts         = 10
)

func init() {
	if unsafe.Sizeof(pointerInfo{}) != 96 || unsafe.Sizeof(pointerTouchInfo{}) != 144 || unsafe.Sizeof(pointerTypeInfo{}) != 152 {
		panic("win: pointer struct layout mismatch")
	}
}

type contact struct {
	slot    uint32
	x, y    int32
	primary bool
}

// Touch injects multi-touch input onto a rectangle of the desktop.
type Touch struct {
	mu       sync.Mutex
	dev      uintptr
	rect     RECT
	contacts map[int]*contact // by client pointer id
	slots    [maxContacts]bool
	last     time.Time
	stop     chan struct{}
}

// NewTouch creates the synthetic digitizer. Close it when done.
func NewTouch() (*Touch, error) {
	dev, _, e := pCreateSyntheticPointerDevice.Call(ptTouch, maxContacts, pointerFeedbackNone)
	if dev == 0 {
		return nil, lastErr(e)
	}
	t := &Touch{dev: dev, contacts: map[int]*contact{}, stop: make(chan struct{})}
	go t.keepAlive()
	return t, nil
}

// SetRect sets the desktop rectangle that normalized coordinates map to.
func (t *Touch) SetRect(r RECT) {
	t.mu.Lock()
	t.rect = r
	t.mu.Unlock()
}

// Rect is the desktop rectangle the touches land on.
func (t *Touch) Rect() RECT {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rect
}

// EventAt is Event at desktop pixel (x, y), kept inside the rectangle.
func (t *Touch) EventAt(action string, id int, x, y int32) error {
	r := t.Rect()
	return t.Event(action, id, float64(x-r.Left)/float64(max(r.W()-1, 1)), float64(y-r.Top)/float64(max(r.H()-1, 1)))
}

func (t *Touch) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dev == 0 {
		return
	}
	t.cancelAllLocked()
	close(t.stop)
	pDestroySyntheticPointerDevice.Call(t.dev)
	t.dev = 0
}

func (t *Touch) toPixels(x, y float64) (int32, int32) {
	if x < 0 {
		x = 0
	} else if x > 1 {
		x = 1
	}
	if y < 0 {
		y = 0
	} else if y > 1 {
		y = 1
	}
	return t.rect.Left + int32(x*float64(t.rect.W()-1)+0.5), t.rect.Top + int32(y*float64(t.rect.H()-1)+0.5)
}

// Event applies one pointer event: action is "d" (down), "m" (move),
// "u" (up) or "c" (cancel); x, y are 0..1 within the rectangle.
func (t *Touch) Event(action string, id int, x, y float64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dev == 0 {
		return errors.New("touch closed")
	}
	px, py := t.toPixels(x, y)
	c := t.contacts[id]
	flags := map[*contact]uint32{}
	switch action {
	case "d":
		if c != nil {
			return nil
		}
		slot := -1
		for i, used := range t.slots {
			if !used {
				slot = i
				break
			}
		}
		if slot < 0 {
			return nil
		}
		t.slots[slot] = true
		c = &contact{slot: uint32(slot), x: px, y: py, primary: len(t.contacts) == 0}
		t.contacts[id] = c
		flags[c] = pointerFlagDown | pointerFlagInRange | pointerFlagInContact
	case "m":
		if c == nil {
			return nil
		}
		c.x, c.y = px, py
	case "u", "c":
		if c == nil {
			return nil
		}
		c.x, c.y = px, py
		if action == "c" {
			flags[c] = pointerFlagUp | pointerFlagCanceled
		} else {
			flags[c] = pointerFlagUp
		}
	}
	err := t.injectLocked(flags)
	if action == "u" || action == "c" || (action == "d" && err != nil) {
		// A rejected touch-down never reached Windows: forget it so later
		// frames stay consistent with what Windows knows.
		t.slots[c.slot] = false
		delete(t.contacts, id)
	}
	if err != nil {
		err = fmt.Errorf("%s id=%d at (%d,%d) in %v with %d contact(s): %w", action, id, px, py, t.rect, len(t.contacts), err)
	}
	return err
}

// clampRect keeps a contact's area inside the touch rectangle; Windows
// rejects touch frames whose contact area pokes outside the screen.
func (t *Touch) clampRect(x, y int32) RECT {
	r := RECT{x - 2, y - 2, x + 2, y + 2}
	if r.Left < t.rect.Left {
		r.Left = t.rect.Left
	}
	if r.Top < t.rect.Top {
		r.Top = t.rect.Top
	}
	if r.Right > t.rect.Right-1 {
		r.Right = t.rect.Right - 1
	}
	if r.Bottom > t.rect.Bottom-1 {
		r.Bottom = t.rect.Bottom - 1
	}
	return r
}

func (t *Touch) injectLocked(special map[*contact]uint32) error {
	if len(t.contacts) == 0 {
		return nil
	}
	infos := make([]pointerTypeInfo, 0, len(t.contacts))
	for _, c := range t.contacts {
		f, ok := special[c]
		if !ok {
			f = pointerFlagUpdate | pointerFlagInRange | pointerFlagInContact
		}
		if c.primary {
			f |= pointerFlagPrimary
		}
		var pi pointerTypeInfo
		pi.Type = ptTouch
		pi.Touch.PointerInfo.PointerType = ptTouch
		pi.Touch.PointerInfo.PointerID = c.slot
		pi.Touch.PointerInfo.PointerFlags = f
		pi.Touch.PointerInfo.PtPixelLocation = POINT{c.x, c.y}
		pi.Touch.TouchMask = touchMaskContactArea | touchMaskOrientation | touchMaskPressure
		pi.Touch.RcContact = t.clampRect(c.x, c.y)
		pi.Touch.Orientation = 90
		pi.Touch.Pressure = 32000
		infos = append(infos, pi)
	}
	r, _, e := pInjectSyntheticPointerInput.Call(t.dev, uintptr(unsafe.Pointer(&infos[0])), uintptr(len(infos)))
	t.last = time.Now()
	if r == 0 {
		return lastErr(e)
	}
	return nil
}

func (t *Touch) cancelAllLocked() {
	flags := map[*contact]uint32{}
	for _, c := range t.contacts {
		flags[c] = pointerFlagUp | pointerFlagCanceled
	}
	_ = t.injectLocked(flags)
	t.contacts = map[int]*contact{}
	t.slots = [maxContacts]bool{}
}

// keepAlive re-sends held contacts so Windows doesn't time them out during a
// press-and-hold.
func (t *Touch) keepAlive() {
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			t.mu.Lock()
			if t.dev != 0 && len(t.contacts) > 0 && time.Since(t.last) > 40*time.Millisecond {
				_ = t.injectLocked(nil)
			}
			t.mu.Unlock()
		case <-t.stop:
			return
		}
	}
}

// --- Keyboard.

type keybdInput struct {
	Vk        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	ExtraInfo uintptr
}

type input struct {
	Type uint32
	_    uint32
	Ki   keybdInput
	_    [8]byte
}

const (
	inputKeyboard        = 1
	keyeventfExtendedKey = 0x1
	keyeventfKeyUp       = 0x2
	keyeventfUnicode     = 0x4
)

func init() {
	if unsafe.Sizeof(input{}) != 40 {
		panic("win: INPUT layout mismatch")
	}
}

func sendInputs(in []input) error {
	if len(in) == 0 {
		return nil
	}
	r, _, e := pSendInput.Call(uintptr(len(in)), uintptr(unsafe.Pointer(&in[0])), unsafe.Sizeof(input{}))
	if int(r) != len(in) {
		return lastErr(e)
	}
	return nil
}

// TypeText types text as Unicode key events, bypassing the PC's input method.
// "\n" becomes Enter.
func TypeText(s string) error {
	var in []input
	for _, line := range strings.SplitAfter(s, "\n") {
		text := strings.TrimSuffix(line, "\n")
		for _, u := range utf16.Encode([]rune(text)) {
			in = append(in,
				input{Type: inputKeyboard, Ki: keybdInput{Scan: u, Flags: keyeventfUnicode}},
				input{Type: inputKeyboard, Ki: keybdInput{Scan: u, Flags: keyeventfUnicode | keyeventfKeyUp}})
		}
		if strings.HasSuffix(line, "\n") {
			in = append(in, keyEvents(vkReturn, false)...)
			in = append(in, keyEvents(vkReturn, true)...)
		}
	}
	return sendInputs(in)
}

const vkReturn = 0x0D

var keyNames = map[string]uint16{
	"enter": 0x0D, "esc": 0x1B, "escape": 0x1B, "tab": 0x09, "backspace": 0x08, "delete": 0x2E, "del": 0x2E,
	"insert": 0x2D, "up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27, "home": 0x24, "end": 0x23,
	"pageup": 0x21, "pagedown": 0x22, "space": 0x20, "ctrl": 0x11, "shift": 0x10, "alt": 0x12, "win": 0x5B,
	"capslock": 0x14, "printscreen": 0x2C, "apps": 0x5D,
	"f1": 0x70, "f2": 0x71, "f3": 0x72, "f4": 0x73, "f5": 0x74, "f6": 0x75, "f7": 0x76, "f8": 0x77,
	"f9": 0x78, "f10": 0x79, "f11": 0x7A, "f12": 0x7B,
}

var extendedVK = map[uint16]bool{0x2E: true, 0x2D: true, 0x26: true, 0x28: true, 0x25: true, 0x27: true,
	0x24: true, 0x23: true, 0x21: true, 0x22: true, 0x5B: true, 0x5D: true}

func vkOf(name string) (uint16, bool) {
	n := strings.ToLower(name)
	if vk, ok := keyNames[n]; ok {
		return vk, true
	}
	if len(n) == 1 {
		c := n[0]
		if c >= 'a' && c <= 'z' {
			return uint16(c - 'a' + 'A'), true
		}
		if c >= '0' && c <= '9' {
			return uint16(c), true
		}
		switch c {
		case '/':
			return 0xBF, true
		case '.':
			return 0xBE, true
		case ',':
			return 0xBC, true
		case '-':
			return 0xBD, true
		case '=':
			return 0xBB, true
		case ';':
			return 0xBA, true
		case '\'':
			return 0xDE, true
		case '[':
			return 0xDB, true
		case ']':
			return 0xDD, true
		case '\\':
			return 0xDC, true
		case '`':
			return 0xC0, true
		}
	}
	return 0, false
}

func keyEvents(vk uint16, up bool) []input {
	scan, _, _ := pMapVirtualKeyW.Call(uintptr(vk), 0)
	f := uint32(0)
	if extendedVK[vk] {
		f |= keyeventfExtendedKey
	}
	if up {
		f |= keyeventfKeyUp
	}
	return []input{{Type: inputKeyboard, Ki: keybdInput{Vk: vk, Scan: uint16(scan), Flags: f}}}
}

// PressKey presses a key with optional modifiers ("ctrl", "shift", "alt",
// "win"), e.g. PressKey("c", "ctrl").
func PressKey(key string, mods ...string) error {
	vk, ok := vkOf(key)
	if !ok {
		return errors.New("unknown key " + key)
	}
	var in []input
	var modVKs []uint16
	for _, m := range mods {
		if mvk, ok := vkOf(m); ok {
			modVKs = append(modVKs, mvk)
			in = append(in, keyEvents(mvk, false)...)
		}
	}
	in = append(in, keyEvents(vk, false)...)
	in = append(in, keyEvents(vk, true)...)
	for i := len(modVKs) - 1; i >= 0; i-- {
		in = append(in, keyEvents(modVKs[i], true)...)
	}
	return sendInputs(in)
}

// --- Clipboard (text), used to paste multi-line text.

const (
	cfText        = 1
	cfOEMText     = 7
	cfUnicodeText = 13
	gmemMoveable  = 0x2
)

var errClipboardBusy = errors.New("clipboard busy")

// errClipboardUnsaved: what is on the clipboard cannot be saved whole, so
// that putting back what a snapshot kept would lose it (see snapshotLoss).
var errClipboardUnsaved = errors.New("it cannot be saved whole")

// errPasteBusy: an earlier paste, or its put-back, has held the clipboard
// for longer than a paste waits (pasteWait).
var errPasteBusy = errors.New("an earlier paste still holds the clipboard")

// errPasteLate: a paste took too long to get to putting its text on the
// clipboard (pasteLate).
var errPasteLate = errors.New("too late to paste")

// ErrNotPasted is in the error of a PasteText (TypeOrPaste) that pasted
// nothing and left the clipboard as it was: an earlier paste, or something
// else this program does with the clipboard, still held it after
// pasteWait; what was on it could not be saved first (another program had
// it open, or it holds what cannot be saved whole: see snapshotLoss);
// saving it took past pasteLate; or the clipboard was busy for the text.
// The text is lost unless it is sent again.
var ErrNotPasted = errors.New("not pasted")

// lockWithin takes mu, waiting at most d for it, and reports whether it
// did. It tries every 10 ms: what holds the clipboard's locks (clipOwn,
// pasteChain) may be waiting on another program for as long as that takes,
// and a wait in Lock could not be given up.
func lockWithin(mu *sync.Mutex, d time.Duration) bool {
	if mu.TryLock() {
		return true
	}
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(min(10*time.Millisecond, time.Until(end)))
		if mu.TryLock() {
			return true
		}
	}
	return false
}

// openClipboard opens the clipboard and returns the function that closes
// it. Windows ties an open clipboard to the thread that opened it:
// GetClipboardData, SetClipboardData and CloseClipboard fail on any other.
// So the goroutine is kept on its OS thread until the clipboard is closed;
// otherwise a big allocation or a garbage collection in between can move
// it, and the clipboard then stays open (copy and paste failing in every
// other program) until this one happens to open it again.
//
// Everything here that opens the clipboard opens it with this. A var for
// the tests, which stand in for it for the whole run (clip_test.go).
var openClipboard = func() (closeClip func(), err error) {
	return openOnThread(func() bool {
		r, _, _ := pOpenClipboard.Call(0)
		return r != 0
	}, func() { pCloseClipboard.Call() })
}

// openOnThread calls tryOpen until it succeeds, for up to 200 ms (another
// program may have the clipboard open), with the goroutine locked to its
// OS thread. The thread stays locked until the function it returns has
// called closeIt; calling that function again does nothing.
func openOnThread(tryOpen func() bool, closeIt func()) (func(), error) {
	runtime.LockOSThread()
	for i := 0; !tryOpen(); i++ {
		if i == 19 {
			runtime.UnlockOSThread()
			return nil, errClipboardBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
	closed := false
	return func() {
		if !closed {
			closed = true
			closeIt()
			runtime.UnlockOSThread()
		}
	}, nil
}

// ClipboardText returns the clipboard's text (or "").
func ClipboardText() string {
	closeClip, err := openClipboard()
	if err != nil {
		return ""
	}
	defer closeClip()
	u, _ := clipText(-1)
	closeClip() // before the text is turned into a string
	return clipString(u)
}

// SetClipboardText puts text on the clipboard.
func SetClipboardText(s string) error {
	return setClipboard([]clipItem{textItem(s)})
}

// textItem is s in the clipboard's text format: UTF-16 ending in a NUL.
func textItem(s string) clipItem {
	u := make([]uint16, 0, len(s)+1)
	for _, r := range s {
		u = utf16.AppendRune(u, r)
	}
	u = append(u, 0)
	return clipItem{cfUnicodeText, unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), len(u)*2)}
}

// setClipboard empties the clipboard and puts items on it in their order
// (none leaves it empty). Their data is copied into global memory first,
// so that the clipboard stays open only for handing that over. It returns
// errClipboardBusy if the clipboard could not be opened, which changes
// nothing; otherwise the first failure to put an item on, the others being
// put on regardless.
func setClipboard(items []clipItem) error {
	hs := make([]uintptr, len(items))
	var first error
	for i, it := range items {
		h, err := globalCopy(it.data)
		if err != nil && first == nil {
			first = err
		}
		hs[i] = h
	}
	closeClip, err := openClipboard()
	if err != nil {
		for _, h := range hs {
			if h != 0 {
				pGlobalFree.Call(h)
			}
		}
		return err
	}
	defer closeClip()
	pEmptyClipboard.Call()
	for i, h := range hs {
		if h == 0 {
			continue
		}
		if r, _, e := pSetClipboardData.Call(uintptr(items[i].format), h); r == 0 {
			pGlobalFree.Call(h) // still ours: only a handle put on belongs to the clipboard
			if first == nil {
				first = lastErr(e)
			}
		}
	}
	return first
}

// globalCopy copies data into movable global memory, which is what
// SetClipboardData takes.
func globalCopy(data []byte) (uintptr, error) {
	h, _, e := pGlobalAlloc.Call(gmemMoveable, uintptr(len(data)))
	if h == 0 {
		return 0, lastErr(e)
	}
	p, _, e := pGlobalLock.Call(h)
	if p == 0 {
		pGlobalFree.Call(h)
		return 0, lastErr(e)
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(data)), data)
	pGlobalUnlock.Call(h)
	return h, nil
}

var (
	pEnumClipboardFormats       = user32.NewProc("EnumClipboardFormats")
	pGetClipboardFormatNameW    = user32.NewProc("GetClipboardFormatNameW")
	pGetClipboardSequenceNumber = user32.NewProc("GetClipboardSequenceNumber")
	pGlobalFree                 = kernel32.NewProc("GlobalFree")
)

type clipItem struct {
	format uint32
	data   []byte
}

// skipClipFormat reports formats whose data is not plain memory (GDI
// handles, which Windows re-creates from the memory formats we do keep) or
// points into the process that copied it (OLE's own bookkeeping). name is
// the format's name (clipFormatName).
func skipClipFormat(f uint32, name string) bool {
	switch {
	case f == 2 || f == 3 || f == 9 || f == 14: // BITMAP, METAFILEPICT, PALETTE, ENHMETAFILE
		return true
	case f >= 0x80 && f <= 0x8E: // owner-display and DSP formats
		return true
	case f >= 0x200 && f <= 0x3FF: // private and GDI-object formats
		return true
	}
	switch name {
	case "DataObject", "Ole Private Data", "OleClipboardPersistOnFlush":
		return true
	}
	return false
}

// clipFormatName is a registered format's name ("" for the standard ones).
func clipFormatName(f uint32) string {
	if f < 0xC000 {
		return ""
	}
	buf := make([]uint16, 128)
	n, _, _ := pGetClipboardFormatNameW.Call(uintptr(f), uintptr(unsafe.Pointer(&buf[0])), 128)
	return string(utf16.Decode(buf[:n]))
}

// oleFormat reports OLE's formats for embedding and linking: the slowest
// to make (Embed Source is the whole document or workbook), and taken only
// by Paste Special, to paste an object or a link.
func oleFormat(name string) bool {
	switch strings.ToLower(name) {
	case "embed source", "embedded object", "link source", "link source descriptor",
		"object descriptor", "native", "ownerlink", "objectlink":
		return true
	}
	return false
}

// lateClipFormat reports the formats a snapshot for a paste still takes
// once it has run out of time (pasteSnapshotTime), small and what is
// pasted most: Unicode text, its locale, copied files, and whether they
// were cut or copied ("Preferred DropEffect": without it a cut would be
// put back as a copy). name is the format's name (clipFormatName). Not
// CF_TEXT or CF_OEMTEXT: Windows makes them from the Unicode text once it
// is put back, while a program that offers its own (Office does) would
// make the text all over again for each; a program that offers only
// CF_TEXT makes it once anyway, for the Unicode text.
func lateClipFormat(f uint32, name string) bool {
	switch f {
	case cfUnicodeText, cfLocale, cfHDROP:
		return true
	}
	return strings.EqualFold(name, "Preferred DropEffect")
}

// pasteSnapshotTime is how long the snapshot for a paste takes every
// format it keeps; after that, only lateClipFormat's.
const pasteSnapshotTime = time.Second

// snapshotTake decides whether a snapshot takes format f, named name
// (clipFormatName), elapsed into it: a full one takes every format whose
// data is memory (skipClipFormat); one for a paste (forPaste) leaves out
// OLE's (oleFormat) too, and once it has taken pasteSnapshotTime all but
// lateClipFormat's, which are late: left out for time.
func snapshotTake(f uint32, name string, forPaste bool, elapsed time.Duration) (take, late bool) {
	switch {
	case skipClipFormat(f, name), forPaste && oleFormat(name):
		return false, false
	case forPaste && elapsed > pasteSnapshotTime && !lateClipFormat(f, name):
		return false, true
	}
	return true, false
}

// snapshotNote is the log line for a snapshot for a paste that took took,
// late naming the formats it left out for time (shortList): "" when it
// took no longer than pasteSnapshotTime.
func snapshotNote(took time.Duration, late []string) string {
	if took <= pasteSnapshotTime {
		return ""
	}
	msg := fmt.Sprintf("clipboard: saving it to put back after a paste took %v", took.Round(time.Millisecond))
	if len(late) > 0 {
		msg += "; left out for time: " + shortList(late)
	}
	return msg
}

// shortList is names for the log: the first 8, then how many more.
func shortList(names []string) string {
	if len(names) > 8 {
		names = append(names[:8:8], fmt.Sprintf("%d more", len(names)-8))
	}
	return strings.Join(names, ", ")
}

// shownFormat is how the log names clipboard format f, its name name
// (clipFormatName): that name, the standard formats' own, or #f.
func shownFormat(f uint32, name string) string {
	switch {
	case name != "":
		return name
	case stdFormatNames[f] != "":
		return stdFormatNames[f]
	}
	return fmt.Sprintf("#%d", f)
}

var stdFormatNames = map[uint32]string{
	cfText: "CF_TEXT", cfBitmap: "CF_BITMAP", 3: "CF_METAFILEPICT", cfOEMText: "CF_OEMTEXT",
	cfDIB: "CF_DIB", cfUnicodeText: "CF_UNICODETEXT", 14: "CF_ENHMETAFILE", cfHDROP: "CF_HDROP",
	cfLocale: "CF_LOCALE", cfDIBV5: "CF_DIBV5",
}

// What a snapshot keeps at most: snapshotMax bytes in all, and besides
// that one picture (CF_DIB or CF_DIBV5, the first of them on the clipboard:
// Windows makes the other picture formats from it) of up to
// snapshotPictureMax. A screenshot of a few screens or a big photo is often
// all there is on the clipboard, and bigger than snapshotMax (a 24 MP photo
// takes 72 MB): not kept, it could not be put back (see snapshotLoss).
const (
	snapshotMax        = 64 << 20
	snapshotPictureMax = 256 << 20
)

// snapshotRoom is what a snapshot has kept so far, as far as room for more
// goes (snapshotMax). The zero value is an empty snapshot.
type snapshotRoom struct {
	total   int  // bytes kept, but for a picture kept on its own allowance
	picture bool // a picture was kept on its own allowance
}

// keep reports whether there is room for format f of n bytes, and counts
// it in if there is.
func (r *snapshotRoom) keep(f uint32, n int) bool {
	switch {
	case n < 0:
		return false
	case !r.picture && (f == cfDIB || f == cfDIBV5) && n <= snapshotPictureMax:
		r.picture = true
	case n <= snapshotMax-r.total:
		r.total += n
	default:
		return false
	}
	return true
}

// tooBig is a format a snapshot left out for its size (snapshotRoom).
type tooBig struct {
	format uint32
	name   string // shownFormat
	size   int
}

// snapshotLoss says why putting back a snapshot would lose what is on the
// clipboard, which a paste must not do (nil when it would not): kept is
// what the snapshot kept, missed names the formats it left out that a
// program could still have had (not memory, OLE's, left out for time: see
// snapshotTake; or not given when asked for), and big those it left out
// for their size. Putting back nothing would empty a clipboard that is not
// empty; a format left out for its size is lost unless Windows makes it
// from one kept (one picture format from another, CF_TEXT and CF_OEMTEXT
// from CF_UNICODETEXT). What else a snapshot leaves out is a loss it takes
// on knowingly, so long as something is kept.
func snapshotLoss(kept []clipItem, missed []string, big []tooBig) error {
	if len(kept) == 0 {
		var all []string
		for _, b := range big {
			all = append(all, b.name)
		}
		if all = append(all, missed...); len(all) == 0 {
			return nil // empty
		}
		return fmt.Errorf("%w: none of it can be (%s)", errClipboardUnsaved, shortList(all))
	}
	has := func(fs ...uint32) bool {
		return slices.ContainsFunc(kept, func(it clipItem) bool { return slices.Contains(fs, it.format) })
	}
	for _, b := range big {
		switch b.format {
		case cfDIB, cfDIBV5:
			if has(cfDIB, cfDIBV5) {
				continue
			}
		case cfText, cfOEMText:
			if has(cfUnicodeText) {
				continue
			}
		}
		return fmt.Errorf("%w: %s (%d MB) is too big", errClipboardUnsaved, b.name, (b.size+1<<20-1)>>20)
	}
	return nil
}

// snapshotClipboard copies every memory-backed format on the clipboard
// (text, rich text, HTML, images, copied files…), as much as there is room
// for (snapshotRoom). It returns errClipboardBusy when the clipboard could
// not be opened, and errClipboardUnsaved when putting back what it kept
// would lose what is there (snapshotLoss: nothing kept of a clipboard that
// is not empty, or a format left out for its size); no items then. No
// items and no error is an empty clipboard.
//
// Programs make many formats only when asked for them (Office does), and
// asking waits for that. So the snapshot for a paste (forPaste), which the
// paste waits for, leaves out OLE's formats, and once it has taken
// pasteSnapshotTime most others too (snapshotTake), saying so in the log.
// What it keeps by then comes first anyway: programs put their richest
// formats on the clipboard first. A format already being made when the
// time is up is still waited for, however long that takes: only handling
// the paste away from the connection's read loop (internal/host) keeps
// input flowing meanwhile, and a paste that took too long pastes nothing
// (pasteLate).
func snapshotClipboard(forPaste bool) ([]clipItem, error) {
	closeClip, err := openClipboard()
	if err != nil {
		return nil, err
	}
	defer closeClip()
	start := time.Now()
	var (
		out    []clipItem
		room   snapshotRoom
		late   []string // left out for time
		missed []string // left out, though a program could have had it
		big    []tooBig // left out for its size
	)
	for f := uintptr(0); ; {
		r, _, _ := pEnumClipboardFormats.Call(f)
		if r == 0 {
			break
		}
		f = r
		name := clipFormatName(uint32(f))
		take, isLate := snapshotTake(uint32(f), name, forPaste, time.Since(start))
		if !take {
			missed = append(missed, shownFormat(uint32(f), name))
			if isLate {
				late = append(late, shownFormat(uint32(f), name))
			}
			continue
		}
		h, _, _ := pGetClipboardData.Call(f)
		if h == 0 {
			// Its program did not make it (in time): it may yet, for a paste
			// after the put-back.
			missed = append(missed, shownFormat(uint32(f), name))
			continue
		}
		n, _, _ := pGlobalSize.Call(h)
		if n == 0 {
			continue
		}
		p, _, _ := pGlobalLock.Call(h)
		if p == 0 {
			missed = append(missed, shownFormat(uint32(f), name))
			continue
		}
		if !room.keep(uint32(f), int(n)) {
			pGlobalUnlock.Call(h)
			big = append(big, tooBig{uint32(f), shownFormat(uint32(f), name), int(n)})
			continue
		}
		b := make([]byte, n)
		copy(b, unsafe.Slice((*byte)(unsafe.Pointer(p)), n))
		pGlobalUnlock.Call(h)
		out = append(out, clipItem{uint32(f), b})
	}
	took := time.Since(start)
	closeClip()
	if forPaste && ClipboardLogf != nil {
		if note := snapshotNote(took, late); note != "" {
			ClipboardLogf("%s", note)
		}
	}
	if err := snapshotLoss(out, missed, big); err != nil {
		return nil, err
	}
	return out, nil
}

// restoreClipboard replaces the clipboard with a snapshot (an empty snapshot
// leaves it empty). A format that cannot be put back is left out.
func restoreClipboard(items []clipItem) error {
	if err := setClipboard(items); errors.Is(err, errClipboardBusy) {
		return err
	}
	return nil
}

// clipboardSeq is the clipboard's sequence number, which every change of
// it moves on. A var for the tests, as openClipboard (and clipPaste.seq,
// which took it before they could stand in for it).
var clipboardSeq = func() uintptr {
	r, _, _ := pGetClipboardSequenceNumber.Call()
	return r
}

// PasteText pastes text with Ctrl+V, then puts back whatever was on the
// clipboard before (all formats, but for what snapshotClipboard leaves out
// for a paste), unless something else was copied in the meantime. It
// pastes nothing and leaves the clipboard as it is, saying so with
// ErrNotPasted, when this program is not through with the clipboard within
// pasteWait (an earlier paste, the clipboard watcher), when what is on the
// clipboard cannot be saved first (another program has it open, or it
// holds what cannot be saved whole), when saving it took past pasteLate,
// or when the clipboard is busy for the text; when the text goes on only
// in part, or Ctrl+V cannot be pressed, it returns why, and the clipboard
// is put back all the same (see pasteChain).
func PasteText(s string) error {
	return paste.paste(s, clipPaste)
}

// pasteKeep is how long a paste's text stays on the clipboard after its
// Ctrl+V, for the program it went to to take it, before what was there
// before is put back.
const pasteKeep = 800 * time.Millisecond

// How many more times a put-back that finds the clipboard busy is tried,
// and how long after. A put-back waits for clipOwn as long as that pause:
// it holds pasteChain's lock meanwhile, which a paste waits for.
const (
	putBackTries = 3
	putBackPause = 400 * time.Millisecond
)

// pasteWait is how long a paste waits for this program to be through with
// what else it does with the clipboard: an earlier paste or its put-back
// (pasteChain's lock), the clipboard watcher reading a copy, the phone's
// copy or files going on (clipOwn). Then it gives up and pastes nothing:
// what holds the clipboard may be waiting for a program that copied, asked
// for a format it makes only when asked, for as long as it takes (a paste
// stuck so, waited for without end, held up every paste after it, each
// then pasting into whatever window was in front once it came back), and
// a paste that gives up does it well before the host tells the phone that
// its input waits (inputSlow in internal/host, 10 s).
const pasteWait = 5 * time.Second

// pasteLate: a paste that has taken this long by the time it is to put its
// text on the clipboard (saving what is there waited that long for the
// program that copied it) pastes nothing. The host gives up on input that
// takes 30 s (inputGiveUp in internal/host) and goes on with what came
// after it: this paste would land late, after what came after it, in
// whatever window is in front by then, maybe after the session ended.
const pasteLate = 25 * time.Second

// pasteChain is pastes in a row, each before the clipboard went back after
// the one before: the clipboard as it was before the first is put back
// after the last. A paste that does not change the clipboard (it was busy)
// leaves the chain as it was, its put-back still to come; one that does,
// even when its Ctrl+V cannot be pressed or the text went on only in part,
// becomes the chain's last, whose put-back is the one that counts.
// Something copied in the middle (the clipboard is not the last paste's
// text any more) is what a paste after it saves and puts back: a chain
// begins anew. A paste that begins one and cannot save the clipboard (it
// was busy, it holds what cannot be saved whole, or saving it took too
// long) does not change it either: what it could not save, it could not
// put back.
//
// A paste waits for its lock pasteWait at most (lockWithin); a put-back
// waits as long as it takes: what holds the lock for long is a paste
// saving the clipboard, waiting for the program that copied, and a paste
// that saves it begins a chain, so the put-back of the chain before is
// moot by then (see paste).
type pasteChain struct {
	mu      sync.Mutex // held for a paste, and for a put-back
	saved   []clipItem // the clipboard from before the chain's first paste
	pending bool       // a chain is on: its put-back is still to come
	gen     int        // the chain's last paste that changed the clipboard
	seq     uintptr    // the clipboard's sequence number right after that change
}

var paste pasteChain

// pasteIO is what a paste does to the clipboard and the keyboard, and how
// long it waits (the tests play them).
type pasteIO struct {
	// own runs f as this program's own doing on the clipboard (see
	// clipOwn), once what else this program does with the clipboard is
	// through, waiting at most wait for that: if it is not through by then,
	// own does not run f and returns an error wrapping errClipboardBusy.
	// seq, snapshot, set and putBack are called only in f.
	own func(wait time.Duration, f func()) error
	// seq is the clipboard's sequence number now.
	seq func() uintptr
	// snapshot is what is on the clipboard, as a paste saves it
	// (snapshotClipboard); an error says that nothing was saved (the
	// clipboard was busy, or what is on it cannot be saved whole): not that
	// it is empty.
	snapshot func() ([]clipItem, error)
	// set puts the text on the clipboard as this program's own, and returns
	// the sequence number after; errClipboardBusy says that the clipboard
	// could not be opened, which changed nothing.
	set func(s string) (uintptr, error)
	// press presses Ctrl+V.
	press func() error
	// putBack puts saved on the clipboard, unless it has changed since seq;
	// errClipboardBusy says that the clipboard could not be opened.
	putBack func(seq uintptr, saved []clipItem) error
	// after runs f in d.
	after func(d time.Duration, f func())
	// now is the time now, by which a paste tells how long it has taken
	// (pasteLate).
	now func() time.Time
	// wait is how long a paste waits for the clipboard (pasteWait).
	wait time.Duration
	// logf writes a line to the log (ClipboardLogf).
	logf func(format string, a ...any)
}

// clipPaste is pasteIO for the clipboard and the keyboard. Both the text
// and the put-back clipboard are this program's doing, not something to
// share with the phone (see clipOwn), nor for clipboard history and the
// cloud clipboard (see privateMarks): the text is typing, not a copy, and
// what is put back was offered to them when it was copied.
var clipPaste = pasteIO{
	own:      ownClipboard,
	seq:      clipboardSeq,
	snapshot: func() ([]clipItem, error) { return snapshotClipboard(true) },
	set: func(s string) (uintptr, error) {
		err := setClipboard(privateText(s))
		if !errors.Is(err, errClipboardBusy) {
			markOwnLocked() // changed, if only in part
		}
		return clipboardSeq(), err
	},
	press: func() error { return PressKey("v", "ctrl") },
	putBack: func(seq uintptr, saved []clipItem) error {
		if clipboardSeq() != seq {
			return nil // something else was copied meanwhile: it stays
		}
		if err := restoreClipboard(withMarks(saved, privateMarks())); err != nil {
			return err
		}
		markOwnLocked()
		return nil
	},
	after: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
	now:   time.Now,
	wait:  pasteWait,
	logf: func(format string, a ...any) {
		if ClipboardLogf != nil {
			ClipboardLogf(format, a...)
		}
	},
}

// paste is PasteText, with pio doing what it does.
func (p *pasteChain) paste(s string, pio pasteIO) error {
	start := pio.now()
	if !lockWithin(&p.mu, pio.wait) {
		// The one before is stuck, most likely saving the clipboard (see
		// pasteWait): this one would be held up as long.
		return fmt.Errorf("%w: %w after %v", ErrNotPasted, errPasteBusy, pio.wait)
	}
	defer p.mu.Unlock()
	var (
		saved = p.saved
		fresh bool
		why   error // why nothing changed, the text not pasted
		seq   uintptr
		err   error
	)
	// Saved and written over in one go (pio.own): the clipboard watcher
	// (clipboardChange), which keeps the clipboard open for as long as the
	// program that copied takes to make the text (seconds, for a big copy
	// in Excel), does not have it in between, and the user is left less
	// time to copy something that the text then goes over.
	if busy := pio.own(pio.wait-pio.now().Sub(start), func() {
		if fresh = !p.pending || pio.seq() != p.seq; fresh {
			if saved, why = pio.snapshot(); why != nil {
				// What could not be saved is not written over.
				why = fmt.Errorf("saving what is on the clipboard: %w", why)
				return
			}
		}
		if took := pio.now().Sub(start); took > pasteLate {
			why = fmt.Errorf("%w, %v after the text came", errPasteLate, took.Round(time.Second))
			return
		}
		if seq, err = pio.set(s); errors.Is(err, errClipboardBusy) {
			why = fmt.Errorf("putting the text on the clipboard: %w", err)
		}
	}); busy != nil {
		// Nothing looked at, nothing changed: a chain on goes on as it was.
		return fmt.Errorf("%w: %w", ErrNotPasted, busy)
	}
	if why != nil {
		// Nothing changed. A chain on goes on as it was, its put-back still
		// to come; one that was to begin does not (and one before it is
		// over: its text is no longer on the clipboard).
		if fresh {
			p.saved, p.pending = nil, false
		}
		return fmt.Errorf("%w: %w", ErrNotPasted, why)
	}
	p.saved, p.pending, p.seq = saved, true, seq
	p.gen++
	gen := p.gen
	if err == nil {
		err = pio.press()
	}
	pio.after(pasteKeep, func() { p.finish(gen, pio, 0) })
	return err
}

// finish puts the clipboard back after paste gen, unless a later paste has
// changed it since (that one puts it back) or the chain is over. A
// clipboard that is busy just then is tried again a little later, up to
// putBackTries times; then the paste's text stays on it, and the log says
// so.
func (p *pasteChain) finish(gen int, pio pasteIO, tries int) {
	p.mu.Lock() // see pasteChain
	defer p.mu.Unlock()
	if gen != p.gen || !p.pending {
		return
	}
	var err error
	if busy := pio.own(putBackPause, func() { err = pio.putBack(p.seq, p.saved) }); busy != nil {
		err = busy
	}
	if errors.Is(err, errClipboardBusy) && tries < putBackTries {
		pio.after(putBackPause, func() { p.finish(gen, pio, tries+1) })
		return
	}
	if err != nil {
		pio.logf("clipboard: gave up putting back what was on it before a paste: %v at all %d tries, %v apart; the pasted text stays on it unless something was copied since", err, tries+1, putBackPause)
	}
	p.saved, p.pending = nil, false
}

// ClipboardSelfTest snapshots the clipboard, puts test data on it, checks a
// snapshot/restore round trip of that data, and puts the original back. It
// leaves a clipboard it cannot save first as it is, and says so when it
// cannot put the original back.
func ClipboardSelfTest() (err error) {
	orig, err := snapshotClipboard(false)
	if err != nil {
		return fmt.Errorf("saving the clipboard (left as it is): %w", err)
	}
	defer func() {
		if perr := restoreClipboard(orig); perr != nil {
			err = errors.Join(err, fmt.Errorf("putting the clipboard back: %w", perr))
		}
	}()
	html, _, _ := pRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(utf16z("HTML Format"))))
	test := []clipItem{{13, []byte{'p', 0, 'd', 0, 0, 0}}, {uint32(html), []byte("Version:0.9\r\n<b>palmdesk</b>")}}
	if err := restoreClipboard(test); err != nil {
		return err
	}
	got, err := snapshotClipboard(false)
	if err != nil {
		return err
	}
	if err := SetClipboardText("x"); err != nil {
		return err
	}
	if err := restoreClipboard(got); err != nil {
		return err
	}
	back, err := snapshotClipboard(false)
	if err != nil {
		return err
	}
	find := func(items []clipItem, f uint32) []byte {
		for _, it := range items {
			if it.format == f {
				return it.data
			}
		}
		return nil
	}
	for _, t := range test {
		b := find(back, t.format)
		if len(b) < len(t.data) || string(b[:len(t.data)]) != string(t.data) {
			return fmt.Errorf("format %d did not survive (got %d bytes)", t.format, len(b))
		}
	}
	return nil
}

var pRegisterClipboardFormatW = user32.NewProc("RegisterClipboardFormatW")
