//go:build windows

package host

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"

	"palmdesk/internal/win"
)

// Sharing with the phone (protocol 5):
//
//   - the clipboard: text the user copies on the PC goes to the phone
//     ("clip" to the phone), text copied on the phone comes to the PC
//     ("clip" from it). Only the user's copies travel. What an app on the
//     PC marked private (password managers) stays on the PC. A copy an app
//     on the phone marked private comes only when the user pastes from the
//     phone, marked so ("private": true), and goes on the clipboard here
//     with the marks that keep it out of Windows' clipboard history and
//     cloud clipboard. When the PC's clipboard takes something the phone
//     does not get (a picture, files, a private copy, text too big for the
//     control channel), the phone hears only that ("pcclip", no content),
//     and how long ago ("age", ms: it may have been while the app was
//     away): the PC no longer has the text the phone knows of, and the
//     phone's copies from before then are older than what it has; when it
//     was only emptied ("empty": true), nothing newer came. Text too big is
//     also said in a toast marked "clip": true, which a phone that does not
//     share its clipboard just now does not show. Phones from before pass
//     "pcclip" over, and show every toast. A "clip" to the phone says how
//     long ago its text was copied too ("age", ms, as of when the message
//     is made, right before it goes: see pcCopied), so that the phone can
//     tell which is newer, it or a copy of its own made meanwhile (say in
//     another app while this one was away); phones from before pass "age"
//     over, and a phone that gets none (a PC from before) takes the text
//     for copied as it came. A "clip" from the phone says so too (cores
//     from 19 on: "age", ms, as of when it went; none for text shared to
//     the phone, which goes on as it comes, as from phones before): a copy
//     made before the one the user made on the PC since, which the phone
//     had not heard of (the two crossed on the way), does not go over it,
//     and the phone hears of the PC's (see phoneCopied). Text from the
//     phone that could not go on the clipboard (it was busy) is tried
//     again when the phone pastes, for a while (unputKeep), and the phone
//     hears of it each time ("noclip", no content), which cores from 19 on
//     take for the PC not having their copy (it goes again), and now and
//     then in a toast; phones from before pass "noclip" over, and PCs from
//     before put the text on as it comes, and drop what could not go;
//   - pasting ("paste"): Ctrl+V, except a picture into a terminal, which
//     Claude Code (on Windows) takes with Alt+V; nothing, when text the
//     phone sent before could still not go on the clipboard (see
//     pasteFromPhone);
//   - files: the phone opens a "file" channel and sends a batch: for each
//     file a text message {"name","size"}, its bytes in binary messages, and
//     {"end":true}; then {"done":n}. They are saved in Downloads\掌控 and put
//     on the clipboard (see win.ShareFiles), and the phone hears where.

const (
	maxClipText = 1 << 20 // bytes of text shared either way
	maxFileSize = 1 << 30
	fileDirName = "掌控"
)

// clipKey stands for a text shared with the phone (its SHA-256: the text
// itself, a password maybe, is not kept); the zero clipKey for none.
type clipKey [sha256.Size]byte

func keyOf(text string) clipKey { return sha256.Sum256([]byte(text)) }

// clipMark is where the clipboard shared with the phone stood: clipLast and
// clipGen.
type clipMark struct {
	last clipKey
	gen  int
}

func (s *Session) clipMarkNow() clipMark {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clipMark{s.clipLast, s.clipGen}
}

// pcCopy is a change of the PC's clipboard as watchClipboard found it: what
// it brought (kind; text for win.ClipText), and when, as near as it can
// tell.
type pcCopy struct {
	kind win.ClipKind
	text string
	at   time.Time
}

