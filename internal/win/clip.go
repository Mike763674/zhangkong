//go:build windows

package win

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The clipboard shared with the phone: text the user copies on the PC goes
// to the phone, text from the phone goes on the PC's clipboard, and files
// the phone sends go on it the way Explorer and other apps take them.

const (
	cfBitmap = 2
	cfDIB    = 8
	cfHDROP  = 15
	cfLocale = 16
	cfDIBV5  = 17
)

var pIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")

var pCountClipboardFormats = user32.NewProc("CountClipboardFormats")

// ClipboardLogf, when set, gets the clipboard code's lines for the log (a
// paste's slow snapshot, a put-back given up on, a picture too big to
// decode). The host is to set it to its log once, before any session
// starts.
var ClipboardLogf func(format string, a ...any)

// clipOwn tells the clipboard changes this program made (the phone's text,
// typed text pasted and put back, files the phone sent) from the user's own
// copies: only the user's copies go to the phone. Its lock is held over
// such a change and its marking, so that the clipboard watcher
// (clipboardChange) never reads one unmarked, and over a paste's saving of
// what is on the clipboard (pasteChain) as over the watcher's reading, so
// that the one does not find the clipboard busy with the other.
//
// Those two wait, with the lock held and the clipboard open, for the
// program that copied to make a format it makes only when asked, for as
// long as that takes: maybe for good. So the lock is never waited for
// without end (ownClipboard): a change for the phone (its copy, files)
// waits clipOwnWait, a paste what is left of pasteWait, a put-back
// putBackPause; then each gives up as on a busy clipboard (what holds the
// lock that long has had the clipboard open all along: nothing else could
// be done with it anyway). The watcher does not wait: it looks again at
// its next tick.
//
// Lock order: pasteChain's lock, then clipOwn's, then the clipboard itself
// (OpenClipboard, tried for 200 ms), never the other way round: nothing
// that holds clipOwn's lock takes pasteChain's, and nothing that has the
// clipboard open takes either.
var clipOwn struct {
	sync.Mutex
	seqs map[uintptr]bool
}

// clipOwnWait is how long a change of the clipboard for the phone (its
// copy, files it sent) waits for clipOwn: for the watcher reading a copy,
// or a paste saving what is on the clipboard, its program slow to make it.
// A var for the tests, which wait less.
var clipOwnWait = 5 * time.Second

// ownClipboard runs f with clipOwn's lock held, as this program's own doing
// on the clipboard, if it gets the lock within wait; otherwise it returns
// an error wrapping errClipboardBusy, and f is not run.
func ownClipboard(wait time.Duration, f func()) error {
	if !lockWithin(&clipOwn.Mutex, wait) {
		return fmt.Errorf("%w: in use by this program for over %v", errClipboardBusy, max(wait, 0).Round(10*time.Millisecond))
	}
	defer clipOwn.Unlock()
	f()
	return nil
}

func markOwnLocked() {
	if clipOwn.seqs == nil || len(clipOwn.seqs) > 64 {
		clipOwn.seqs = map[uintptr]bool{}
	}
	clipOwn.seqs[clipboardSeq()] = true
}

func regFormat(name string) uintptr {
	r, _, _ := pRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(utf16z(name))))
	return r
}

func clipHas(f uintptr) bool {
	r, _, _ := pIsClipboardFormatAvailable.Call(f)
	return r != 0
}

// clipData copies one format's data (the clipboard must be open).
func clipData(f uintptr) []byte {
	h, _, _ := pGetClipboardData.Call(f)
	if h == 0 {
		return nil
	}
	n, _, _ := pGlobalSize.Call(h)
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 || n == 0 {
		return nil
	}
	defer pGlobalUnlock.Call(h)
	b := make([]byte, n)
	copy(b, unsafe.Slice((*byte)(unsafe.Pointer(p)), n))
	return b
}

// clipText copies the clipboard's text, up to the NUL that ends it (the
// clipboard must be open); see cutText for limit.
func clipText(limit int) (u []uint16, ok bool) {
	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return nil, false
	}
	n, _, _ := pGlobalSize.Call(h)
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return nil, false
	}
	defer pGlobalUnlock.Call(h)
	return cutText(unsafe.Slice((*uint16)(unsafe.Pointer(p)), n/2), limit)
}

