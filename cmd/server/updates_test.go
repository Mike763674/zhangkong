package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"palmdesk/internal/proto"
)

func TestManifestOnlyNewer(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	u, err := newUpdates(t.TempDir(), proto.PubB64(&key.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	shaA, shaB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, sha := range []string{shaA, shaB} {
		if err := os.WriteFile(filepath.Join(u.dir, "files", sha), []byte(sha), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A is old enough to be pruned once no manifest uses it; B is a fresh
	// upload, which a publish in progress is about to use.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(u.dir, "files", shaA), old, old); err != nil {
		t.Fatal(err)
	}
	put := func(manifest string, sign bool) int {
		t.Helper()
		sig, _ := proto.Sign(key, []byte(manifest))
		if !sign {
			sig, _ = proto.Sign(key, []byte(manifest+" "))
		}
		b, _ := json.Marshal(envelope{Manifest: manifest, Sig: sig})
		rec := httptest.NewRecorder()
		u.serveManifest(rec, httptest.NewRequest(http.MethodPut, "/update/manifest", bytes.NewReader(b)))
		return rec.Code
	}
	published := func() string {
		t.Helper()
		e, _, err := u.readEnvelope()
		if err != nil {
			t.Fatal(err)
		}
		return e.Manifest
	}
	core := func(sha, at string) string { return `{"core":{"ver":3,"sha256":"` + sha + `"},"time":"` + at + `"}` }

	m1 := core(shaA, "2026-12-07T10:00:00Z")
	for _, c := range []struct {
		what     string
		manifest string
		sign     bool
		want     int
	}{
		{"first", m1, true, http.StatusOK},
		{"the same again", m1, true, http.StatusConflict},
		{"an older one", core(shaA, "2026-12-06T10:00:00Z"), true, http.StatusConflict},
		{"one naming nothing", `{"time":"2026-12-07T11:00:00Z"}`, true, http.StatusBadRequest},
		{"one without a time", `{"core":{"sha256":"` + shaB + `"}}`, true, http.StatusBadRequest},
		{"a bad signature", core(shaB, "2026-12-07T11:00:00Z"), false, http.StatusForbidden},
		{"one naming a missing file", core(strings.Repeat("c", 64), "2026-12-07T11:00:00Z"), true, http.StatusConflict},
	} {
		if got := put(c.manifest, c.sign); got != c.want {
			t.Errorf("%s: status %d, want %d", c.what, got, c.want)
		}
		if published() != m1 {
			t.Fatalf("after %s the published manifest is %s", c.what, published())
		}
	}

	m2 := core(shaB, "2026-12-07T11:00:00.5Z")
	if got := put(m2, true); got != http.StatusOK || published() != m2 {
		t.Fatalf("a newer manifest: status %d, published %s", got, published())
	}
	if _, err := os.Stat(filepath.Join(u.dir, "files", shaA)); !os.IsNotExist(err) {
		t.Fatalf("the file the new manifest dropped is still there: %v", err)
	}
	// The first one, sent back now, is refused (and could not name its file).
	if got := put(m1, true); got != http.StatusConflict || published() != m2 {
		t.Fatalf("replayed manifest: status %d, published %s", got, published())
	}
	if _, err := os.Stat(filepath.Join(u.dir, "files", shaB)); err != nil {
		t.Fatalf("the current file is gone: %v", err)
	}
}

// unread is a request body that must not be read.
type unread struct{ t *testing.T }

func (r unread) Read([]byte) (int, error) {
	r.t.Error("the body of a request said to be too large was read")
	return 0, io.EOF
}

// A manifest is held in memory before its signature can be checked: no more
// of it than maxManifest is read.
func TestManifestTooLarge(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	u, err := newUpdates(t.TempDir(), proto.PubB64(&key.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	put := func(body io.Reader, length int64) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/update/manifest", body)
		req.ContentLength = length
		rec := httptest.NewRecorder()
		u.serveManifest(rec, req)
		return rec.Code
	}
	big := bytes.Repeat([]byte("x"), maxManifest+1)
	for _, c := range []struct {
		what   string
		body   io.Reader
		length int64
		want   int
	}{
		{"said to be too large", unread{t}, maxManifest + 1, http.StatusRequestEntityTooLarge},
		{"too large", bytes.NewReader(big), int64(len(big)), http.StatusRequestEntityTooLarge},
		{"too large, its length not given", bytes.NewReader(big), -1, http.StatusRequestEntityTooLarge},
		{"as large as may be", bytes.NewReader(big[:maxManifest]), maxManifest, http.StatusForbidden}, // read, and its signature checked
	} {
		if got := put(c.body, c.length); got != c.want {
			t.Errorf("%s: status %d, want %d", c.what, got, c.want)
		}
	}
	if _, _, err := u.readEnvelope(); !os.IsNotExist(err) {
		t.Fatalf("something was published: %v", err)
	}
}
