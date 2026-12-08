//go:build windows

package host

import (
	"encoding/binary"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"palmdesk/internal/win"
)

func TestLaunchPick(t *testing.T) {
	// Before the launch: Explorer (1, in front) and an editor (2) were open.
	before := map[uint64]bool{1: true, 2: true}
	const fg0 = 1
	explorer := win.Window{ID: 1, Exe: "explorer"}
	editor := win.Window{ID: 2, Exe: "Code"}
	ms := time.Millisecond
	for _, c := range []struct {
		name  string
		wins  []win.Window
		fg    uint64
		after time.Duration
		prog  string
		id    uint64
		isNew bool
	}{
		{"nothing yet", []win.Window{explorer, editor}, 1, 200 * ms, "notepad", 0, false},
		{"a new window of its own", []win.Window{{ID: 3, Exe: "Notepad"}, explorer, editor}, 1, 200 * ms, "notepad", 3, true},
		{"its own new window before another new one in front", []win.Window{{ID: 4, Exe: "updater"}, {ID: 3, Exe: "Notepad"}, explorer}, 4, 2 * time.Second, "notepad", 3, true},
		// An app that was open already only comes to the front: at once,
		// not after 15 s.
		{"open already, brought to the front", []win.Window{editor, explorer}, 2, 200 * ms, "code", 2, false},
		{"open already, the program not known", []win.Window{editor, explorer}, 2, 200 * ms, "", 2, false},
		// A launcher starting another program: its window, after a moment.
		{"another program's new window, at first", []win.Window{{ID: 5, Exe: "game"}, explorer}, 1, 400 * ms, "launcher", 0, false},
		{"another program's new window, later", []win.Window{{ID: 5, Exe: "game"}, explorer}, 1, launchGrace, "launcher", 5, true},
		{"a new window, the program not known", []win.Window{{ID: 5, Exe: "ApplicationFrameHost"}, explorer}, 1, 200 * ms, "", 5, true},
		{"the new window in front first", []win.Window{{ID: 6, Exe: "a"}, {ID: 7, Exe: "b"}, explorer}, 7, 200 * ms, "", 7, true},
		// Another window came to the front (the user's, or the app's own
		// under another program's name): only after a while.
		{"another window in front, at first", []win.Window{editor, explorer}, 2, 2 * time.Second, "notepad", 0, false},
		{"another window in front, later", []win.Window{editor, explorer}, 2, launchLater, "notepad", 2, false},
		// Nothing changed: the window in front is not moved for it, nor its
		// program's own when Windows kept it from the front (it may be
		// another instance's, the new one's window still to come).
		{"nothing changed", []win.Window{explorer, editor}, 1, 14 * time.Second, "notepad", 0, false},
		{"nothing changed, the program not known", []win.Window{explorer, editor}, 1, 14 * time.Second, "", 0, false},
		{"its window kept from the front, at first", []win.Window{explorer, editor}, 1, 2 * time.Second, "code", 0, false},
		{"its window kept from the front, later", []win.Window{explorer, editor}, 1, 14 * time.Second, "code", 0, false},
		// The foreground is no listed window (the desktop, the taskbar).
		{"the desktop in front", []win.Window{explorer, editor}, 99, launchLater, "notepad", 0, false},
	} {
		id, isNew := launchPick(launchSeen{wins: c.wins, fg: c.fg, elapsed: c.after}, before, fg0, c.prog, false)
		if id != c.id || isNew != c.isNew {
			t.Errorf("%s: picked %d (new %v), want %d (new %v)", c.name, id, isNew, c.id, c.isNew)
		}
	}
	// Its window was in front before the launch already: the front did not
	// change, and the window is not moved (another instance of the program
	// may be on its way).
	seen := launchSeen{wins: []win.Window{editor, explorer}, fg: 2}
	for _, after := range []time.Duration{2 * time.Second, launchLater, 14 * time.Second} {
		seen.elapsed = after
		if id, _ := launchPick(seen, before, 2, "code", false); id != 0 {
			t.Errorf("its window in front already, after %v: picked %d", after, id)
		}
	}
}