// watchClipboard tells the phone what the user copies on the PC while the
// phone is connected (not what was there before), see pcCopied, and keeps
// account of whose copy the clipboard holds, and since when (see pcNewer).
// While the app is away the clipboard is not read, but when it changes is
// noted, as for a copy of the user's (what this program puts there itself
// is noted as it goes on, see clipTook): the phone hears how long ago, once
// the app is back. It looks every 400 ms, and at once when kicked
// (kickClip): the app came back ("vis"), or the phone is to hear of the
// PC's copy again (see keepPCCopy).
func (s *Session) watchClipboard() {
	start := s.clipMarkNow()
	seq := win.ClipboardSeq()
	s.clipStart(seq, start.gen)
	seen, seenAt := seq, time.Now() // the change counter as last read, and since when it is so
	var told uintptr                // the change the phone last heard of (none yet: 0)
	t := time.NewTicker(400 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		case <-s.clipKick:
		}
		// Taken before the look: what the phone sends that goes on the
		// clipboard after it is newer than what the look finds.
		was := s.clipMarkNow()
		cur := win.ClipboardSeq()
		if cur != seen {
			seen, seenAt = cur, time.Now()
		}
		s.clipOwnSeen(cur, was.gen)
		if s.isPaused() {
			s.clipNoted(seen, seenAt, was.gen)
			continue // told when the app is back in front ("vis"; why not before: see watchFocus)
		}
		look := lookFrom(seq, seen, told, s.takeClipAgain())
		now, text, kind := win.ClipboardLook(look)
		seq = now
		at := seenAt
		if now != seen {
			at = time.Now() // changed just now
		}
		if now != look {
			s.clipLooked(now, userCopy(kind), at, was.gen)
		}
		if s.pcCopied(pcCopy{kind: kind, text: text, at: at}, was) {
			told = now
		}
	}
}

// userCopy reports whether a change of kind that the clipboard watcher
// looked at is a copy the user made: not this program's own (ClipSame,
// with a change), nor the clipboard emptied, which is no copy newer than
// the phone's (see clipNewsFor).
func userCopy(kind win.ClipKind) bool {
	return kind != win.ClipSame && kind != win.ClipEmpty
}

// lookFrom is the change counter the clipboard watcher looks for a change
// from (win.ClipboardLook): the one it looked at last (seq); or 0, which no
// change is (ClipboardSeq says 0 only where it cannot tell), to look at what
// is there even when it did not change, when the phone is to hear of it
// again (again, see keepPCCopy), unless it heard of that very change (told;
// seen: the clipboard's change counter now).
func lookFrom(seq, seen, told uintptr, again bool) uintptr {
	if again && seen != told {
		return 0
	}
	return seq
}

// kickClip has the clipboard watcher look at once.
func (s *Session) kickClip() {
	select {
	case s.clipKick <- struct{}{}:
	default:
	}
}

// takeClipAgain reports whether the phone is to hear of the PC's copy
// again (see keepPCCopy), once.
func (s *Session) takeClipAgain() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	again := s.clipAgain
	s.clipAgain = false
	return again
}

// clipStart notes what the clipboard holds as the watcher starts, at change
// seq, read when clipGen was gen: what was there before the session, when
// it was copied not known, or the phone's copy or files (clipTook): no copy
// of the user's (clipUserAt zero). When those went on after gen, the change
// counter of that is taken at the watcher's next look (clipOwnSeen).
func (s *Session) clipStart(seq uintptr, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clipSeq, s.clipUserAt = seq, time.Time{}
	if s.clipGen == gen {
		s.clipOwnNew = false
	}
}

// clipOwnSeen takes cur, the clipboard's change counter as the watcher read
// it when clipGen was gen, for that of the phone's copy or files that went
// on before (clipTook noted them, without reading it): what the user copies
// after is a change since. Not when more went on since gen: the next look
// takes it. A copy the user made right after those, before the look, is
// taken for this program's own then; the look tells, when the app is in
// front (see clipLooked).
func (s *Session) clipOwnSeen(cur uintptr, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clipOwnNew && s.clipGen == gen {
		s.clipSeq, s.clipOwnNew = cur, false
	}
}

// clipNoted notes, while the app is away, that the clipboard is at change
// seq since at, found when clipGen was gen: when that is a change since
// what was accounted for, it is taken for a copy of the user's (it is not
// read meanwhile: see watchClipboard). What this program puts there itself
// clipTook accounts for, but for a paste's put-back, which is rare then
// (the phone types nothing while the app is away); nor is it known to be
// no emptying (a password manager clears its copy). The watcher's look as
// the app is back tells (see "vis"). A counter of 0 says nothing (see
// lookFrom).
func (s *Session) clipNoted(seq uintptr, at time.Time, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clipGen == gen && seq != s.clipSeq && seq != 0 {
		s.clipFoundLocked(seq, true, at)
	}
}

