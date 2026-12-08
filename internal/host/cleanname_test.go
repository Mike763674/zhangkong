//go:build windows

package host

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// fitName reports what is wrong with a name cleanName gave, if anything.
func fitName(n string) string {
	switch {
	case n == "":
		return "empty"
	case utf8.RuneCountInString(n) > 120:
		return "longer than 120 characters"
	case strings.ContainsAny(n, `<>:"/\|?*`):
		return "a character Windows does not take"
	case strings.Trim(n, " .") != n:
		return "a space or a dot at an end"
	}
	for _, c := range n {
		if oddRune(c) {
			return "a control character"
		}
	}
	return ""
}

func TestCleanName(t *testing.T) {
	x := func(c string, n int) string { return strings.Repeat(c, n) }
	for _, c := range []struct{ in, want string }{
		{"photo.jpg", "photo.jpg"},
		{`C:\Users\x\Desktop\a?b.txt`, "a_b.txt"},
		{"  ..notes.  ", "notes"},
		{"...", "文件"},
		{"", "文件"},
		{"a\nb.txt", "a_b.txt"},
		// Nothing that breaks a line of the log, or shows a name other
		// than the real one ("photo" RLO "gnp.exe" looks like photoexe.png).
		{"photo" + string(rune(0x202e)) + "gnp.exe", "photo_gnp.exe"},
		{"a" + string(rune(0x2028)) + "b" + string(rune(0x85)) + "c\x7f.txt", "a_b_c_.txt"},
		// Long names: what follows the last dot is no extension when it is
		// long (cut before 2026-12-07, these panicked: a negative index on
		// pion's goroutine, which ended the host).
		{"2024.12.06 " + x("汉", 120), "2024.12.06 " + x("汉", 109)},
		{"Dr. Smith " + x("x", 150), "Dr. Smith " + x("x", 110)},
		{"a." + x("b", 130), "a." + x("b", 118)},
		{"v1.2 release notes " + x("y", 141), "v1.2 release notes " + x("y", 101)},
		// A real extension stays.
		{x("n", 200) + ".pdf", x("n", 116) + ".pdf"},
		{"Dr. Smith " + x("x", 150) + ".docx", "Dr. Smith " + x("x", 105) + ".docx"},
		// The cut falls on spaces and dots: they go, the extension stays.
		{x("n", 110) + " . .  " + x("m", 20) + ".pdf", x("n", 110) + ".pdf"},
		{x("n", 120) + " " + x("m", 20), x("n", 120)},
	} {
		got := cleanName(c.in)
		if got != c.want {
			t.Errorf("cleanName(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
		if why := fitName(got); why != "" {
			t.Errorf("cleanName(%q) = %q: %s", c.in, got, why)
		}
	}
}

// Every length of name and of what follows its last dot, around the limit.
func TestCleanNameLengths(t *testing.T) {
	for _, base := range []string{"b", "汉", " ", ".", "b. "} {
		for n := 90; n <= 140; n++ {
			for e := 0; e <= 140; e += 3 {
				in := strings.Repeat(base, n) + "." + strings.Repeat("e", e)
				got := cleanName(in) // must not panic
				if why := fitName(got); why != "" {
					t.Fatalf("cleanName(%q) = %q: %s", in, got, why)
				}
			}
		}
	}
}
