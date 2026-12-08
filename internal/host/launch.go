//go:build windows

package host

import (
	"encoding/binary"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"palmdesk/internal/win"
)

// Which window an app the phone launches has: see Session.launch.
const (
	launchFor   = 15 * time.Second       // how long its window is looked for
	launchEvery = 200 * time.Millisecond // how often
	launchGrace = time.Second            // a new window not of its program waits this long for one that is
	launchLater = 4 * time.Second        // from then on, a window that came to the front is taken whoever's
	launchShape = 300 * time.Millisecond // a new window's time to finish being made before it is moved
)

// launchSeen is what launch sees of the windows a while after the launch.
type launchSeen struct {
	wins    []win.Window         // the windows win.TopWindows lists, frontmost first
	fg      uint64               // the foreground window
	elapsed time.Duration        // since the launch
	onPhone func(id uint64) bool // whether a window is on the phone's screen (nil: none is)
}

// launchPick picks the window of an app just launched to bring onto the
// phone's screen, if one is there yet: id, and whether it is a new one
// (which is given a moment to finish being made; with one brought over,
// launch is done). before is the windows there were before the launch, fg0
// the window then in front, prog the program it opens (launchProgram; ""
// when not known). In order:
//
//  1. a new window of the program's;
//  2. a window that came to the front since: the program's (an app that
//     was open already, which most single-instance apps only bring to the
//     front: its window was there before), or whichever, with the program
//     not known;
//  3. another new window: at once with the program not known, else after
//     launchGrace (a launcher may start another program); the one in front
//     first;
//  4. from launchLater on, a window that came to the front since, whoever's.
//
// A window that was there before is taken only when it came to the front
// since the launch: one in front before that still is did not come there
// for it, and one whose program Windows kept from the front (its taskbar
// button flashes instead) cannot be told from another instance's of the
// program, whose own new window is yet to come. Nor is it taken when it is
// on the phone's screen: it needs no moving, nor maximizing, and the user
// likely brought it to the front there, waiting. Once one that was there
// before has been brought over (newOnly), only a new window will do, the
// program's when it is known: the one brought over may have been another
// program's, come to the front while the app took its time.
func launchPick(seen launchSeen, before map[uint64]bool, fg0 uint64, prog string, newOnly bool) (id uint64, isNew bool) {
	ofProg := func(w win.Window) bool { return prog != "" && exeKey(w.Exe) == prog }
	for _, w := range seen.wins {
		if !before[w.ID] && ofProg(w) {
			return w.ID, true
		}
	}
	if newOnly && prog != "" {
		return 0, false
	}
	var front *win.Window // the foreground window, when it came there since the launch and may be taken
	for i := range seen.wins {
		w := &seen.wins[i]
		if w.ID != seen.fg || w.ID == fg0 {
			continue
		}
		if before[w.ID] && (newOnly || seen.onPhone != nil && seen.onPhone(w.ID)) {
			continue
		}
		front = w
	}
	if front != nil && (prog == "" || ofProg(*front)) {
		return front.ID, !before[front.ID]
	}
	if prog == "" || seen.elapsed >= launchGrace {
		if front != nil && !before[front.ID] {
			return front.ID, true
		}
		for _, w := range seen.wins {
			if !before[w.ID] {
				return w.ID, true
			}
		}
	}
	if seen.elapsed >= launchLater && front != nil {
		return front.ID, !before[front.ID]
	}
	return 0, false
}