// clipLooked notes what the watcher found the clipboard holds at change
// seq, when clipGen was gen: a copy the user made at at (user), or what
// this program put there, or nothing (emptied).
func (s *Session) clipLooked(seq uintptr, user bool, at time.Time, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clipGen == gen {
		s.clipFoundLocked(seq, user, at)
	}
}

// clipFoundLocked accounts for the clipboard at change seq: a copy the user
// made at at (user), or what this program put there (or nothing, which is
// no copy newer than the phone's either). Not called when the phone's copy
// or files went on since the watcher found it (gen): clipTook has noted
// that; what went on before is in seq. A copy of the user's made after text
// from the phone that could not go on the clipboard (unput) is newer: that
// text is not tried again.
func (s *Session) clipFoundLocked(seq uintptr, user bool, at time.Time) {
	s.clipSeq, s.clipUserAt, s.clipOwnNew = seq, time.Time{}, false
	if !user {
		return
	}
	s.clipUserAt = at
	if s.unput != nil && at.After(s.unput.at) {
		s.unput = nil
	}
}

// clipNews is what the phone is to hear of a copy on the PC (see clipNewsFor).
type clipNews struct {
	clip  bool    // the text, in a "clip" message (clipMessage), which fits with any age
	other bool    // "pcclip": the PC's clipboard has what the phone does not get
	empty bool    // with other: what it has is nothing, no newer copy than the phone's
	toast string  // what the phone shows of that ("" for nothing)
	note  string  // for the log ("" for nothing)
	last  clipKey // clipLast once the phone heard
}

// clipAgeWidest is the "age" that takes the most room in a "clip" message:
// the message is made when it is about to go (see pcCopied), with an age
// not known before, which must not make it too big then.
const clipAgeWidest = math.MaxInt64

// clipNewsFor says what the phone is to hear of a copy of kind on the PC
// (text: its text), or tell false for nothing: the phone has the text
// already (last: clipLast). limit is the most bytes a message to the phone
// may take (ctrlLimit): the "clip" message takes no more with any age
// (clipAgeWidest). A text too big for it the phone hears of as of
// something it does not get, and is told why; the text is then taken for
// shared, so that copying it again does not tell it again.
func clipNewsFor(kind win.ClipKind, text string, last clipKey, limit int) (n clipNews, tell bool) {
	switch kind {
	case win.ClipSame:
		return n, false
	case win.ClipText:
		key := keyOf(text)
		if key == last {
			return n, false
		}
		if len(text) <= maxClipText && len(clipMessage(text, clipAgeWidest)) <= limit {
			return clipNews{clip: true, last: key}, true
		}
		kb := (len(text) + 1023) >> 10
		return clipNews{
			other: true,
			toast: tooBigToast(fmt.Sprintf("%d KB", kb)),
			note:  fmt.Sprintf("%d KB of text copied, too big for the phone (%d bytes in one message at most)", kb, limit),
			last:  key,
		}, true
	case win.ClipLong:
		return clipNews{
			other: true,
			toast: tooBigToast("超过 1 MB"),
			note:  "text of more than a million characters copied, too big for the phone",
		}, true
	case win.ClipEmpty:
		// Cleared (as password managers do): the text the phone knows of is
		// gone, but nothing came that is newer than the phone's copies.
		return clipNews{other: true, empty: true}, true
	}
	return clipNews{other: true}, true // no text, or a private copy
}

// tooBigToast is what the phone shows of text copied on the PC that does not
// go to it, of size.
func tooBigToast(size string) string {
	return "电脑上复制的文字太大（" + size + "），没有同步到手机"
}

