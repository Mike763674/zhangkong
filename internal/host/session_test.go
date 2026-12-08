//go:build windows

package host

import "testing"

// When launch brought no window over, the phone hears so only of what
// Explorer took (it may be waiting on the PC, for consent or SmartScreen,
// or have ended), and not when anything says that it is there after all:
// another window came to the front, one of it was seen, the program had a
// window already, or it is the program that was in front (with the
// program not known, any window in front may be its). Of a program
// started through a launcher, whose windows are another program's, that
// it is open is not known, and the phone hears so (the toast allows for
// it).
func TestLaunchUnseen(t *testing.T) {
	const fg = 0x1234
	for _, c := range []struct {
		why                             string
		byExplorer, moved, picked, open bool
		fg0                             uint64
		fg0Prog, prog                   string
		want                            bool
	}{
		{"Explorer took it, nothing came, another program in front", true, false, false, false, fg, "notepad", "setup", true},
		{"opened here, not by Explorer", false, false, false, false, fg, "notepad", "setup", false},
		{"another window came to the front meanwhile", true, true, false, false, fg, "notepad", "setup", false},
		{"a window of it came, and went before it was brought over", true, false, true, false, fg, "notepad", "setup", false},
		{"it had a window already, kept from the front", true, false, false, true, fg, "notepad", "wechat", false},
		{"it was open in front already", true, false, false, true, fg, "winword", "winword", false},
		{"in front in a window TopWindows does not list", true, false, false, false, fg, "winword", "winword", false},
		{"the program not known, a window in front (a link, the browser in front)", true, false, false, false, fg, "chrome", "", false},
		{"the program not known, and of the one in front neither", true, false, false, false, fg, "", "", false},
		{"the program not known, none in front", true, false, false, false, 0, "", "", true},
		{"none in front", true, false, false, false, 0, "", "setup", true},
		{"the program in front not known", true, false, false, false, fg, "", "setup", true},
		{"through a launcher (Squirrel's Update.exe), the program open and in front", true, false, false, false, fg, "discord", "update", true},
		{"all that says it is there", true, true, true, true, fg, "setup", "setup", false},
	} {
		if got := launchUnseen(c.byExplorer, c.moved, c.picked, c.open, c.fg0, c.fg0Prog, c.prog); got != c.want {
			t.Errorf("%s: %v, want %v", c.why, got, c.want)
		}
	}
}

// The program in front is named as launchProgram names the one launched
// (and launchPick a window's, exeKey of its Exe), so that launchUnseen can
// tell them for the same.
func TestProgramAt(t *testing.T) {
	for path, want := range map[string]string{
		`C:\Program Files\Microsoft Office\root\Office16\WINWORD.EXE`: "winword",
		`C:\Windows\System32\notepad.exe`:                             "notepad",
		`C:\Program Files\Notepad++\Notepad++.exe`:                    "notepad++",
		`C:\Tools\a.b.exe`:   "a.b",
		`C:/Tools/x.exe`:     "x",
		`\\?\C:\Tools\y.exe`: "y",
		``:                   "",
	} {
		if got := programAt(path); got != want {
			t.Errorf("programAt(%q) = %q, want %q", path, got, want)
		}
		if path != "" {
			if p := launchProgram(path); p != programAt(path) {
				t.Errorf("%q: launched it is %q, in front %q", path, p, programAt(path))
			}
		}
	}
	// A window's Exe is its program's file name without ".exe", in the case
	// it has on disk.
	if programAt(`C:\Program Files\Microsoft Office\root\Office16\WINWORD.EXE`) != exeKey("WINWORD") {
		t.Error("a window of Word's is not Word's")
	}
}
