//go:build windows

package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteFileWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phones.json")
	for _, want := range []string{"first, longer", "second"} {
		if err := writeFileWhole(path, []byte(want)); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("read back %q, %v; want %q", b, err, want)
		}
	}
	if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
		t.Errorf("the new file is still there: %v", err)
	}
	// Where it cannot be written, nothing is left behind.
	if err := writeFileWhole(filepath.Join(t.TempDir(), "no-such-folder", "x.json"), []byte("x")); err == nil {
		t.Error("writing into a folder that is not there worked")
	}
}

// A file in use (a virus scanner reading the one just written, an editor
// with the old one open) is replaced once it is let go, not given up on at
// once; a rename that fails for another reason is not tried again.
func TestRenameInUse(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "phones.json.new"), filepath.Join(dir, "phones.json")
	start := time.Now()
	if err := renameInUse(filepath.Join(dir, "missing"), to, 3, time.Second); err == nil || fileInUse(err) || time.Since(start) >= time.Second {
		t.Errorf("a file that is not there: %v after %v", err, time.Since(start))
	}
	for _, p := range []string{from, to} {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(to)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	err = renameInUse(from, to, 3, 10*time.Millisecond)
	f.Close()
	if err == nil {
		t.Skip("this Windows lets a file in use be replaced")
	}
	if !fileInUse(err) || time.Since(start) < 20*time.Millisecond {
		t.Errorf("in use: %v after %v, want two pauses", err, time.Since(start))
	}
	if err := renameInUse(from, to, 3, 10*time.Millisecond); err != nil {
		t.Errorf("let go: %v", err)
	}

	// What writeFileWhole saves goes in once the file is let go.
	if f, err = os.Open(to); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	time.AfterFunc(100*time.Millisecond, func() {
		f.Close()
		close(closed)
	})
	err = writeFileWhole(to, []byte("new"))
	<-closed
	if err != nil {
		t.Fatalf("held for a moment: %v", err)
	}
	if b, err := os.ReadFile(to); err != nil || string(b) != "new" {
		t.Errorf("read back %q, %v", b, err)
	}
}