// clipMessage is the "clip" message with text, copied age ms ago (see
// ageOf), without the escapes JSON has for <, > and & (six bytes each,
// which the phone does not need).
func clipMessage(text string, age int64) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(struct {
		T   string `json:"t"`
		S   string `json:"s"`
		Age int64  `json:"age"`
	}{"clip", text, age})
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// pcCopied tells the phone of c, a change of the PC's clipboard found when
// the shared clipboard stood at was (see clipNewsFor). It tells nothing
// once the clipboard here took a copy from the phone, or files it sent,
// after was: they are newer, and the phone knows of them ("clip" would
// even put the older text on its clipboard). A "clip" waits for room
// behind icons and thumbnails (sendBulkRaw), while other messages go, so
// that is looked at again when it is about to go, and the message is made
// only then: its "age" counts the wait, which would otherwise have the
// phone take the text for newer than its own copies made meanwhile.
// clipLast moves once the phone heard: a "clip" that did not go goes when
// the same text is copied again. It reports whether the phone heard.
func (s *Session) pcCopied(c pcCopy, was clipMark) bool {
	s.mu.Lock()
	pc := s.pc
	s.mu.Unlock()
	n, tell := clipNewsFor(c.kind, c.text, was.last, ctrlLimit(pc))
	if !tell {
		return false
	}
	still := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.clipGen == was.gen
	}
	var err error
	if n.clip {
		err = s.sendBulkRaw("clip", func() []byte {
			if !still() {
				return nil
			}
			return clipMessage(c.text, ageOf(c.at))
		})
	} else {
		if !still() {
			return false
		}
		if n.note != "" {
			s.log.Printf("clipboard: %s", n.note)
		}
		m := map[string]any{"t": "pcclip"}
		if n.empty {
			m["empty"] = true
		} else {
			m["age"] = ageOf(c.at)
		}
		if err = s.sendCtrl(m); err == nil && n.toast != "" {
			err = s.sendCtrl(map[string]any{"t": "toast", "s": n.toast, "clip": true})
		}
	}
	if err != nil {
		return false
	}
	s.clipHeard(n.last, was.gen)
	return true
}

// ageOf is how long ago at was, in milliseconds ("age" of "pcclip" and of
// "clip"); 0 for no time.
func ageOf(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return max(time.Since(at).Milliseconds(), 0)
}

// clipHeard moves clipLast to key, the phone having heard of a copy on the
// PC found when clipGen was gen; to none when the clipboard here took a
// copy from the phone (or files) since: which of the two the phone has now
// is not known.
func (s *Session) clipHeard(key clipKey, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clipGen == gen {
		s.clipLast = key
	} else {
		s.clipLast = clipKey{}
	}
}

// clipTook notes that the PC's clipboard took what the phone sent, just
// now: a copy of text (key), or files (the zero key: there is no text on it
// that the phone knows of, and text copied here next goes to it, whatever
// it is). The clipboard holds this program's own change then, no copy of
// the user's (see pcNewer), at a change counter the watcher takes as it
// next looks (clipOwnSeen); and text from the phone that could not go on
// before is older (unput).
func (s *Session) clipTook(key clipKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clipLast = key
	s.clipGen++
	s.clipUserAt, s.clipOwnNew = time.Time{}, true
	s.unput = nil
}

// clipHooks stand in for the PC's clipboard in tests, where the phone's
// copies come (phoneCopied, pasteFromPhone); nil: the real one.
type clipHooks struct {
	seq   func() uintptr                        // its change counter (win.ClipboardSeq)
	share func(text string, private bool) error // puts the phone's text on it (win.ShareClipboardText, …Private)
	paste func() error                          // presses the key that pastes (pasteKey)
}

func (s *Session) clipSeqNow() uintptr {
	if f := s.clipHooks.seq; f != nil {
		return f()
	}
	return win.ClipboardSeq()
}

func (s *Session) shareText(text string, private bool) error {
	if f := s.clipHooks.share; f != nil {
		return f(text, private)
	}
	if private {
		return win.ShareClipboardTextPrivate(text)
	}
	return win.ShareClipboardText(text)
}

func (s *Session) pressPaste() error {
	if f := s.clipHooks.paste; f != nil {
		return f()
	}
	return pasteKey()
}

// phoneCopy is text from the phone that could not go on the PC's clipboard
// (see phoneCopied).
type phoneCopy struct {
	text    string
	private bool
	at      time.Time // when it was copied on the phone, as near as the PC can tell (when it came, from a phone that does not say)
	tried   time.Time // when it last failed to go on, or a paste last tried it again (under mu)
}