// A window that was there before and is on the phone's screen already is
// not taken when it comes to the front: the user brought it there, likely,
// waiting for a slow app; nor would it need moving. A new one is taken all
// the same.
func TestLaunchPickLeavesThePhonesScreenAlone(t *testing.T) {
	before := map[uint64]bool{1: true, 2: true}
	const fg0 = 1
	explorer := win.Window{ID: 1, Exe: "explorer"}
	editor := win.Window{ID: 2, Exe: "Code"}
	onPhone := func(ids ...uint64) func(uint64) bool {
		return func(id uint64) bool {
			for _, x := range ids {
				if x == id {
					return true
				}
			}
			return false
		}
	}
	for _, c := range []struct {
		name  string
		wins  []win.Window
		fg    uint64
		after time.Duration
		prog  string
		id    uint64
		isNew bool
	}{
		{"the program not known", []win.Window{editor, explorer}, 2, 200 * time.Millisecond, "", 0, false},
		{"the program not known, later", []win.Window{editor, explorer}, 2, 14 * time.Second, "", 0, false},
		{"another's, later", []win.Window{editor, explorer}, 2, launchLater, "notepad", 0, false},
		{"the program's own, there already", []win.Window{editor, explorer}, 2, 200 * time.Millisecond, "code", 0, false},
		{"then the app's new window", []win.Window{{ID: 5, Exe: "App"}, editor, explorer}, 2, 3 * time.Second, "", 5, true},
		{"a new window there", []win.Window{{ID: 3, Exe: "Notepad"}, editor, explorer}, 3, 200 * time.Millisecond, "notepad", 3, true},
		{"a new window there, the program not known", []win.Window{{ID: 3, Exe: "App"}, editor, explorer}, 3, 200 * time.Millisecond, "", 3, true},
	} {
		seen := launchSeen{wins: c.wins, fg: c.fg, elapsed: c.after, onPhone: onPhone(2, 3, 5)}
		id, isNew := launchPick(seen, before, fg0, c.prog, false)
		if id != c.id || isNew != c.isNew {
			t.Errorf("%s: picked %d (new %v), want %d (new %v)", c.name, id, isNew, c.id, c.isNew)
		}
	}
	// Elsewhere, the same window is taken.
	seen := launchSeen{wins: []win.Window{editor, explorer}, fg: 2, elapsed: 200 * time.Millisecond, onPhone: onPhone(1)}
	if id, isNew := launchPick(seen, before, fg0, "", false); id != 2 || isNew {
		t.Errorf("off the phone's screen: picked %d (new %v), want 2", id, isNew)
	}
}

// Once a window that was there before has been brought over, only a new
// one will do: the program's, when it is known.
func TestLaunchPickAfterOneWasBroughtOver(t *testing.T) {
	before := map[uint64]bool{1: true, 2: true, 4: true}
	const fg0 = 1
	explorer := win.Window{ID: 1, Exe: "explorer"}
	editor := win.Window{ID: 2, Exe: "Code"}
	mail := win.Window{ID: 4, Exe: "mail"}
	for _, c := range []struct {
		name  string
		wins  []win.Window
		fg    uint64
		after time.Duration
		prog  string
		id    uint64
		isNew bool
	}{
		// The program not known: the window that came to the front was
		// brought over; the app's own new window comes later.
		{"the one brought over, still in front", []win.Window{editor, explorer}, 2, time.Second, "", 0, false},
		{"another came to the front", []win.Window{mail, editor, explorer}, 4, 2 * time.Second, "", 0, false},
		{"then a new window", []win.Window{{ID: 5, Exe: "App"}, editor, explorer}, 2, 3 * time.Second, "", 5, true},
		{"then a new window in front", []win.Window{{ID: 6, Exe: "a"}, {ID: 7, Exe: "b"}, editor}, 7, 3 * time.Second, "", 7, true},
		// The program known: its new window only.
		{"its new window", []win.Window{{ID: 3, Exe: "Notepad"}, editor, explorer}, 2, 5 * time.Second, "notepad", 3, true},
		{"another program's new window", []win.Window{{ID: 5, Exe: "game"}, editor, explorer}, 2, 5 * time.Second, "notepad", 0, false},
		{"another program's new window in front", []win.Window{{ID: 5, Exe: "game"}, editor, explorer}, 5, 5 * time.Second, "notepad", 0, false},
		{"another came to the front, later", []win.Window{mail, editor, explorer}, 4, 14 * time.Second, "notepad", 0, false},
	} {
		id, isNew := launchPick(launchSeen{wins: c.wins, fg: c.fg, elapsed: c.after}, before, fg0, c.prog, true)
		if id != c.id || isNew != c.isNew {
			t.Errorf("%s: picked %d (new %v), want %d (new %v)", c.name, id, isNew, c.id, c.isNew)
		}
	}
}

