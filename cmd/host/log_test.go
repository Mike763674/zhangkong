//go:build windows

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLogFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.log")
	line := func(c byte) string { return string(bytes.Repeat([]byte{c}, 59)) + "\n" } // 60 bytes
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Over the limit at start: moved aside before the first line.
	if err := os.WriteFile(path, bytes.Repeat([]byte("z"), 150), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &logFile{path: path, max: 100}
	write := func(c byte) {
		t.Helper()
		if _, err := l.Write([]byte(line(c))); err != nil || !l.ok() {
			t.Fatalf("writing %c: %v, ok %v", c, err, l.ok())
		}
	}
	write('a')
	if len(read("host.log.old")) != 150 || read("host.log") != line('a') {
		t.Fatalf("at start: host.log %q, host.log.old %d bytes", read("host.log"), len(read("host.log.old")))
	}
	write('b') // over the limit: host.log.old is replaced
	if read("host.log.old") != line('a') || read("host.log") != line('b') {
		t.Fatalf("host.log %q, host.log.old %q", read("host.log"), read("host.log.old"))
	}

	// Someone has host.log open without letting it be renamed (as Go's
	// os.Open does): host.log.old stays, the lines go on into host.log,
	// and the rename waits.
	r, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	write('c')
	retry := l.retry
	if read("host.log.old") != line('a') || read("host.log") != line('b')+line('c') {
		t.Fatalf("rename failed: host.log %q, host.log.old %q", read("host.log"), read("host.log.old"))
	}
	if !retry.After(time.Now()) {
		t.Errorf("tried again at %v", retry)
	}
	write('d')
	if !l.retry.Equal(retry) {
		t.Errorf("tried to rename again at the next line")
	}
	_ = r.Close()
	write('e')
	if read("host.log") != line('b')+line('c')+line('d')+line('e') {
		t.Fatalf("host.log %q", read("host.log"))
	}
	l.retry = time.Now() // a minute later
	write('f')
	if read("host.log.old") != line('b')+line('c')+line('d')+line('e') || read("host.log") != line('f') {
		t.Fatalf("later: host.log %q, host.log.old %q", read("host.log"), read("host.log.old"))
	}
	_ = l.f.Close()

	// Where it cannot be written, the host goes on, and knows.
	nowhere := &logFile{path: filepath.Join(dir, "no-such-folder", "host.log"), max: 100}
	if n, err := nowhere.Write([]byte("x\n")); n != 2 || err != nil || nowhere.ok() {
		t.Errorf("unwritable log: %d, %v, ok %v", n, err, nowhere.ok())
	}
}
