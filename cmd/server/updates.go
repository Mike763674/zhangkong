package main

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"palmdesk/internal/proto"
)

// updates stores and serves the phone app's online updates.
//
// The release key lives on the PC that builds the app. It signs a manifest
// that names every file by its SHA-256; the phone checks that signature
// itself, so this server only stores files and accepts uploads signed by the
// same key. Layout under <data>/updates: manifest.json (the signed envelope)
// and files/<sha256>.
type updates struct {
	dir string
	pub *ecdsa.PublicKey // nil: publishing is disabled
	mu  sync.Mutex
}

const (
	maxUpload = 128 << 20 // a file (it goes to disk as it comes)
	// A manifest's envelope: about a kilobyte with the release notes. It is
	// held in memory before its signature can be checked, by as many
	// connections as care to send one at once (see maxTLSConns).
	maxManifest = 64 << 10
)

var shaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// envelope is what GET /update/manifest returns: the manifest text exactly as
// signed, and the signature.
type envelope struct {
	Manifest string `json:"manifest"`
	Sig      string `json:"sig"`
}

// manifestRefs is the part of the manifest the server reads.
type manifestRefs struct {
	Core *struct {
		SHA256 string `json:"sha256"`
	} `json:"core"`
	APK *struct {
		SHA256 string `json:"sha256"`
	} `json:"apk"`
	Time string `json:"time"` // when it was signed (RFC 3339; cmd/publish has always set it)
}

func (m manifestRefs) files() []string {
	var out []string
	if m.Core != nil {
		out = append(out, m.Core.SHA256)
	}
	if m.APK != nil {
		out = append(out, m.APK.SHA256)
	}
	return out
}

func newUpdates(dataDir, pubB64 string) (*updates, error) {
	u := &updates{dir: filepath.Join(dataDir, "updates")}
	if err := os.MkdirAll(filepath.Join(u.dir, "files"), 0o755); err != nil {
		return nil, err
	}
	if pubB64 == "" {
		if b, err := os.ReadFile(filepath.Join(dataDir, "release.pub")); err == nil {
			pubB64 = strings.TrimSpace(string(b))
		}
	}
	if pubB64 != "" {
		k, err := proto.ParsePub(pubB64)
		if err != nil {
			return nil, fmt.Errorf("release key: %w", err)
		}
		u.pub = k
	}
	return u, nil
}

func (u *updates) register(mux *http.ServeMux) {
	mux.HandleFunc("/update/manifest", u.serveManifest)
	mux.HandleFunc("/update/file/", u.serveFile)
}

func (u *updates) readEnvelope() (envelope, manifestRefs, error) {
	var e envelope
	var m manifestRefs
	b, err := os.ReadFile(filepath.Join(u.dir, "manifest.json"))
	if err != nil {
		return e, m, err
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, m, err
	}
	return e, m, json.Unmarshal([]byte(e.Manifest), &m)
}