// unputKeep is how long text from the phone that could not go on the
// clipboard is kept to be tried again (see pasteFromPhone), after it last
// failed to (or a paste began to try it): a timer drops it then
// (dropStaleUnput), whether or not the phone pastes or copies meanwhile,
// and so does the end of the session. Not long: the text of a copy, a
// password maybe, is not kept here otherwise (see clipKey). A phone from
// core 19 on heard each time that the PC does not have its copy ("noclip",
// see noClip), and sends it again when pasting; text shared to the phone,
// or sent by a phone from before, is not sent again: a paste after
// unputKeep pastes what the clipboard holds.
const unputKeep = time.Minute

// What the phone shows of text it sent that could not go on the PC's
// clipboard (unputToast), and when it still could not as the phone pasted,
// which then pasted nothing (unpastedToast). Short: a toast shows two lines
// at most from Android 12 on.
const (
	unputToast    = "电脑剪贴板正忙，手机发来的文字没放进去，点「粘贴」时会再试"
	unpastedToast = "电脑剪贴板仍忙，这次没有粘贴，请稍后再点「粘贴」"
)

// phoneCopied puts text copied on the phone (or shared to it) on the PC's
// clipboard ("clip"): marked so that it stays out of the clipboard history
// and the cloud clipboard when an app on the phone marked it private (see
// the top). age is how long before it went the phone copied it (ms; nil
// when the phone does not say): a copy older than the one the user made on
// the PC that the clipboard holds does not go over it (see keepPCCopy).
// Text that could not go on is kept for a paste to try again (copyNotPut).
func (s *Session) phoneCopied(text string, private bool, age *int64) {
	if len(text) > maxClipText {
		return
	}
	c := &phoneCopy{text: text, private: private, at: time.Now()}
	if age != nil {
		ms := min(max(*age, 0), math.MaxInt64/int64(time.Millisecond))
		c.at = c.at.Add(-time.Duration(ms) * time.Millisecond)
		if s.pcCopyNewer(c.at) {
			s.keepPCCopy(len(text), ms)
			return
		}
	}
	if err := s.putPhoneCopy(text, private); err != nil {
		s.log.Printf("clipboard: %v", err)
		s.copyNotPut(c)
	}
}

// putPhoneCopy puts text from the phone on the clipboard, private as the
// phone said. The phone has it then: when the user copies it on the PC, it
// does not go back (a private copy would arrive there unmarked), see
// clipTook.
func (s *Session) putPhoneCopy(text string, private bool) error {
	if err := s.shareText(text, private); err != nil {
		return err
	}
	s.clipTook(keyOf(text))
	return nil
}

// pcCopyNewer reports whether the PC's clipboard holds a copy the user made
// after at, as the clipboard watcher found (see pcNewer).
func (s *Session) pcCopyNewer(at time.Time) bool {
	cur := s.clipSeqNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	return pcNewer(cur, s.clipSeq, s.clipUserAt, at)
}

// pcNewer reports whether the clipboard, at change cur, holds a copy the
// user made after phoneAt, as the watcher accounted for the clipboard last:
// at change seq, a copy of the user's made at userAt (zero: what this
// program put there, what was there before the session, copied when is not
// known, or nothing). A change since (in the 400 ms between two looks) is
// not known to be the user's (it may be this program's own: a paste's
// put-back), nor is anything where the counter cannot be read (0, see
// lookFrom): the phone's copy goes on then, as one from a phone that does
// not say when it was made, and as all did before.
func pcNewer(cur, seq uintptr, userAt, phoneAt time.Time) bool {
	return cur != 0 && cur == seq && !userAt.IsZero() && userAt.After(phoneAt)
}