// cutText copies u up to its first NUL (all of it if there is none). Text
// of more than limit units (limit >= 0) is not copied at all: ok is false.
func cutText(u []uint16, limit int) (text []uint16, ok bool) {
	if limit >= 0 && len(u) > limit {
		u = u[:limit+1] // room for limit units and the NUL
	}
	if i := slices.Index(u, 0); i >= 0 {
		u = u[:i]
	} else if limit >= 0 && len(u) > limit {
		return nil, false
	}
	return slices.Clone(u), true
}

// clipString makes clipboard text a string the way string(utf16.Decode(u))
// does, a surrogate out of its pair (an emoji cut in half) becoming one
// U+FFFD, but without a rune for every unit in between. UTF16ToString keeps
// such a surrogate as it is (WTF-8), which is not UTF-8 (and JSON would
// make each of its 3 bytes a U+FFFD), so only text with one is decoded the
// long way.
func clipString(u []uint16) string {
	if s := windows.UTF16ToString(u); utf8.ValidString(s) {
		return s
	}
	return string(utf16.Decode(u))
}

// clipPrivate reports whether the app that copied asked clipboard monitors
// and history to leave it alone (password managers do).
func clipPrivate() bool {
	if clipHas(regFormat("ExcludeClipboardContentFromMonitorProcessing")) {
		return true
	}
	for _, n := range []string{"CanIncludeInClipboardHistory", "CanUploadToCloudClipboard"} {
		if f := regFormat(n); clipHas(f) {
			if d := clipData(f); len(d) >= 4 && binary.LittleEndian.Uint32(d) == 0 {
				return true
			}
		}
	}
	return false
}

// ClipboardSeq is the clipboard's change counter.
func ClipboardSeq() uintptr { return clipboardSeq() }

// maxClipUnits is the most UTF-16 units of text ClipboardChange reads. In
// UTF-8 more is over the 1 MiB shared with the phone (maxClipText in
// internal/host), so such text is not even copied out.
const maxClipUnits = 1 << 20

// ClipKind is what a change of the clipboard brought (see ClipboardLook).
type ClipKind int

const (
	// ClipSame: nothing to tell, not even of a change: the clipboard did
	// not change, this program changed it, or it was busy, or this program
	// was busy with it (clipOwn): the change is looked at again next time.
	ClipSame    ClipKind = iota
	ClipText             // text the user copied
	ClipNoText           // a copy without text: a picture, files
	ClipPrivate          // a copy the app that made it marked private (password managers)
	ClipLong             // text of more than maxClipUnits, not copied out
	// ClipEmpty: the clipboard was emptied, or holds empty text (password
	// managers clear what they copied so, a few seconds later).
	ClipEmpty
)

// ClipboardChange reads the clipboard's text if it changed since seq and
// the change was the user's: not this program's own, not marked private,
// text at all, and not more than maxClipUnits. It returns the counter to
// compare with next time.
func ClipboardChange(seq uintptr) (now uintptr, text string, ok bool) {
	now, text, kind := ClipboardLook(seq)
	return now, text, kind == ClipText
}

// ClipboardLook is ClipboardChange, and says what a change of the user's
// that brought no text to share was. What a copy without text holds (a
// picture, files) is never asked for: only which formats it has, so the
// app that copied it is not made to render them.
func ClipboardLook(seq uintptr) (now uintptr, text string, kind ClipKind) {
	var u []uint16
	now, u, kind = clipboardChange(seq)
	if kind != ClipText {
		return now, "", kind
	}
	if text = clipString(u); text == "" {
		return now, "", ClipEmpty
	}
	return now, text, ClipText
}