func (u *updates) serveManifest(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		b, err := os.ReadFile(filepath.Join(u.dir, "manifest.json"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	case http.MethodPut:
		if u.pub == nil {
			http.Error(w, "publishing disabled", http.StatusForbidden)
			return
		}
		// The body is read before anything is checked: not much of it, and
		// not for long.
		if r.ContentLength > maxManifest {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxManifest))
		if err != nil {
			if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
				http.Error(w, "too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var e envelope
		if json.Unmarshal(b, &e) != nil || !proto.Verify(u.pub, []byte(e.Manifest), e.Sig) {
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		var m manifestRefs
		if err := json.Unmarshal([]byte(e.Manifest), &m); err != nil {
			http.Error(w, "bad manifest", http.StatusBadRequest)
			return
		}
		status, msg := u.publish(b, m)
		if status != http.StatusOK {
			http.Error(w, msg, status)
			return
		}
		log.Printf("update: new manifest (%s) published from %s", m.Time, r.RemoteAddr)
		_, _ = w.Write([]byte("ok\n"))
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// publish makes envelope b, which holds manifest m and a good signature,
// the published one, and prunes the files it does not use; it returns an
// HTTP status and why not. Anyone can fetch the published manifests and
// send one back: only a manifest signed later than the current one
// replaces it, or an old one would take the update channel back, and the
// current core and APK would be pruned. (To go back to an earlier release,
// publish it again: it is signed anew.)
func (u *updates) publish(b []byte, m manifestRefs) (int, string) {
	signed, err := time.Parse(time.RFC3339, m.Time)
	if err != nil {
		return http.StatusBadRequest, "manifest without a time"
	}
	files := m.files()
	if len(files) == 0 {
		return http.StatusBadRequest, "manifest names neither a core nor an APK"
	}
	for _, sha := range files {
		if !shaRe.MatchString(sha) {
			return http.StatusBadRequest, "bad file reference"
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, cur, err := u.readEnvelope(); err == nil {
		if t, err := time.Parse(time.RFC3339, cur.Time); err == nil && !signed.After(t) {
			return http.StatusConflict, "not newer than the published manifest (" + cur.Time + ")"
		}
	}
	for _, sha := range files {
		if _, err := os.Stat(filepath.Join(u.dir, "files", sha)); err != nil {
			return http.StatusConflict, "missing file " + sha
		}
	}
	if err := writeAtomic(filepath.Join(u.dir, "manifest.json"), b); err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	u.prune(m)
	return http.StatusOK, ""
}

func (u *updates) serveFile(w http.ResponseWriter, r *http.Request) {
	sha := strings.TrimPrefix(r.URL.Path, "/update/file/")
	if !shaRe.MatchString(sha) {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(u.dir, "files", sha)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		f, err := os.Open(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, sha, fi.ModTime(), f)
	case http.MethodPut:
		if u.pub == nil {
			http.Error(w, "publishing disabled", http.StatusForbidden)
			return
		}
		if !proto.Verify(u.pub, proto.UploadPayload(sha), r.Header.Get("X-Palmdesk-Sig")) {
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		nb := make([]byte, 8)
		_, _ = rand.Read(nb)
		tmp := path + ".tmp-" + hex.EncodeToString(nb)
		f, err := os.Create(tmp)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, maxUpload+1))
		cerr := f.Close()
		switch {
		case err != nil || cerr != nil:
			_ = os.Remove(tmp)
			http.Error(w, "upload failed", http.StatusBadRequest)
		case n > maxUpload:
			_ = os.Remove(tmp)
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		case hex.EncodeToString(h.Sum(nil)) != sha:
			_ = os.Remove(tmp)
			http.Error(w, "content does not match its name", http.StatusBadRequest)
		default:
			if err := os.Rename(tmp, path); err != nil {
				_ = os.Remove(tmp)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			log.Printf("update: stored %s… (%d bytes)", sha[:12], n)
			_, _ = w.Write([]byte("ok\n"))
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// prune removes files the current manifest does not use, once they are an
// hour old (so a publish in progress keeps its fresh uploads).
func (u *updates) prune(m manifestRefs) {
	keep := map[string]bool{}
	for _, sha := range m.files() {
		keep[sha] = true
	}
	ents, err := os.ReadDir(filepath.Join(u.dir, "files"))
	if err != nil {
		return
	}
	for _, e := range ents {
		if keep[e.Name()] {
			continue
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(u.dir, "files", e.Name()))
		}
	}
}

// apkForToken returns the published APK whose SHA-256 starts with token, for
// the plain-HTTP first-install download link.
func (u *updates) apkForToken(token string) (string, bool) {
	_, m, err := u.readEnvelope()
	if err != nil || m.APK == nil || !strings.HasPrefix(m.APK.SHA256, token) {
		return "", false
	}
	return filepath.Join(u.dir, "files", m.APK.SHA256), true
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