// keepPCCopy leaves the copy the user made on the PC on the clipboard,
// rather than the phone's older one (of n bytes, copied ageMs ago), which
// crossed it on the way: the phone pushed its copy before it heard of the
// PC's (it came back in front, say, while the PC's word of a copy made
// while it was away was on its way, or not sent yet). The phone takes the
// PC's for newer when it hears of it (onPcClip), so both end up with that.
// It heard, or is hearing, of the PC's copy already (the watcher told it):
// then nothing more is said; otherwise the watcher tells it at once, also
// when its text is the one the phone had last (clipLast): the phone takes
// the PC to have its own copy now. Text from the phone that could not go on
// the clipboard before (unput) is older still.
func (s *Session) keepPCCopy(n int, ageMs int64) {
	s.mu.Lock()
	s.clipLast = clipKey{}
	s.clipAgain = true
	s.unput = nil
	s.mu.Unlock()
	s.kickClip()
	s.log.Printf("clipboard: the phone's copy (%d bytes, made %v ago) not put on the clipboard: the user copied on the PC since, which the phone is to have", n, (time.Duration(ageMs) * time.Millisecond).Round(100*time.Millisecond))
}

// copyNotPut keeps text from the phone that could not go on the clipboard
// (c), for a paste to try again (pasteFromPhone): what the PC pasted would
// otherwise be older than what the phone means it to paste. The phone hears
// of it each time (noClip): a phone from core 19 on no longer takes the PC
// to have its copy, which goes again (when pasting, and on coming back),
// also once the PC has dropped it (unputKeep).
func (s *Session) copyNotPut(c *phoneCopy) {
	now := time.Now()
	s.mu.Lock()
	s.keepUnputLocked(c, now)
	say := toastDue(&s.unputSaid, now)
	s.mu.Unlock()
	s.noClip(unputToast, say)
}

// keepUnputLocked keeps c, text from the phone that failed to go on the
// clipboard at now (or that a paste is about to try again), to be tried
// again (unput) for unputKeep: then a timer drops it (dropStaleUnput),
// unless it was kept again meanwhile. Not once the session ended:
// CloseWith dropped what was kept then, and nothing is kept past it. Under
// mu.
func (s *Session) keepUnputLocked(c *phoneCopy, now time.Time) {
	if s.closed() {
		s.unput = nil
		return
	}
	c.tried, s.unput = now, c
	if s.unputTimer == nil {
		s.unputTimer = time.AfterFunc(unputKeep, s.dropStaleUnput)
	} else {
		s.unputTimer.Reset(unputKeep)
	}
}

// staleUnputLocked drops text from the phone that could not go on the
// clipboard (unput) when it was last kept (see keepUnputLocked) unputKeep
// or more before now, and says how long before (0: nothing dropped). Under
// mu.
func (s *Session) staleUnputLocked(now time.Time) time.Duration {
	c := s.unput
	if c == nil {
		return 0
	}
	ago := now.Sub(c.tried)
	if ago < unputKeep {
		return 0
	}
	s.unput = nil
	return ago
}

// dropStaleUnput drops text from the phone that could not go on the
// clipboard once it is stale (staleUnputLocked): the timer of
// keepUnputLocked calls it then. Text kept again since is kept:
// keepUnputLocked set the timer again.
func (s *Session) dropStaleUnput() {
	s.mu.Lock()
	old := s.staleUnputLocked(time.Now())
	s.mu.Unlock()
	if old > 0 {
		s.log.Printf("clipboard: the phone's copy that could not go on the clipboard %v ago is no longer kept: a paste pastes what the clipboard holds", old.Round(time.Second))
	}
}

// noClip tells the phone that text it sent could not go on the clipboard
// ({"t":"noclip"}), each time: a phone from core 19 on then no longer takes
// the PC to have its copy, which goes again (see clipNotTaken in
// SessionClip.kt); phones from before pass it over. A toast says so too
// (toast), when say: not more often than notPastedEvery (toastDue), as the
// phone would show a burst of them one after another for long after. Not
// marked "clip": text shared to the phone comes also while it does not
// share its clipboard.
func (s *Session) noClip(toast string, say bool) {
	s.sendCtrl(map[string]any{"t": "noclip"})
	if say {
		s.sendCtrl(map[string]any{"t": "toast", "s": toast})
	}
}