// clipboardChange is ClipboardLook but for making a string of the text,
// which ClipboardLook does once neither the clipboard nor clipOwn is held.
// It does not wait for clipOwn (see there): held, it says ClipSame, with
// seq, and the change is looked at next time.
func clipboardChange(seq uintptr) (now uintptr, u []uint16, kind ClipKind) {
	if !clipOwn.TryLock() {
		return seq, nil, ClipSame
	}
	defer clipOwn.Unlock()
	now = clipboardSeq()
	if now == seq || clipOwn.seqs[now] {
		return now, nil, ClipSame
	}
	if !clipHas(cfUnicodeText) {
		if n, _, _ := pCountClipboardFormats.Call(); n == 0 {
			return now, nil, ClipEmpty
		}
		return now, nil, ClipNoText
	}
	closeClip, err := openClipboard()
	if err != nil {
		return seq, nil, ClipSame // busy: look again next time
	}
	defer closeClip()
	if clipPrivate() {
		return now, nil, ClipPrivate
	}
	if u, ok := clipText(maxClipUnits); ok {
		return now, u, ClipText
	}
	// No text after all (the app that copied it did not render it), or
	// more than maxClipUnits of it (clipText found no end in that many).
	if h, _, _ := pGetClipboardData.Call(cfUnicodeText); h != 0 {
		if n, _, _ := pGlobalSize.Call(h); n/2 > maxClipUnits {
			return now, nil, ClipLong
		}
	}
	return now, nil, ClipNoText
}

// SaveClipboard writes everything on the clipboard to a file, and
// RestoreClipboardFile puts it back (for self-tests that need the
// clipboard: the user's own is kept whole). A clipboard it cannot save
// whole (it is busy, or holds what a snapshot cannot keep: see
// snapshotLoss) it writes no file for, and it removes the file an earlier
// save left at path: put back, one with nothing in it would empty the
// clipboard, and an old one would put an old clipboard back over it.
func SaveClipboard(path string) error {
	items, err := snapshotClipboard(false)
	return writeClipboardFile(path, items, err)
}

// writeClipboardFile writes items to path for readClipboardFile; when err
// says that they could not be had, it removes what is at path instead, and
// returns err.
func writeClipboardFile(path string, items []clipItem, err error) error {
	if err != nil {
		if rerr := os.Remove(path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return errors.Join(err, rerr)
		}
		return err
	}
	var b bytes.Buffer
	for _, it := range items {
		var hdr [8]byte
		binary.LittleEndian.PutUint32(hdr[0:], it.format)
		binary.LittleEndian.PutUint32(hdr[4:], uint32(len(it.data)))
		b.Write(hdr[:])
		b.Write(it.data)
	}
	return os.WriteFile(path, b.Bytes(), 0o600)
}

func RestoreClipboardFile(path string) error {
	items, err := readClipboardFile(path)
	if err != nil {
		return err
	}
	return restoreClipboard(items)
}

// readClipboardFile reads what writeClipboardFile wrote.
func readClipboardFile(path string) ([]clipItem, error) {
	d, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []clipItem
	for len(d) >= 8 {
		f, n := binary.LittleEndian.Uint32(d[0:]), int(binary.LittleEndian.Uint32(d[4:]))
		if 8+n > len(d) {
			break
		}
		items = append(items, clipItem{f, d[8 : 8+n]})
		d = d[8+n:]
	}
	return items, nil
}

// ShareClipboardText puts text copied on the phone on the clipboard.
func ShareClipboardText(s string) error {
	return shareOwn([]clipItem{textItem(s)})
}

// ShareClipboardTextPrivate is ShareClipboardText for text the phone marks
// private (copied in a password manager: Android's
// ClipDescription.EXTRA_IS_SENSITIVE). It goes on the clipboard with
// privateMarks, the way password managers on the PC put theirs, so that it
// stays out of clipboard history and the cloud clipboard.
func ShareClipboardTextPrivate(s string) error {
	return shareOwn(privateText(s))
}

// shareOwn puts items on the clipboard as this program's own change (see
// clipOwn). Waiting for clipOwn longer than clipOwnWait, it gives up as on
// a busy clipboard.
func shareOwn(items []clipItem) error {
	var err error
	if busy := ownClipboard(clipOwnWait, func() {
		if err = setClipboard(items); err == nil {
			markOwnLocked()
		}
	}); busy != nil {
		return busy
	}
	return err
}

