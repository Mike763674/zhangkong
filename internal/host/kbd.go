//go:build windows

package host

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"palmdesk/internal/win"
)

// Where typing goes on a terminal's screen. A terminal takes typing
// anywhere, so its focus says nothing; what is on the row a click landed on
// does. Only a click on the input asks for the phone's keyboard:
//
//   - a program's input box: the rows between two horizontal rules whose
//     first row starts with a prompt mark, as Claude Code draws it
//     ("────" / "> …" / "────"), the rules included, with the terminal's
//     cursor in it or right by it (so an old message in the conversation
//     that happens to look the same does not count);
//   - a shell's input: its prompt row at or above the cursor, down to the
//     cursor's row (a long command wraps over several rows).
//
// Everything else on a terminal's screen is output: the conversation, a
// settings or usage panel, a menu.

const maxBoxRows = 12 // rows an input box can have between its rules

// isRule reports whether a row is a horizontal rule or a box's top or
// bottom: mostly line-drawing characters (a title in it is fine).
func isRule(s string) bool {
	box, other := 0, 0
	for _, r := range s {
		switch {
		case r == ' ' || r == ' ':
		case r >= 0x2500 && r <= 0x257f:
			box++
		default:
			other++
		}
	}
	return box >= 8 && other*4 <= box
}

// promptStart reports whether a row starts like an input line: a prompt
// mark followed by a space (or nothing), after any box border. A numbered
// choice ("❯ 1. Yes") is a menu, not an input.
func promptStart(s string) bool {
	t := strings.TrimLeft(s, "  │┃║|")
	if t == "" {
		return false
	}
	m, n := utf8.DecodeRuneInString(t)
	if !strings.ContainsRune(">❯›»$#%!&λ➜", m) {
		return false
	}
	rest := t[n:]
	for strings.HasPrefix(rest, string(m)) { // ">>>" (Python), ">>" (a continued line)
		rest = rest[n:]
	}
	if rest == "" {
		return true
	}
	if r, _ := utf8.DecodeRuneInString(rest); r != ' ' && r != ' ' {
		return false
	}
	after := strings.TrimLeft(rest, "  ")
	if len(after) >= 2 && after[0] >= '0' && after[0] <= '9' && (after[1] == '.' || after[1] == ')') {
		return false
	}
	return true
}

// shellPrompt matches common shell prompts that do not start with a mark:
// PowerShell, cmd, bash/zsh with user@host, optionally after "(venv) ".
var shellPrompt = regexp.MustCompile(`^(\([^)]*\) )?(PS [^>]*> |[A-Za-z]:\\[^>]*>|[^\s@]+@[^\s]+[^$#%]*[$#%] |\[[^\]]*\][$#%] )`)

func isPrompt(s string) bool {
	return promptStart(s) || shellPrompt.MatchString(strings.TrimLeft(s, " "))
}

// inputBox finds the input box that row r is in (r may be one of its
// rules): its top and bottom rule rows.
func inputBox(rows []string, r int) (top, bottom int, ok bool) {
	// from a top rule, the first rule below closes the box
	box := func(t int) (int, bool) {
		for b := t + 2; b < len(rows) && b-t-1 <= maxBoxRows; b++ {
			if isRule(rows[b]) {
				return b, promptStart(rows[t+1])
			}
		}
		return 0, false
	}
	if r < 0 || r >= len(rows) {
		return 0, 0, false
	}
	if isRule(rows[r]) {
		if b, ok := box(r); ok {
			return r, b, true
		}
		for t := r - 2; t >= 0 && r-t-1 <= maxBoxRows; t-- {
			if isRule(rows[t]) {
				if b, ok := box(t); ok && b == r {
					return t, r, true
				}
				return 0, 0, false
			}
		}
		return 0, 0, false
	}
	for t := r - 1; t >= 0 && r-t-1 < maxBoxRows; t-- {
		if isRule(rows[t]) {
			if b, ok := box(t); ok && b > r {
				return t, b, true
			}
			return 0, 0, false
		}
	}
	return 0, 0, false
}

// shellInput finds a shell's input line around the cursor's row c: the
// prompt row at or above it, through rows a long command wrapped across
// (a wrapped row is full, with no space left at its end).
func shellInput(rows []string, c int) (top int, ok bool) {
	if c < 0 || c >= len(rows) {
		return 0, false
	}
	for p := c; p >= 0 && c-p <= 6; p-- {
		if p < c && strings.HasSuffix(rows[p], " ") {
			return 0, false
		}
		if isPrompt(rows[p]) {
			return p, true
		}
	}
	return 0, false
}

// TermInputRows lists the rows of the focused terminal's screen where a
// click would ask for the keyboard (for the self-test), and the caret's row.
func TermInputRows() (asks []int, caretRow int, rows []string) {
	trs, caret, has := win.FocusedTermRows()
	caretRow = -1
	cy := (caret.Top + caret.Bottom) / 2
	for i, r := range trs {
		rows = append(rows, r.Text)
		if has && cy >= r.Rect.Top && cy < r.Rect.Bottom {
			caretRow = i
		}
	}
	for i := range rows {
		if ok, _ := termInputAt(rows, i, caretRow, false); ok {
			asks = append(asks, i)
		}
	}
	return asks, caretRow, rows
}

// termInputAt reports whether a click on row r of a terminal's screen
// (rows top to bottom) is on its input, given the cursor's row c (-1 if
// unknown), and why. A tap of a finger may be a row off on a shell's line.
func termInputAt(rows []string, r, c int, touch bool) (bool, string) {
	if r < 0 || r >= len(rows) {
		return false, "outside the text"
	}
	if top, bottom, ok := inputBox(rows, r); ok {
		if c >= top-3 && c <= bottom+3 {
			return true, fmt.Sprintf("input box, rows %d-%d", top, bottom)
		}
		return false, fmt.Sprintf("a box like an input at rows %d-%d, but the cursor is on row %d", top, bottom, c)
	}
	if p, ok := shellInput(rows, c); ok {
		lo, hi := p, c
		if touch {
			lo, hi = lo-1, hi+1
		}
		if r >= lo && r <= hi {
			return true, fmt.Sprintf("prompt, rows %d-%d", p, c)
		}
		return false, fmt.Sprintf("the input is on rows %d-%d", p, c)
	}
	return false, fmt.Sprintf("no input on screen around the cursor (row %d)", c)
}
