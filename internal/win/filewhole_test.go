//go:build windows

package win

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A file written whole: made, replaced, a leftover of a write cut short
// written over; when it cannot be, the old one stays as it was and nothing
// is left beside it.
func TestWriteFileWhole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "modes.json")
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	left := func() {
		t.Helper()
		if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
			t.Errorf("%s.new left behind (%v)", path, err)
		}
	}
	if err := writeFileWhole(path, []byte("[[1080,2400]]")); err != nil || read() != "[[1080,2400]]" {
		t.Fatalf("a new file: %v, %q", err, read())
	}
	left()
	// A longer content, then a shorter one: nothing of the one before stays.
	if err := writeFileWhole(path, []byte("[[1080,2400],[2400,1080]]")); err != nil || read() != "[[1080,2400],[2400,1080]]" {
		t.Fatalf("replaced: %v, %q", err, read())
	}
	if err := writeFileWhole(path, []byte("[]")); err != nil || read() != "[]" {
		t.Fatalf("replaced by a shorter one: %v, %q", err, read())
	}
	left()
	// What a write cut short by a power cut left: written over.
	if err := os.WriteFile(path+".new", make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileWhole(path, []byte("[[720,1600]]")); err != nil || read() != "[[720,1600]]" {
		t.Fatalf("over a leftover: %v, %q", err, read())
	}
	left()

	// Into a folder that is not there: an error, nothing made.
	gone := filepath.Join(dir, "missing", "desktop.json")
	if err := writeFileWhole(gone, []byte("{}")); err == nil {
		t.Error("written into a folder that is not there")
	}
	// Over a folder: an error, the folder as it was, nothing left beside it.
	sub := filepath.Join(dir, "no-high-rate")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileWhole(sub, []byte("x")); err == nil {
		t.Error("a folder was written over")
	}
	if fi, err := os.Stat(sub); err != nil || !fi.IsDir() {
		t.Errorf("the folder: %v", err)
	}
	if _, err := os.Stat(sub + ".new"); !os.IsNotExist(err) {
		t.Errorf("%s.new left behind (%v)", sub, err)
	}
	// Someone has the file open without letting it be replaced (as Go's
	// os.Open does) for good: an error, the old content stays, nothing left
	// beside it.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = writeFileWhole(path, []byte("[[1,1]]"))
	f.Close()
	if err == nil {
		t.Log("the file was replaced while open (this Windows lets it be)")
	} else if read() != "[[720,1600]]" {
		t.Errorf("a replacement that failed changed the file: %q", read())
	}
	left()
	// For a moment (a virus scanner reading it): replaced once it is let go.
	f, err = os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(100*time.Millisecond, func() { f.Close() })
	if err := writeFileWhole(path, []byte("[[2,2]]")); err != nil || read() != "[[2,2]]" {
		t.Errorf("held for a moment: %v, %q", err, read())
	}
	left()
}

// A rename is tried again while a file is in use, and not for another
// error.
func TestRenameInUse(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "a.new"), filepath.Join(dir, "a")
	if err := renameInUse(filepath.Join(dir, "missing"), to, 3, 10*time.Millisecond); err == nil || inUse(err) {
		t.Errorf("a file that is not there: %v", err)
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
	start := time.Now()
	err = renameInUse(from, to, 3, 10*time.Millisecond)
	f.Close()
	if err == nil {
		t.Skip("this Windows lets a file in use be replaced")
	}
	if !inUse(err) || time.Since(start) < 20*time.Millisecond {
		t.Errorf("in use: %v after %v, want two pauses", err, time.Since(start))
	}
	if err := renameInUse(from, to, 3, 10*time.Millisecond); err != nil {
		t.Errorf("let go: %v", err)
	}
}