func TestLaunchProgram(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "Tool.LNK")
	if err := os.WriteFile(tool, lnkParts{linkInfo: linkInfoOf(`D:\Tools\Run.EXE`, "")}.bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "Notes.lnk")
	if err := os.WriteFile(notes, lnkParts{unicode: true, extra: envBlockOf("", `%AppRoot%\notes.txt`)}.bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		`D:\Apps\App\App.EXE`: "app",
		`x.exe`:               "x",
		`.exe`:                "",
		`shell:AppsFolder\{00000000-0000-0000-0000-000000000001}\Vendor\Tool.exe`: "tool", // under a known folder, by its ID
		`SHELL:APPSFOLDER\D:\Games\Game.exe`:                                      "game",
		`shell:AppsFolder\Vendor.Calculator_abc123!App`:                           "", // an app ID
		`shell:AppsFolder\Chrome`:                                                 "",
		`shell:AppsFolder\`:                                                       "",
		`D:\Docs\report.docx`:                                                     "",
		`https://example.com/`:                                                    "",
		`D:\Links\Site.url`:                                                       "",
		tool:                                                                      "run",
		notes:                                                                     "",
		filepath.Join(dir, "missing.lnk"):                                         "",
		"":                                                                        "",
	} {
		if got := launchProgram(path); got != want {
			t.Errorf("launchProgram(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestExeKey(t *testing.T) {
	for in, want := range map[string]string{"WINWORD.EXE": "winword", "Code": "code", "a.exe.exe": "a.exe", "": ""} {
		if got := exeKey(in); got != want {
			t.Errorf("exeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadSmall(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := string(readSmall(p, 10)); got != "0123456789" {
		t.Errorf("readSmall at its size: %q", got)
	}
	if got := readSmall(p, 9); got != nil {
		t.Errorf("readSmall of a file too long: %q", got)
	}
	if got := readSmall(p+"x", 10); got != nil {
		t.Errorf("readSmall of no file: %q", got)
	}
}

// lnkParts lays out a shell link (MS-SHLLINK) for the tests.
type lnkParts struct {
	unicode  bool
	idList   []byte         // an item ID list (with its terminator), when there is one
	linkInfo []byte         // a whole LinkInfo, when there is one
	strs     map[int]string // the strings by their flag's bit: 2 name, 3 relative path, 4 working folder, 5 arguments, 6 icon
	extra    []byte         // extra data blocks, without the terminal block
}

func (p lnkParts) bytes() []byte {
	le := binary.LittleEndian
	var flags uint32
	if p.idList != nil {
		flags |= 1
	}
	if p.linkInfo != nil {
		flags |= 2
	}
	if p.unicode {
		flags |= 0x80
	}
	for bit := range p.strs {
		flags |= 1 << bit
	}
	b := make([]byte, 0x4C)
	le.PutUint32(b, 0x4C)
	le.PutUint32(b[0x14:], flags)
	if p.idList != nil {
		b = le.AppendUint16(b, uint16(len(p.idList)))
		b = append(b, p.idList...)
	}
	b = append(b, p.linkInfo...)
	for bit := 2; bit <= 6; bit++ {
		s, ok := p.strs[bit]
		if !ok {
			continue
		}
		if p.unicode {
			u := utf16.Encode([]rune(s))
			b = le.AppendUint16(b, uint16(len(u)))
			for _, c := range u {
				b = le.AppendUint16(b, c)
			}
		} else {
			b = le.AppendUint16(b, uint16(len(s)))
			b = append(b, s...)
		}
	}
	b = append(b, p.extra...)
	return append(b, 0, 0, 0, 0)
}

// linkInfoOf lays out a LinkInfo with a local base path (ANSI; and in
// UTF-16 too when unicode is not "") and an empty suffix.
func linkInfoOf(ansi, unicode string) []byte {
	le := binary.LittleEndian
	hs := 0x1C
	if unicode != "" {
		hs = 0x24
	}
	b := make([]byte, hs)
	b = append(b, 0x11, 0, 0, 0, 3, 0, 0, 0, 0x78, 0x56, 0x34, 0x12, 0x10, 0, 0, 0, 0) // a volume ID: a fixed drive without a label
	base := len(b)
	b = append(append(b, ansi...), 0)
	suffix := len(b)
	b = append(b, 0)
	var ubase, usuffix int
	if unicode != "" {
		ubase = len(b)
		for _, c := range utf16.Encode([]rune(unicode)) {
			b = le.AppendUint16(b, c)
		}
		b = append(b, 0, 0)
		usuffix = len(b)
		b = append(b, 0, 0)
	}
	le.PutUint32(b[0:], uint32(len(b)))
	le.PutUint32(b[4:], uint32(hs))
	le.PutUint32(b[8:], 1) // a volume ID and a local base path
	le.PutUint32(b[0x0C:], uint32(hs))
	le.PutUint32(b[0x10:], uint32(base))
	le.PutUint32(b[0x18:], uint32(suffix))
	if unicode != "" {
		le.PutUint32(b[0x1C:], uint32(ubase))
		le.PutUint32(b[0x20:], uint32(usuffix))
	}
	return b
}

// envBlockOf lays out an environment variables data block, after another
// extra block.
func envBlockOf(ansi, unicode string) []byte {
	le := binary.LittleEndian
	b := make([]byte, 0x1C+0x314)
	le.PutUint32(b, 0x1C)
	le.PutUint32(b[4:], 0xA000000B) // a known folder block, skipped
	e := b[0x1C:]
	le.PutUint32(e, 0x314)
	le.PutUint32(e[4:], 0xA0000001)
	copy(e[8:8+260], ansi)
	for i, c := range utf16.Encode([]rune(unicode)) {
		le.PutUint16(e[8+260+2*i:], c)
	}
	return b
}

// testIDList stands for an item ID list, which lnkTarget skips: one item
// of 6 bytes, and the terminator.
var testIDList = []byte{6, 0, 1, 2, 3, 4, 0, 0}

func lnkCases() map[string]struct {
	b    []byte
	want string
} {
	type c = struct {
		b    []byte
		want string
	}
	return map[string]c{
		"link info, ANSI":                  {lnkParts{idList: testIDList, linkInfo: linkInfoOf(`C:\Tools\Run.exe`, ""), strs: map[int]string{3: `..\Tools\Run.exe`, 4: `C:\Tools`}}.bytes(), `C:\Tools\Run.exe`},
		"link info, UTF-16":                {lnkParts{unicode: true, idList: testIDList, linkInfo: linkInfoOf(`C:\Programme\W?rter.exe`, `C:\Programme\Wörter.exe`), strs: map[int]string{2: "Wörter", 3: `..\Programme\Wörter.exe`}}.bytes(), `C:\Programme\Wörter.exe`},
		"environment variables":            {lnkParts{unicode: true, idList: testIDList, strs: map[int]string{4: `%AppRoot%\App`}, extra: envBlockOf(`%AppRoot%\App\app.exe`, `%AppRoot%\App\app.exe`)}.bytes(), `%AppRoot%\App\app.exe`},
		"environment variables, ANSI only": {lnkParts{extra: envBlockOf(`%ToolDir%\pad.exe`, "")}.bytes(), `%ToolDir%\pad.exe`},
		"relative path, UTF-16":            {lnkParts{unicode: true, strs: map[int]string{2: "a tool", 3: `..\..\Tools\rel.exe`, 5: "/x", 6: `%AppRoot%\icons.res`}}.bytes(), `..\..\Tools\rel.exe`},
		"relative path, ANSI":              {lnkParts{strs: map[int]string{3: `..\bin\a.exe`, 5: "-q"}}.bytes(), `..\bin\a.exe`},
		"a shell item only":                {lnkParts{idList: testIDList, strs: map[int]string{2: "Settings"}}.bytes(), ""},
		"no network path": {lnkParts{linkInfo: func() []byte {
			li := linkInfoOf(`\\server\share\x.exe`, "")
			binary.LittleEndian.PutUint32(li[8:], 2) // a network path only
			return li
		}(), strs: map[int]string{3: `x.exe`}}.bytes(), `x.exe`},
	}
}

func TestLnkTarget(t *testing.T) {
	for name, c := range lnkCases() {
		if got := lnkTarget(c.b); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	for _, b := range [][]byte{nil, {0x4C}, make([]byte, 0x4C), []byte(strings.Repeat("not a shortcut ", 20))} {
		if got := lnkTarget(b); got != "" {
			t.Errorf("lnkTarget(%q) = %q", b, got)
		}
	}
}

// A shortcut cut short or garbled says what it can, and never panics.
func TestLnkTargetDamaged(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for name, c := range lnkCases() {
		for n := range len(c.b) {
			lnkTarget(c.b[:n])
		}
		for range 2000 {
			b := append([]byte(nil), c.b...)
			for range 1 + r.IntN(4) {
				i := r.IntN(len(b))
				switch r.IntN(3) {
				case 0:
					b[i] = byte(r.Uint32())
				case 1:
					b[i] = 0xFF
				default:
					if i+4 <= len(b) {
						binary.LittleEndian.PutUint32(b[i:], r.Uint32())
					}
				}
			}
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("%s garbled: panic %v on % x", name, p, b)
					}
				}()
				lnkTarget(b)
			}()
		}
	}
}

func TestAnsiString(t *testing.T) {
	if got := ansiString([]byte("C:\\x.exe\x00junk")); got != `C:\x.exe` {
		t.Errorf("ansiString to the NUL: %q", got)
	}
	if got := ansiString(nil); got != "" {
		t.Errorf("ansiString(nil) = %q", got)
	}
	// Bytes of the code page this PC has: something, whichever it is.
	if got := ansiString([]byte{0xC4, 0xE3, 0}); got == "" || strings.ContainsRune(got, 0) {
		t.Errorf("ansiString of code page bytes: %q", got)
	}
	if got := utf16String([]byte{'a', 0, 'b', 0, 0, 0, 'c', 0}); got != "ab" {
		t.Errorf("utf16String to the NUL: %q", got)
	}
	if got := utf16String([]byte{'a', 0, 'b'}); got != "a" {
		t.Errorf("utf16String of an odd length: %q", got)
	}
}
