//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"palmdesk/internal/host"
	"palmdesk/internal/proto"
)

// The ID comes from the key as the host reads it; without a key there is
// none, and none is made.
func TestHostID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.key")
	if id, err := hostID(path); err == nil || id != "" || !strings.Contains(err.Error(), "no key") {
		t.Fatalf("without a key: %q, %v", id, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a key was made: %v", err)
	}
	k, err := proto.LoadOrCreateKey(path) // as the host makes it
	if err != nil {
		t.Fatal(err)
	}
	want := proto.IDOf(proto.PubB64(&k.PublicKey))
	if id, err := hostID(path); err != nil || id != want || len(id) != 32 {
		t.Fatalf("%q, %v; want %q", id, err, want)
	}
	// Read again as the host reads it: the same key, the same ID.
	if again, err := proto.LoadOrCreateKey(path); err != nil || proto.IDOf(proto.PubB64(&again.PublicKey)) != want {
		t.Fatalf("the host reads another key: %v", err)
	}
	for name, b := range map[string][]byte{
		"zeros":     make([]byte, 64),
		"not a key": []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"),
	} {
		bad := filepath.Join(dir, name+".key")
		if err := os.WriteFile(bad, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if id, err := hostID(bad); err == nil || id != "" {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
}

// host.log's line at each start names the ID palmdesk-host id prints, the
// one the server's hosts file wants: a PC the server refuses has no
// "server: connected as" line to find it in.
func TestStartLineNamesID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	k, err := proto.LoadOrCreateKey(path) // as the host makes it
	if err != nil {
		t.Fatal(err)
	}
	id, err := hostID(path)
	if err != nil {
		t.Fatal(err)
	}
	line := startLine(&host.Store{Key: k, Cfg: host.Config{Name: "test-pc", GPU: "default", Encoder: "h264_mf"}})
	if !strings.Contains(line, ": test-pc, id "+id+", gpu ") {
		t.Errorf("%q does not name the ID %s", line, id)
	}
}

// Status is given less time than the commands that take a while by
// themselves (router-check alone takes about 9.4 s).
func TestControlWait(t *testing.T) {
	if w := controlWait("/status"); w != 15*time.Second {
		t.Errorf("status: %v", w)
	}
	for _, p := range []string{"/reach", "/pair", "/disconnect", "/phones", "/forget?id=abcdef", "/test-loss?drop=0.05&twice=auto&for=60"} {
		if w := controlWait(p); w != 30*time.Second {
			t.Errorf("%s: %v", p, w)
		}
	}
}