// privateText is s for the clipboard with privateMarks.
func privateText(s string) []clipItem {
	return withMarks([]clipItem{textItem(s)}, privateMarks())
}

// privateMarks are the formats that keep what is on the clipboard out of
// clipboard history, the cloud clipboard and the clipboard monitors that
// heed them, as password managers mark what they copy (clipPrivate reads
// them). Not "Clipboard Viewer Ignore", a looser convention of third-party
// programs: one that passes the clipboard on (to a remote desktop, say)
// might heed it too, and pasted text has to reach whatever window is in
// front.
func privateMarks() []clipItem {
	return []clipItem{
		{uint32(regFormat("ExcludeClipboardContentFromMonitorProcessing")), []byte{0}},
		{uint32(regFormat("CanIncludeInClipboardHistory")), []byte{0, 0, 0, 0}},
		{uint32(regFormat("CanUploadToCloudClipboard")), []byte{0, 0, 0, 0}},
	}
}

// withMarks returns items followed by marks, which take the place of any
// item of the same format; marks without a format (0: not registered) are
// left out, and no items stay no items.
func withMarks(items, marks []clipItem) []clipItem {
	if len(items) == 0 {
		return nil
	}
	marks = slices.DeleteFunc(slices.Clone(marks), func(m clipItem) bool { return m.format == 0 })
	out := make([]clipItem, 0, len(items)+len(marks))
	for _, it := range items {
		if !slices.ContainsFunc(marks, func(m clipItem) bool { return m.format == it.format }) {
			out = append(out, it)
		}
	}
	return append(out, marks...)
}

// ClipboardHasPicture reports whether the clipboard holds a picture.
func ClipboardHasPicture() bool {
	for _, f := range []uintptr{cfDIB, cfDIBV5, cfBitmap, regFormat("PNG")} {
		if clipHas(f) {
			return true
		}
	}
	return false
}

// ForegroundIsTerminal reports whether the window in front is a console.
func ForegroundIsTerminal() bool {
	fg, _, _ := pGetForegroundWindow.Call()
	if fg == 0 {
		return false
	}
	cls := make([]uint16, 256)
	pGetClassNameW.Call(fg, uintptr(unsafe.Pointer(&cls[0])), 256)
	return terminalClasses[str16(cls)]
}

// DownloadsDir is the user's Downloads folder.
func DownloadsDir() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0); err == nil {
		return p
	}
	return filepath.Join(os.Getenv("USERPROFILE"), "Downloads")
}

// IsPicture reports whether a file is a picture ShareFiles can put on the
// clipboard as one, by its name: whether it did, ShareFilesPictured tells.
func IsPicture(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	}
	return false
}

// ShareFiles puts files the phone sent on the clipboard: the files
// themselves (Explorer pastes them), the picture among them as a picture
// (apps paste it; Claude Code in a terminal with Alt+V), and, when there is
// no picture, their paths as text (to paste into a terminal or a chat).
func ShareFiles(paths []string, picture string) error {
	_, err := ShareFilesPictured(paths, picture)
	return err
}

// ShareFilesPictured is ShareFiles, and reports whether picture went on
// the clipboard as a picture (pictured): not when it does not decode or is
// too big to (see maxPictureMemory), and then only the files and their
// paths are there to paste. The phone should hear that a picture is ready
// to paste only when pictured. Waiting for clipOwn longer than
// clipOwnWait, it gives up as on a busy clipboard: nothing goes on it.
func ShareFilesPictured(paths []string, picture string) (pictured bool, err error) {
	var dib, pngData []byte
	if picture != "" {
		dib, pngData = loadPicture(picture)
	}
	items := []clipItem{
		{cfHDROP, dropFiles(paths)},
		{uint32(regFormat("Preferred DropEffect")), []byte{1, 0, 0, 0}}, // copy
	}
	if dib != nil {
		items = append(items, clipItem{cfDIB, dib})
	}
	if pngData != nil {
		items = append(items, clipItem{uint32(regFormat("PNG")), pngData})
	}
	if dib == nil {
		items = append(items, textItem(strings.Join(paths, "\r\n")))
	}
	if busy := ownClipboard(clipOwnWait, func() {
		// A format that cannot be put on is left out, as when a snapshot is
		// put back (but then the picture is not counted on).
		if err = setClipboard(items); !errors.Is(err, errClipboardBusy) {
			markOwnLocked()
		}
	}); busy != nil {
		return false, busy
	}
	if errors.Is(err, errClipboardBusy) {
		return false, err
	}
	return dib != nil && err == nil, nil
}