// pasteFromPhone pastes what is on the clipboard into the window in front
// ("paste"), once what the phone sent before is on it: text that could not
// go on then (unput) is tried again first. When it still cannot, nothing is
// pasted (what the clipboard holds is older than what the phone means to
// paste), and the phone hears so (noClip); unless something newer went on
// the clipboard while it was tried (files from the phone, a copy the user
// made on the PC since it was sent): that is pasted. It may run on two
// input workers at once (see inputGiveUp).
//
// The try may wait for the clipboard (see win.ShareClipboardText): a copy
// the user makes on the PC while it waits, after the paste was asked for,
// is then replaced by the phone's text, which is pasted, as asked.
//
// Nothing is pasted once the session ended: text from the phone that could
// not go on the clipboard was dropped with it (CloseWith), and what the
// clipboard holds may be older.
func (s *Session) pasteFromPhone() {
	c, old := s.unputFor(time.Now())
	if old > 0 {
		s.log.Printf("paste: the phone's copy that could not go on the clipboard %v ago is not tried again: what the clipboard holds is pasted", old.Round(time.Second))
	}
	if c != nil {
		if err := s.shareText(c.text, c.private); err == nil {
			s.clipTook(keyOf(c.text))
			s.log.Printf("paste: the phone's copy went on the clipboard when tried again")
		} else if s.stillUnput(c) {
			s.log.Printf("paste: the phone's copy could not go on the clipboard (%v): not pasted", err)
			return
		}
	}
	if s.closed() {
		return
	}
	if err := s.pressPaste(); err != nil {
		s.log.Printf("paste: %v", err)
	}
}

// stillUnput notes that c, text from the phone tried again as it pastes,
// failed to go on the clipboard once more, and reports whether it is still
// what the phone means to paste: then it is kept again, the phone hears so
// (noClip), and nothing is pasted. Not when something newer went on the
// clipboard while c was tried (see pasteFromPhone), or the session ended.
func (s *Session) stillUnput(c *phoneCopy) bool {
	now := time.Now()
	s.mu.Lock()
	still := s.unput == c
	say := false
	if still {
		s.keepUnputLocked(c, now)
		say = toastDue(&s.unpastedSaid, now)
	}
	s.mu.Unlock()
	if still {
		s.noClip(unpastedToast, say)
	}
	return still
}

// unputFor is the text from the phone to try again before a paste at now
// (nil for none), kept for unputKeep from now (keepUnputLocked): the try
// may wait for the clipboard for seconds (see win.ShareClipboardText), and
// were the timer to drop it meanwhile, a try that failed would have what
// the clipboard holds pasted. Text that is stale already (staleUnputLocked;
// its timer not run yet) is dropped instead: old says how long before now
// it was last kept (0 for none).
func (s *Session) unputFor(now time.Time) (c *phoneCopy, old time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old = s.staleUnputLocked(now); old > 0 || s.unput == nil {
		return nil, old
	}
	s.keepUnputLocked(s.unput, now)
	return s.unput, 0 // none once the session ended
}

// toastDue reports whether the phone may hear again at now what it last
// heard at *last (zero: never): notPastedEvery after; if so, *last is now.
func toastDue(last *time.Time, now time.Time) bool {
	if !last.IsZero() && now.Sub(*last) < notPastedEvery {
		return false
	}
	*last = now
	return true
}

// pasteKey pastes what is on the clipboard into the window in front.
func pasteKey() error {
	if win.ClipboardHasPicture() && win.ForegroundIsTerminal() {
		return win.PressKey("v", "alt")
	}
	return win.PressKey("v", "ctrl")
}

// cleanName makes a file name from the phone safe to use in one folder, and
// to show (in Explorer, and in the log when saving it fails).
func cleanName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = strings.Map(func(r rune) rune {
		if oddRune(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, n)
	n = strings.Trim(n, " .")
	if r := []rune(n); len(r) > 120 {
		// What follows the last dot is kept when it looks like an extension
		// ("Dr. Smith …" has none, and may be longer than all that is kept).
		ext := filepath.Ext(n)
		if utf8.RuneCountInString(ext) > 16 {
			ext = ""
		}
		// Windows takes no name that ends in a space or a dot.
		n = strings.TrimRight(string(r[:120-utf8.RuneCountInString(ext)]), " .") + ext
	}
	if n == "" || n == "_" {
		n = "文件"
	}
	return n
}

// freePath returns dir\name, or "name (2).ext" and so on if that is taken.
func freePath(dir, name string) string {
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if _, err := os.Stat(p + ".part"); os.IsNotExist(err) {
				return p
			}
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
	}
}