// The status says which phones are paired, or, while phones.json is
// damaged, why that is not known: an empty list would say none is.
func TestStatusPhones(t *testing.T) {
	dir := t.TempDir()
	s := &Store{dir: dir}
	if list, why := statusPhones(s); len(list) != 0 || why != "" {
		t.Errorf("none paired: %v, %q", list, why)
	}
	if err := s.Trust(Phone{ID: "aaaaaa111111", Pub: "a", Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if list, why := statusPhones(s); len(list) != 1 || why != "" {
		t.Errorf("one paired: %v, %q", list, why)
	}
	if err := os.WriteFile(filepath.Join(dir, "phones.json"), []byte("[{\"id\": \"aaaaaa1"), 0o600); err != nil {
		t.Fatal(err)
	}
	var l logs
	s = &Store{dir: dir}
	if err := s.loadPhones(l.f); err != nil {
		t.Fatal(err)
	}
	list, why := statusPhones(s)
	if len(list) != 0 || why == "" {
		t.Fatalf("damaged: %v, %q", list, why)
	}
	b, err := json.Marshal(Status{Phones: list, PhonesError: why})
	if err != nil || !strings.Contains(string(b), `"phonesError":`) {
		t.Errorf("%s, %v", b, err)
	}
}

// testDefaults stands in for defaults() (which looks at the displays).
func testDefaults() Config {
	return Config{Name: "test-pc", GPU: "default", Encoder: "h264_mf", Bitrate: 8_000_000}
}

// logs collects what loadConfig and loadPhones say.
type logs []string

func (l *logs) f(format string, a ...any) { *l = append(*l, fmt.Sprintf(format, a...)) }

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	var l logs

	// First start: the defaults are written, there is nothing to keep.
	c := testDefaults()
	if err := loadConfig(dir, &c, l.f); err != nil {
		t.Fatal(err)
	}
	if c != testDefaults() {
		t.Errorf("config %+v", c)
	}
	want, _ := json.MarshalIndent(testDefaults(), "", "  ")
	if read("config.json") != string(want) {
		t.Errorf("config.json: %s", read("config.json"))
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Errorf("a config.json.bak with nothing before it: %v", err)
	}

	// Every later start: unchanged, so not written at all; the next start
	// keeps a copy as config.json.bak, and then that is not written either.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	unchanged := func(name string) {
		t.Helper()
		if fi, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		} else if !fi.ModTime().Equal(old) {
			t.Errorf("%s was written again (at %v)", name, fi.ModTime())
		}
	}
	for i := 0; i < 2; i++ {
		c = testDefaults()
		if err := loadConfig(dir, &c, l.f); err != nil {
			t.Fatal(err)
		}
		unchanged("config.json")
		if read("config.json.bak") != string(want) {
			t.Errorf("config.json.bak: %s", read("config.json.bak"))
		}
		if i == 0 {
			if err := os.Chtimes(path+".bak", old, old); err != nil {
				t.Fatal(err)
			}
		} else {
			unchanged("config.json.bak")
		}
	}

	// Filled in by hand (or written by an older host, without the newer
	// settings): written out whole, the one before kept as config.json.bak.
	hand := "\xef\xbb\xbf{\r\n  \"server\": \"wss://pc.example.test:3478/ws\",\r\n  \"pin\": \"test-pin\"\r\n}\r\n"
	if err := os.WriteFile(path, []byte(hand), 0o600); err != nil {
		t.Fatal(err)
	}
	c = testDefaults()
	if err := loadConfig(dir, &c, l.f); err != nil {
		t.Fatal(err)
	}
	if c.Server != "wss://pc.example.test:3478/ws" || c.Pin != "test-pin" || c.Bitrate != 8_000_000 {
		t.Errorf("config %+v", c)
	}
	if read("config.json.bak") != hand {
		t.Errorf("config.json.bak: %q", read("config.json.bak"))
	}
	if !strings.Contains(read("config.json"), `"noNudge": false`) {
		t.Errorf("config.json: %s", read("config.json"))
	}
	if len(l) != 0 {
		t.Errorf("said %q", l)
	}

	// Damaged (as a power cut leaves it, or a bad value): config.json.bak
	// takes its place, the damaged one is kept as config.json.bad.
	for _, damaged := range []string{"\x00\x00\x00\x00", `{"server": "wss://other.example.test/ws", "bitrate": "fast"}`, ""} {
		l = nil
		if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		c = testDefaults()
		if err := loadConfig(dir, &c, l.f); err != nil {
			t.Fatalf("%q: %v", damaged, err)
		}
		if c.Server != "wss://pc.example.test:3478/ws" || c.Pin != "test-pin" || c.Bitrate != 8_000_000 {
			t.Errorf("%q: config %+v", damaged, c)
		}
		if read("config.json.bad") != damaged {
			t.Errorf("%q: config.json.bad: %q", damaged, read("config.json.bad"))
		}
		var back Config
		if err := json.Unmarshal([]byte(read("config.json")), &back); err != nil || back != c {
			t.Errorf("%q: config.json now %+v (%v)", damaged, back, err)
		}
		if read("config.json.bak") != hand {
			t.Errorf("%q: config.json.bak changed: %q", damaged, read("config.json.bak"))
		}
		if len(l) != 1 || !strings.Contains(l[0], "config.json.bak") {
			t.Errorf("%q: said %q", damaged, l)
		}
	}

	// There but not readable: an error, not the defaults written over it.
	unreadable := t.TempDir()
	if err := os.Mkdir(filepath.Join(unreadable, "config.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	c = testDefaults()
	if err := loadConfig(unreadable, &c, l.f); err == nil {
		t.Error("an unreadable config.json was taken for none")
	}

	// Damaged with no good config.json.bak: an error, and both are left
	// as they are.
	for _, bak := range []string{"", "\x00\x00"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := os.WriteFile(path, []byte("{\"server\": "), 0o600); err != nil {
			t.Fatal(err)
		}
		if bak != "" {
			if err := os.WriteFile(path+".bak", []byte(bak), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		c := testDefaults()
		if err := loadConfig(dir, &c, l.f); err == nil || !strings.Contains(err.Error(), "config.json") {
			t.Errorf("no good config.json.bak (%q): %v", bak, err)
		}
		if b, _ := os.ReadFile(path); string(b) != "{\"server\": " {
			t.Errorf("config.json changed to %q", b)
		}
		if _, err := os.Stat(path + ".bad"); !os.IsNotExist(err) {
			t.Errorf("config.json.bad made: %v", err)
		}
	}
}

func TestDamagedPhones(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "phones.json")
	damaged := []byte("[{\"id\": \"aaaaaa111111\", \"pub\": \"x\"}, {\"id\": \"bbbbbb2")
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	var l logs
	s := &Store{dir: dir}
	if err := s.loadPhones(l.f); err != nil {
		t.Fatal(err)
	}
	if len(s.Phones()) != 0 || s.PhonesDamaged() == nil || len(l) != 1 {
		t.Fatalf("phones %v, damaged %v, said %q", s.Phones(), s.PhonesDamaged(), l)
	}
	if b, err := os.ReadFile(path + ".bad"); err != nil || !bytes.Equal(b, damaged) {
		t.Errorf("phones.json.bad: %q, %v", b, err)
	}
	// Neither pairing nor unpairing writes over it.
	if err := s.Trust(Phone{ID: "cccccc333333", Pub: "y"}); err == nil {
		t.Error("a phone was paired over a damaged phones.json")
	}
	if gone, err := s.Forget("aaaaaa"); err == nil {
		t.Errorf("unpairing from a damaged phones.json: %v", gone)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, damaged) {
		t.Errorf("phones.json is now %q", b)
	}
	if len(s.Phones()) != 0 {
		t.Errorf("phones %v", s.Phones())
	}

	// What Forget writes when the last phone goes is not damage.
	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	s = &Store{dir: dir}
	if err := s.loadPhones(l.f); err != nil || s.PhonesDamaged() != nil {
		t.Errorf("null: %v, %v", err, s.PhonesDamaged())
	}
	// Nor a byte order mark in front of a list edited by hand.
	if err := os.WriteFile(path, []byte("\xef\xbb\xbf[{\"id\": \"aaaaaa111111\", \"pub\": \"x\"}]"), 0o600); err != nil {
		t.Fatal(err)
	}
	s = &Store{dir: dir}
	if err := s.loadPhones(l.f); err != nil || s.PhonesDamaged() != nil || len(s.Phones()) != 1 {
		t.Errorf("with a byte order mark: %v, %v, %v", err, s.PhonesDamaged(), s.Phones())
	}
	// Nor is there being none yet.
	s = &Store{dir: t.TempDir()}
	if err := s.loadPhones(l.f); err != nil || s.PhonesDamaged() != nil {
		t.Errorf("no phones.json: %v, %v", err, s.PhonesDamaged())
	}
	// One that is there but cannot be read is an error (the host does not
	// start, and tries again), not no phones.
	if err := os.Mkdir(filepath.Join(s.dir, "phones.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.loadPhones(l.f); err == nil {
		t.Error("an unreadable phones.json was taken for none")
	}
}

// An unpairing (or pairing) that cannot be saved changes nothing, in memory
// either: asking again finds the phone again, and the next start does not
// trust a phone that was reported unpaired.
func TestPhonesSavedBeforeTaken(t *testing.T) {
	dir := t.TempDir()
	s := &Store{dir: dir}
	a := Phone{ID: "aaaaaa111111", Pub: "a", Name: "a"}
	b := Phone{ID: "bbbbbb222222", Pub: "b", Name: "b"}
	for _, p := range []Phone{a, b, a} {
		if err := s.Trust(p); err != nil {
			t.Fatal(err)
		}
	}
	saved := func() []Phone {
		t.Helper()
		var list []Phone
		raw, err := os.ReadFile(filepath.Join(dir, "phones.json"))
		if err == nil {
			err = json.Unmarshal(raw, &list)
		}
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	ids := func(list []Phone) string {
		var out []string
		for _, p := range list {
			out = append(out, p.ID[:6])
		}
		return strings.Join(out, ",")
	}
	if got := ids(s.Phones()); got != "bbbbbb,aaaaaa" || ids(saved()) != got {
		t.Fatalf("phones %s, saved %s", got, ids(saved()))
	}
	before := s.Phones()

	s.dir = filepath.Join(dir, "gone") // saving fails from here
	if gone, err := s.Forget("aaaaaa"); err == nil || gone != nil {
		t.Errorf("unpairing that could not be saved: %v, %v", gone, err)
	}
	if err := s.Trust(Phone{ID: "cccccc333333", Pub: "c"}); err == nil {
		t.Error("pairing that could not be saved worked")
	}
	if got := ids(s.Phones()); got != "bbbbbb,aaaaaa" {
		t.Errorf("phones after failed saves: %s", got)
	}

	s.dir = dir // asked again, once it can be saved
	gone, err := s.Forget("aaaaaa")
	if err != nil || ids(gone) != "aaaaaa" {
		t.Fatalf("unpairing again: %v, %v", gone, err)
	}
	if got := ids(s.Phones()); got != "bbbbbb" || ids(saved()) != got {
		t.Errorf("phones %s, saved %s", got, ids(saved()))
	}
	if ids(before) != "bbbbbb,aaaaaa" {
		t.Errorf("a list handed out earlier changed: %s", ids(before))
	}
}
