//go:build windows

package host

import (
	"strings"
	"testing"
)

func screen(top int, rows ...string) []string {
	out := make([]string, top, top+len(rows))
	for i := range out {
		out[i] = strings.Repeat(" ", 40)
	}
	return append(out, rows...)
}

var rule = strings.Repeat("─", 138)

// The bottom of Claude Code's full-screen view, as Windows Terminal reads it
// (as it looks on a screen; the cursor sits after "> ").
var claudeCode = screen(70,
	"● Update(internal\\win\\term.go)",  // 70
	"  ⎿ \u00a0Added 1 line",            // 71
	"      5  import (",                 // 72
	"> how do I make the wheel faster?", // 73: an old message
	"",                                  // 74
	"· Forging… (11m 43s · ↓ 71.3k tokens)",          // 75
	"  ⎿ \u00a0Tip: Use /btw to ask a side question", // 76
	"",        // 77
	rule,      // 78
	">\u00a0", // 79: the input, cursor here
	rule,      // 80
	"  ⏵⏵ accept edits on (shift+tab to cycle) · esc to interrupt", // 81
)

func TestClaudeCodeInput(t *testing.T) {
	cases := []struct {
		row  int
		want bool
	}{
		{79, true},  // the input row
		{78, true},  // the rule above it
		{80, true},  // the rule below it
		{81, false}, // the status line
		{76, false}, // the conversation
		{73, false}, // an old message looks like an input, but is not
		{75, false},
		{10, false},
	}
	for _, c := range cases {
		if got, why := termInputAt(claudeCode, c.row, 79, false); got != c.want {
			t.Errorf("row %d: got %v (%s), want %v", c.row, got, why, c.want)
		}
	}
}

func TestClaudeCodeMultiLineInput(t *testing.T) {
	s := screen(20, rule, ">\u00a0first line of a long question that", "  goes on here", rule, "  ? for shortcuts")
	for row, want := range map[int]bool{20: true, 21: true, 22: true, 23: true, 24: false, 19: false} {
		if got, why := termInputAt(s, row, 22, false); got != want {
			t.Errorf("row %d: got %v (%s), want %v", row, got, why, want)
		}
	}
}

// /usage replaces the input with a panel; wherever the hidden cursor was
// left, nothing on it is an input.
func TestClaudeCodeUsagePanel(t *testing.T) {
	s := screen(60,
		rule,
		" Settings:  Status   Config   Usage  (←/→ or tab to cycle)",
		"",
		" Current session",
		" █████▌                                             11% used",
		" Resets 5pm (Etc/UTC)",
		"",
		" Current week (all models)",
		" ██                                                  4% used",
		" Resets Jan 1, 9am",
		"",
		" Esc to cancel",
	)
	for _, caret := range []int{-1, 0, 63, 64, 68, 71} {
		for row := 60; row < len(s); row++ {
			if got, why := termInputAt(s, row, caret, true); got {
				t.Errorf("caret %d, row %d %q: asked (%s)", caret, row, s[row], why)
			}
		}
	}
}

func TestMenuIsNotInput(t *testing.T) {
	s := screen(30, rule, " Do you want to proceed?", "❯ 1. Yes", "  2. No", rule)
	s2 := screen(30, rule, "❯ 1. Yes", "  2. No", rule)
	for row := 30; row < 35; row++ {
		if got, why := termInputAt(s, row, 32, false); got {
			t.Errorf("menu row %d: asked (%s)", row, why)
		}
	}
	for row := 30; row < 34; row++ {
		if got, why := termInputAt(s2, row, 31, false); got {
			t.Errorf("menu (no title) row %d: asked (%s)", row, why)
		}
	}
}

func TestTableInOutputIsNotInput(t *testing.T) {
	s := append(screen(10, "┌──────────┬──────────┐", "│ $ ls     │ list     │", "└──────────┴──────────┘"), claudeCode[11:]...)
	if got, why := termInputAt(s, 11, len(s)-3, false); got {
		t.Errorf("table row: asked (%s)", why)
	}
}

func TestShellPrompt(t *testing.T) {
	ps := screen(5,
		"Mode                 LastWriteTime         Length Name          ",
		"PS C:\\Users\\me> git status                          ",
		"                                                                ",
	)
	if got, why := termInputAt(ps, 6, 6, false); !got {
		t.Errorf("prompt row: not asked (%s)", why)
	}
	if got, why := termInputAt(ps, 5, 6, false); got {
		t.Errorf("output row: asked (%s)", why)
	}
	if got, _ := termInputAt(ps, 7, 6, false); got {
		t.Errorf("row below, by mouse: asked")
	}
	if got, _ := termInputAt(ps, 7, 6, true); !got {
		t.Errorf("row below, by a finger: not asked")
	}
	// A long command wraps: the row above the cursor is full.
	wrapped := screen(5,
		"PS C:\\> Get-ChildItem -Recurse -Filter *.go | Select-Object -First 1",
		"0 | Format-Table                                                     ",
	)
	if got, why := termInputAt(wrapped, 5, 6, false); !got {
		t.Errorf("wrapped prompt row: not asked (%s)", why)
	}
	// An old prompt further up is not the input.
	old := screen(5,
		"PS C:\\Users\\me> dir                                ",
		"    Directory: C:\\Users\\me                          ",
		"PS C:\\Users\\me>                                    ",
	)
	if got, _ := termInputAt(old, 5, 7, false); got {
		t.Errorf("old prompt: asked")
	}
	for _, p := range []string{"user@host:~/src$ make", "C:\\Users\\me>dir", "$ ls", ">>> print(1)", "(venv) user@box ~ % ls"} {
		if !isPrompt(p) {
			t.Errorf("%q is a prompt", p)
		}
	}
	for _, p := range []string{" Current session", "❯ 1. Yes", "  2. No", "· Forging…", "  ⎿ \u00a0Tip", " 11% used"} {
		if isPrompt(p) {
			t.Errorf("%q is not a prompt", p)
		}
	}
}