// dropFiles builds a DROPFILES block: the header, then each path in UTF-16
// ending in a zero, then one more zero.
func dropFiles(paths []string) []byte {
	var b bytes.Buffer
	hdr := make([]byte, 20)
	binary.LittleEndian.PutUint32(hdr[0:], 20) // pFiles
	binary.LittleEndian.PutUint32(hdr[16:], 1) // fWide
	b.Write(hdr)
	for _, p := range append(paths, "") {
		for _, c := range utf16.Encode([]rune(p)) {
			b.WriteByte(byte(c))
			b.WriteByte(byte(c >> 8))
		}
		b.Write([]byte{0, 0})
	}
	return b.Bytes()
}

// The most a picture the phone sends may be to go on the clipboard as a
// picture as well as a file: its file, and the memory decoding it can take
// (decodeMemory). Go's decoders make the whole image before reading any of
// it, as big as the file's header says: a crafted file of a few dozen bytes
// could ask for more than the PC has (and pictures come from anywhere:
// chats, the web). decodeMemory counts the worst a header leaves open, so
// it charges the largest phone photos (200 MP, 16320×12240) 1.4 GB, though
// they take about 0.3 GB; the worst JPEG (progressive CMYK, 24 bytes a
// pixel) can then have 67 MP.
const (
	maxPictureFile   = 100 << 20
	maxPictureMemory = 1536 << 20
)

// loadPicture decodes a picture for the clipboard: a 24-bit bottom-up DIB
// (what every app reads), at most 4096 pixels on the long side, and a PNG
// file's own bytes too (apps that read PNG keep its transparency). A
// picture that does not fit (pictureFits) gives neither.
func loadPicture(path string) (dib, pngData []byte) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil
	}
	c, kind, err := image.DecodeConfig(f)
	if err != nil {
		return nil, nil
	}
	progressive := false
	if kind == "jpeg" {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, nil
		}
		if progressive, err = jpegProgressive(f); err != nil {
			return nil, nil
		}
	}
	if !pictureFits(st.Size(), kind, c, progressive) {
		if ClipboardLogf != nil {
			ClipboardLogf("clipboard: a %d×%d %s of %d MB goes on as a file only: decoding it could take %d MB (a picture goes on if that is at most %d MB and its file at most %d MB)",
				c.Width, c.Height, kind, st.Size()>>20, decodeMemory(kind, c, progressive)>>20, maxPictureMemory>>20, maxPictureFile>>20)
		}
		return nil, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, nil
	}
	var src io.Reader = f // image.Decode buffers it
	if kind == "png" {
		pngData = make([]byte, st.Size())
		if _, err := io.ReadFull(f, pngData); err != nil {
			return nil, nil
		}
		src = bytes.NewReader(pngData)
	}
	img, _, err := image.Decode(src)
	if err != nil {
		return nil, nil
	}
	return toDIB(img), pngData
}

// pictureFits reports whether a picture file of size bytes, of kind
// (image.DecodeConfig's name for it) and saying it is c (and progressive,
// for a JPEG: jpegProgressive), is small enough for loadPicture to decode.
func pictureFits(size int64, kind string, c image.Config, progressive bool) bool {
	return size <= maxPictureFile && decodeMemory(kind, c, progressive) <= maxPictureMemory
}

