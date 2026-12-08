//go:build windows

package host

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"palmdesk/internal/win"
)

// What the phone hears of a copy on the PC: the text when it fits in one
// message, with any age, else word that the PC has something it does not
// get ("pcclip"), with a toast when that was text too big; nothing when the
// phone has the text already.
func TestClipNewsFor(t *testing.T) {
	const limit = 1000
	fits := strings.Repeat("a", limit-len(`{"t":"clip","s":"","age":9223372036854775807}`)) // a message of limit bytes exactly, with the widest age
	big := fits + "a"                                                                       // one byte more
	huge := strings.Repeat("字", maxClipText/3+1)                                            // over maxClipText, whatever the limit
	for _, c := range []struct {
		why   string
		kind  win.ClipKind
		text  string
		last  clipKey
		limit int
		tell  bool
		clip  bool   // the "clip" message with the text
		toast string // a part of the toast; "" for none
		last2 clipKey
	}{
		{why: "nothing new", kind: win.ClipSame},
		{why: "new text", kind: win.ClipText, text: "hello", limit: limit, tell: true, clip: true, last2: keyOf("hello")},
		{why: "text the phone gave or had last", kind: win.ClipText, text: "hello", last: keyOf("hello"), limit: limit},
		{why: "text other than the last", kind: win.ClipText, text: "hello", last: keyOf("world"), limit: limit, tell: true, clip: true, last2: keyOf("hello")},
		{why: "text that just fits", kind: win.ClipText, text: fits, limit: limit, tell: true, clip: true, last2: keyOf(fits)},
		{why: "text a byte too big", kind: win.ClipText, text: big, limit: limit, tell: true, toast: "（1 KB）", last2: keyOf(big)},
		{why: "too big text said already", kind: win.ClipText, text: big, last: keyOf(big), limit: limit},
		{why: "text over maxClipText, to a phone that takes any size", kind: win.ClipText, text: huge, limit: 1 << 30, tell: true, toast: "KB）", last2: keyOf(huge)},
		{why: "text not even read, too long", kind: win.ClipLong, last: keyOf("hello"), limit: limit, tell: true, toast: "超过 1 MB"},
		{why: "a picture or files", kind: win.ClipNoText, last: keyOf("hello"), limit: limit, tell: true},
		{why: "a picture after another", kind: win.ClipNoText, limit: limit, tell: true},
		{why: "a private copy", kind: win.ClipPrivate, last: keyOf("hello"), limit: limit, tell: true},
		{why: "emptied", kind: win.ClipEmpty, last: keyOf("hello"), limit: limit, tell: true},
	} {
		n, tell := clipNewsFor(c.kind, c.text, c.last, c.limit)
		if want := tell && c.kind == win.ClipEmpty; n.empty != want {
			t.Errorf("%s: empty %v, want %v", c.why, n.empty, want)
		}
		if tell != c.tell {
			t.Errorf("%s: tell %v, want %v", c.why, tell, c.tell)
			continue
		}
		if !tell {
			continue
		}
		if n.clip != c.clip {
			t.Errorf("%s: clip message %v, want %v", c.why, n.clip, c.clip)
		}
		if n.clip {
			// Made when it is about to go, with the age then: it fits
			// whatever that is.
			for _, age := range []int64{0, 7, 86_400_000, math.MaxInt64} {
				if msg := clipMessage(c.text, age); len(msg) > c.limit {
					t.Errorf("%s: with age %d, a message of %d bytes, more than %d", c.why, age, len(msg), c.limit)
				}
			}
		}
		if n.other == c.clip {
			t.Errorf("%s: pcclip %v, want %v", c.why, n.other, !c.clip)
		}
		if c.toast == "" && n.toast != "" || !strings.Contains(n.toast, c.toast) {
			t.Errorf("%s: toast %q, want one with %q", c.why, n.toast, c.toast)
		}
		if n.toast != "" && n.note == "" {
			t.Errorf("%s: toast %q, but nothing for the log", c.why, n.toast)
		}
		if n.last != c.last2 {
			t.Errorf("%s: last %x, want %x", c.why, n.last[:4], c.last2[:4])
		}
	}
}

// The "clip" message is JSON the phone reads back as the text, whatever the
// text holds, and how long ago it was copied ("age", ms, as in "pcclip"),
// and does not grow <, > and & sixfold.
func TestClipMessage(t *testing.T) {
	for i, text := range []string{
		"plain",
		`<a href="x">&amp;</a>`,
		"line\nbreak\ttab \\ back\\slash \"quote\"",
		"   \x01\x1f",
		"emoji 😀 and 中文",
		"",
	} {
		age := []int64{0, 1, 3000, 86_400_000, math.MaxInt64, 42}[i]
		b := clipMessage(text, age)
		var m struct {
			T, S string
			Age  *int64
		}
		if err := json.Unmarshal(b, &m); err != nil || m.T != "clip" || m.S != text || m.Age == nil || *m.Age != age {
			t.Errorf("%q, %d: %s decodes to %q, %q, %v, %v", text, age, b, m.T, m.S, m.Age, err)
		}
		if strings.HasSuffix(string(b), "\n") {
			t.Errorf("%q: %q ends with a newline", text, b)
		}
	}
	if b := string(clipMessage("<&>", 0)); !strings.Contains(b, `"<&>"`) {
		t.Errorf("clipMessage(<&>) = %s, escaped", b)
	}
	// The widest age is the one clipNewsFor makes room for.
	if a, b := len(clipMessage("x", clipAgeWidest)), len(clipMessage("x", 1<<62)); a < b {
		t.Errorf("the widest age takes %d bytes, another %d", a, b)
	}
	// What json.Marshal makes of the same text is as good to the phone, and
	// as good to one from before, which reads "t" and "s" only.
	text := "a<b & c>d"
	old, _ := json.Marshal(map[string]any{"t": "clip", "s": text, "age": 1500})
	var m1, m2 map[string]any
	if json.Unmarshal(old, &m1) != nil || json.Unmarshal(clipMessage(text, 1500), &m2) != nil || m1["s"] != m2["s"] || m1["t"] != m2["t"] || m1["age"] != m2["age"] {
		t.Errorf("%s and %s differ", old, clipMessage(text, 1500))
	}
}

// The "age" of "clip" and "pcclip": how long ago, in whole milliseconds,
// never less than none; 0 for no time.
func TestAgeOf(t *testing.T) {
	if a := ageOf(time.Time{}); a != 0 {
		t.Errorf("no time: %d", a)
	}
	if a := ageOf(time.Now().Add(time.Hour)); a != 0 {
		t.Errorf("an hour from now: %d", a)
	}
	if a := ageOf(time.Now().Add(-3 * time.Second)); a < 3000 || a > 4000 {
		t.Errorf("3 s ago: %d", a)
	}
}

func TestKeyOf(t *testing.T) {
	if keyOf("") == (clipKey{}) {
		t.Error("the empty text has no key")
	}
	if keyOf("a") == keyOf("b") || keyOf("a") != keyOf("a") {
		t.Error("keys do not tell texts apart")
	}
}