// launchProgram is the program that launching path opens, named as
// windows are by their program (exeKey), when that can be told here
// without asking the shell: a program's path, a shortcut to one (as the
// shortcut says), an app of Start's list named by its program's path. ""
// when not: a document, a web link, an app of Start's list known by an app
// ID of its own (most packaged apps, and some desktop ones).
func launchProgram(path string) string {
	p := path
	const apps = `shell:appsfolder\`
	switch {
	case len(p) > len(apps) && strings.EqualFold(p[:len(apps)], apps):
		p = p[len(apps):] // C:\…\x.exe, {a known folder's ID}\…\x.exe, or an app ID
	case strings.HasSuffix(strings.ToLower(p), ".lnk"):
		p = lnkTarget(readSmall(p, 1<<20))
	}
	name := p[strings.LastIndexAny(p, `\/`)+1:]
	if len(name) <= 4 || !strings.EqualFold(name[len(name)-4:], ".exe") {
		return ""
	}
	return exeKey(name)
}

// exeKey is a program's file name ("WINWORD.EXE"; win.Window.Exe has it
// without ".exe", in the case it has on disk) as programs are matched: in
// lower case, without ".exe".
func exeKey(name string) string {
	return strings.TrimSuffix(strings.ToLower(name), ".exe")
}

// readSmall reads a file of at most limit bytes (nil when it is longer, or
// cannot be read).
func readSmall(path string, limit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil
	}
	return b
}

// lnkTarget is the path a shortcut opens (b: the .lnk file, as MS-SHLLINK
// lays it out), as the shortcut says it: its link info's local path, else
// the path of its environment variables block (with them unexpanded), else
// its relative path; "" when it says none (a shortcut to an item of the
// shell, an installer's advertised shortcut) or is no shortcut.
func lnkTarget(b []byte) string {
	le := binary.LittleEndian
	const (
		headerSize = 0x4C
		idList     = 1 << 0
		linkInfo   = 1 << 1
		isUnicode  = 1 << 7
		envBlock   = 0xA0000001
	)
	if len(b) < headerSize || le.Uint32(b) != headerSize {
		return ""
	}
	flags := le.Uint32(b[0x14:])
	off := headerSize
	if flags&idList != 0 {
		if off+2 > len(b) {
			return ""
		}
		off += 2 + int(le.Uint16(b[off:]))
	}
	if flags&linkInfo != 0 {
		if off+4 > len(b) {
			return ""
		}
		size := int(le.Uint32(b[off:]))
		if size < 0x1C || size > len(b)-off {
			return ""
		}
		if p := linkInfoPath(b[off : off+size]); p != "" {
			return p
		}
		off += size
	}
	// The strings, each there when its flag says: name, relative path,
	// working folder, arguments, icon.
	rel := ""
	for i := uint(2); i <= 6; i++ {
		if flags&(1<<i) == 0 {
			continue
		}
		if off+2 > len(b) {
			return rel
		}
		n := int(le.Uint16(b[off:]))
		off += 2
		if flags&isUnicode != 0 {
			n *= 2
		}
		if n > len(b)-off {
			return rel
		}
		if i == 3 {
			if flags&isUnicode != 0 {
				rel = utf16String(b[off : off+n])
			} else {
				rel = ansiString(b[off : off+n])
			}
		}
		off += n
	}
	// The extra blocks, to one of less than 4 bytes.
	for off+8 <= len(b) {
		size := int(le.Uint32(b[off:]))
		if size < 8 || size > len(b)-off {
			break
		}
		if le.Uint32(b[off+4:]) == envBlock && size >= 8+260+520 {
			blk := b[off+8 : off+size]
			if p := utf16String(blk[260 : 260+520]); p != "" {
				return p
			}
			if p := ansiString(blk[:260]); p != "" {
				return p
			}
		}
		off += size
	}
	return rel
}

// linkInfoPath is the local path in a shortcut's link info (li: all of
// it): its base path and the suffix after it, in UTF-16 where it has them.
func linkInfoPath(li []byte) string {
	le := binary.LittleEndian
	const volumeAndLocalPath = 1
	if le.Uint32(li[8:])&volumeAndLocalPath == 0 {
		return ""
	}
	if hs := le.Uint32(li[4:]); hs >= 0x24 && len(li) >= 0x24 {
		if base := utf16String(from(li, le.Uint32(li[0x1C:]))); base != "" {
			return base + utf16String(from(li, le.Uint32(li[0x20:])))
		}
	}
	base := ansiString(from(li, le.Uint32(li[0x10:])))
	if base == "" {
		return ""
	}
	return base + ansiString(from(li, le.Uint32(li[0x18:])))
}

// from is b from offset off on (nothing when that is out of it).
func from(b []byte, off uint32) []byte {
	if off == 0 || uint64(off) >= uint64(len(b)) {
		return nil
	}
	return b[off:]
}

// utf16String is the UTF-16 (little-endian) string b holds, up to a NUL.
func utf16String(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := binary.LittleEndian.Uint16(b[i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

// ansiString is the string b holds up to a NUL, in Windows' ANSI code
// page, as a shortcut keeps paths that need no UTF-16.
func ansiString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			b = b[:i]
			break
		}
	}
	ascii := true
	for _, c := range b {
		if c >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii || len(b) == 0 {
		return string(b)
	}
	const cpACP = 0
	u := make([]uint16, len(b))
	n, err := windows.MultiByteToWideChar(cpACP, 0, &b[0], int32(len(b)), &u[0], int32(len(u)))
	if err != nil || n <= 0 {
		return ""
	}
	return string(utf16.Decode(u[:n]))
}