// decodeMemory is the most memory Go's decoder can take for a picture of
// kind that says it is c (progressive: a JPEG whose frame header says so);
// math.MaxInt64 for a kind it does not know or too much to count. It
// counts the worst that c leaves open:
//   - a JPEG has a plane of a byte a pixel for each component (less when
//     subsampled), in whole blocks of up to 32×32 pixels; a progressive one
//     4 bytes a pixel more for each, its coefficients; and then an image of
//     4 bytes a pixel, which a CMYK picture always becomes, and one of 3
//     components when an Adobe marker says RGB (which may come anywhere in
//     the file, after what DecodeConfig reads);
//   - a PNG has 1 byte a pixel with a palette, 8 with 16-bit samples and 4
//     otherwise (a gray one with a transparent color becomes NRGBA, though
//     c says gray), and as much again when interlaced, for the images of
//     its passes (c does not say whether it is);
//   - a GIF's frame has 1 byte a pixel, and as much again to put an
//     interlaced one in order.
func decodeMemory(kind string, c image.Config, progressive bool) int64 {
	w, h := int64(c.Width), int64(c.Height)
	if w <= 0 || h <= 0 || w > math.MaxInt32 || h > math.MaxInt32 {
		return math.MaxInt64
	}
	var perPixel int64
	switch kind {
	case "jpeg":
		n := int64(3) // YCbCr or RGB
		switch c.ColorModel {
		case color.GrayModel:
			n = 1
		case color.CMYKModel:
			n = 4
		}
		perPixel = n
		if progressive {
			perPixel += 4 * n
		}
		if n > 1 {
			perPixel += 4
		}
		w, h = w+31, h+31
	case "png":
		perPixel = 4
		if _, ok := c.ColorModel.(color.Palette); ok {
			perPixel = 1
		} else if m := c.ColorModel; m == color.Gray16Model || m == color.RGBA64Model || m == color.NRGBA64Model {
			perPixel = 8
		}
		perPixel *= 2
	case "gif":
		perPixel = 2
	default:
		return math.MaxInt64
	}
	if px := w * h; px <= math.MaxInt64/perPixel {
		return px * perPixel
	}
	return math.MaxInt64
}

// jpegProgressive reports whether a JPEG is progressive: whether its frame
// header is SOF2 rather than SOF0 or SOF1 (the others Go does not decode).
// It finds that header the way image/jpeg does: past other segments by
// their length, and past bytes between them that are not a marker.
func jpegProgressive(r io.Reader) (bool, error) {
	br := bufio.NewReader(r)
	var b [2]byte
	if _, err := io.ReadFull(br, b[:]); err != nil {
		return false, err
	}
	if b != [2]byte{0xFF, 0xD8} {
		return false, errors.New("jpeg: no SOI marker")
	}
	for {
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return false, err
		}
		for b[0] != 0xFF {
			c, err := br.ReadByte()
			if err != nil {
				return false, err
			}
			b[0], b[1] = b[1], c
		}
		m := b[1]
		if m == 0 {
			continue // an 0xFF in data, escaped: no marker
		}
		for m == 0xFF { // fill bytes before a marker
			c, err := br.ReadByte()
			if err != nil {
				return false, err
			}
			m = c
		}
		switch {
		case m == 0xC0 || m == 0xC1:
			return false, nil
		case m == 0xC2:
			return true, nil
		case m == 0xD9 || m == 0xDA: // EOI, SOS
			return false, errors.New("jpeg: no frame header before the image data")
		case 0xD0 <= m && m <= 0xD7: // RSTn, which has no length
			continue
		}
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return false, err
		}
		n := int(binary.BigEndian.Uint16(b[:])) - 2
		if n < 0 {
			return false, errors.New("jpeg: short segment length")
		}
		if _, err := br.Discard(n); err != nil {
			return false, err
		}
	}
}