// fileChannel receives the files the phone sends on dc.
func (s *Session) fileChannel(dc *webrtc.DataChannel) {
	dir := filepath.Join(win.DownloadsDir(), fileDirName)
	var (
		f       *os.File
		w       *bufio.Writer
		path    string
		got     int64
		want    int64
		batch   []string
		picture string
		failed  string
	)
	var mu sync.Mutex
	drop := func() {
		if f != nil {
			f.Close()
			os.Remove(path + ".part")
			f, w = nil, nil
		}
	}
	dc.OnClose(func() {
		mu.Lock()
		drop()
		mu.Unlock()
	})
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		mu.Lock()
		defer mu.Unlock()
		done := false // m is the batch's end, which the phone waits to hear of
		defer func() {
			// pion calls this on a goroutine of its own, with no recover:
			// a panic here would end the whole host. The batch fails instead.
			r := recover()
			if r == nil {
				return
			}
			s.log.Printf("files: panic: %v\n%s", r, debug.Stack())
			drop()
			if !done {
				failed = "电脑端出错" // the phone hears it at the batch's end
				return
			}
			// The files saved are in the folder, maybe not on the clipboard.
			// The phone hears so, and the next batch starts afresh (without a
			// picture of this one's, which may be what panicked).
			reply := map[string]any{"t": "files", "n": len(batch), "dir": dir, "noclip": true, "err": "电脑端出错"}
			batch, picture, failed = nil, "", ""
			defer func() { _ = recover() }() // a second panic would end the host all the same
			s.sendCtrl(reply)
		}()
		if !m.IsString {
			if w == nil {
				return
			}
			got += int64(len(m.Data))
			if got > want+1<<20 || got > maxFileSize {
				failed = "文件比说的大"
				drop()
				return
			}
			if _, err := w.Write(m.Data); err != nil {
				failed = err.Error()
				drop()
			}
			return
		}
		var h struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
			End  bool   `json:"end"`
			Done int    `json:"done"`
		}
		if json.Unmarshal(m.Data, &h) != nil {
			return
		}
		switch {
		case h.Name != "":
			drop()
			if h.Size > maxFileSize {
				failed = "文件太大（最多 1 GB）"
				return
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				failed = err.Error()
				return
			}
			path = freePath(dir, cleanName(h.Name))
			nf, err := os.Create(path + ".part")
			if err != nil {
				failed = err.Error()
				return
			}
			f, w, got, want = nf, bufio.NewWriterSize(nf, 1<<20), 0, h.Size
			if want <= 0 {
				want = maxFileSize // the phone did not know the size
			}
		case h.End:
			if f == nil {
				return
			}
			err := w.Flush()
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			f, w = nil, nil
			if err == nil {
				err = os.Rename(path+".part", path)
			}
			if err != nil {
				failed = err.Error()
				os.Remove(path + ".part")
				return
			}
			batch = append(batch, path)
			if win.IsPicture(path) {
				picture = path
			}
		case h.Done > 0:
			done = true
			// "pic" only when the picture went on the clipboard as one: one
			// too big to decode goes on as a file, and the phone says so.
			reply := map[string]any{"t": "files", "n": len(batch), "dir": dir, "pic": false}
			if len(batch) > 0 {
				pictured, err := win.ShareFilesPictured(batch, picture)
				if err != nil {
					s.log.Printf("files: clipboard: %v", err)
					reply["noclip"] = true
				} else {
					s.clipTook(clipKey{}) // before the reply: see pcCopied
				}
				reply["pic"] = pictured && err == nil
			}
			if failed != "" {
				reply["err"] = failed
			}
			s.log.Printf("files: %d of %d saved in %s%s", len(batch), h.Done, dir, map[bool]string{true: ", failed: " + failed}[failed != ""])
			s.sendCtrl(reply)
			batch, picture, failed = nil, "", ""
		}
	})
}