// toDIB makes img a 24-bit bottom-up DIB at most 4096 pixels on the long
// side, each of its pixels the average of the step×step it stands for (nil
// if img is too thin for one row or column of those).
func toDIB(img image.Image) []byte {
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
	binary.LittleEndian.PutUint32(dib[8:], uint32(oh)) // positive: bottom-up
	binary.LittleEndian.PutUint16(dib[12:], 1)
	binary.LittleEndian.PutUint16(dib[14:], 24)
	binary.LittleEndian.PutUint32(dib[20:], uint32(stride*oh))
	px := dib[40:]
	readRow := rowReader(img)
	if step == 1 {
		for y := 0; y < oh; y++ {
			readRow(r.Min.X, r.Min.Y+y, px[(oh-1-y)*stride:][:3*ow])
		}
		return dib
	}
	row := make([]byte, 3*ow*step)
	sum := make([]uint32, 3*ow)
	n := uint32(step * step)
	for y := 0; y < oh; y++ {
		clear(sum)
		for dy := 0; dy < step; dy++ {
			readRow(r.Min.X, r.Min.Y+y*step+dy, row)
			for i, j := 0, 0; i < len(sum); i += 3 {
				for k := 0; k < step; k, j = k+1, j+3 {
					sum[i] += uint32(row[j])
					sum[i+1] += uint32(row[j+1])
					sum[i+2] += uint32(row[j+2])
				}
			}
		}
		out := px[(oh-1-y)*stride:]
		for i, s := range sum {
			out[i] = byte(s / n)
		}
	}
	return dib
}

// rowReader returns a function that writes the pixels of row y from x0 on
// into dst as blue, green and red bytes (a DIB's order): the top bytes of
// what img.At(x, y).RGBA() gives. For the kinds of image the decoders make
// it reads their pixels directly, not through At: an interface call, an
// allocation and another interface call for every pixel took longer than
// decoding a photo.
func rowReader(img image.Image) func(x0, y int, dst []byte) {
	switch m := img.(type) {
	case *image.YCbCr: // JPEG
		return func(x0, y int, dst []byte) {
			for i, x := 0, x0; i < len(dst); i, x = i+3, x+1 {
				yi, ci := m.YOffset(x, y), m.COffset(x, y)
				r, g, b := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
				dst[i], dst[i+1], dst[i+2] = b, g, r
			}
		}
	case *image.RGBA: // PNG without transparency
		return func(x0, y int, dst []byte) {
			s := m.Pix[m.PixOffset(x0, y):]
			for i, j := 0, 0; i < len(dst); i, j = i+3, j+4 {
				dst[i], dst[i+1], dst[i+2] = s[j+2], s[j+1], s[j]
			}
		}
	case *image.NRGBA: // PNG with transparency: premultiplied, as RGBA() does
		return func(x0, y int, dst []byte) {
			s := m.Pix[m.PixOffset(x0, y):]
			for i, j := 0, 0; i < len(dst); i, j = i+3, j+4 {
				a := uint32(s[j+3])
				dst[i], dst[i+1], dst[i+2] = premul(s[j+2], a), premul(s[j+1], a), premul(s[j], a)
			}
		}
	case *image.Gray:
		return func(x0, y int, dst []byte) {
			s := m.Pix[m.PixOffset(x0, y):]
			for i, j := 0, 0; i < len(dst); i, j = i+3, j+1 {
				dst[i], dst[i+1], dst[i+2] = s[j], s[j], s[j]
			}
		}
	case *image.Paletted: // GIF, PNG with a palette
		var bgr [256][3]byte // a palette too short leaves black, where At would panic
		for k, c := range m.Palette[:min(len(m.Palette), 256)] {
			if c != nil {
				r, g, b, _ := c.RGBA()
				bgr[k] = [3]byte{byte(b >> 8), byte(g >> 8), byte(r >> 8)}
			}
		}
		return func(x0, y int, dst []byte) {
			s := m.Pix[m.PixOffset(x0, y):]
			for i, j := 0, 0; i < len(dst); i, j = i+3, j+1 {
				c := &bgr[s[j]]
				dst[i], dst[i+1], dst[i+2] = c[0], c[1], c[2]
			}
		}
	}
	return func(x0, y int, dst []byte) {
		for i, x := 0, x0; i < len(dst); i, x = i+3, x+1 {
			r, g, b, _ := img.At(x, y).RGBA()
			dst[i], dst[i+1], dst[i+2] = byte(b>>8), byte(g>>8), byte(r>>8)
		}
	}
}

// premul is the top byte of 8-bit color c premultiplied by alpha a, the way
// color.NRGBA's RGBA method does it.
func premul(c uint8, a uint32) byte {
	return byte((uint32(c) * 0x101 * a / 0xff) >> 8)
}
