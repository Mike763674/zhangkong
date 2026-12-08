package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"strings"
	"testing"

	"palmdesk/internal/proto"
)

func TestSourceOf(t *testing.T) {
	const def = "android/app/build/outputs/apk/release/app-release.apk"
	for _, c := range []struct {
		name        string
		path        string
		given, drop bool
		want        source
		bad         bool
	}{
		{"the default", def, false, false, fromBuild, false},
		{"a file asked for", "x.apk", true, false, fromBuild, false},
		{"-apk=", "", true, false, fromServer, false},
		{"-drop-apk", def, false, true, dropped, false},
		{"-drop-apk -apk=", "", true, true, dropped, false},
		{"-drop-apk -apk x.apk", "x.apk", true, true, 0, true},
	} {
		got, err := sourceOf(c.path, c.given, c.drop)
		if (err != nil) != c.bad || (!c.bad && got != c.want) {
			t.Errorf("%s: %v, %v; want %v (error: %v)", c.name, got, err, c.want, c.bad)
		}
	}
}

func TestMisread(t *testing.T) {
	for _, c := range []struct {
		args []string
		bad  bool
	}{
		{nil, false},
		{[]string{"-notes", "说明"}, false},
		{[]string{"-apk=", "-notes", "x"}, false},
		{[]string{"-notes", "x", "-core="}, false},
		{[]string{"-notes", "-x is faster now", "-apk="}, false}, // notes that start with a dash
		// Windows PowerShell 5.1 does not pass "" on: -apk "" -notes x
		// arrives as -apk -notes x, -apk "" -drop-core as -apk -drop-core.
		{[]string{"-apk", "-notes", "x"}, true},
		{[]string{"-apk", "-drop-core"}, true},
		{[]string{"-core", "--apk="}, true},  // (--apk= is -apk= to Go)
		{[]string{"-notes", "x", "y"}, true}, // an argument publish has no use for
	} {
		fs := flag.NewFlagSet("publish", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.String("core", "core", "")
		fs.String("apk", "app.apk", "")
		fs.String("notes", "", "")
		fs.Bool("drop-core", false, "")
		if err := fs.Parse(c.args); err != nil {
			t.Fatalf("%q: %v", c.args, err)
		}
		if err := misread(fs); (err != nil) != c.bad {
			t.Errorf("%q: %v; want an error: %v", c.args, err, c.bad)
		}
	}
}

// fakeServer answers like the server's /update endpoints, in memory.
type fakeServer struct {
	envelope string          // what GET /update/manifest returns; "" is a 404
	files    map[string]bool // the files it stores, by SHA-256
}

func (f *fakeServer) RoundTrip(r *http.Request) (*http.Response, error) {
	code, body := http.StatusNotFound, "404 page not found\n"
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/update/manifest":
		if f.envelope != "" {
			code, body = http.StatusOK, f.envelope
		}
	case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/update/file/"):
		if f.files[strings.TrimPrefix(r.URL.Path, "/update/file/")] {
			code, body = http.StatusOK, ""
		}
	}
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

const testServer = "https://update.invalid"

var (
	shaCore = strings.Repeat("a", 64)
	shaAPK  = strings.Repeat("b", 64)
)

// signed is a manifest envelope the way publish puts it on the server.
func signed(t *testing.T, m manifest, sign func([]byte) (string, error)) string {
	t.Helper()
	text, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := sign(text)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := json.Marshal(map[string]string{"manifest": string(text), "sig": sig})
	return string(env)
}

func TestKeepWhatTheServerHas(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sign := func(b []byte) (string, error) { return proto.Sign(key, b) }
	onServer := manifest{
		Core: &coreEntry{Ver: 18, MinShell: 3, SHA256: shaCore, Size: 390 << 10},
		APK:  &apkEntry{Code: 7, Name: "0.5.0", Shell: 3, SHA256: shaAPK, Size: 9 << 20},
		Time: "2026-12-06T12:00:00Z",
	}
	srv := &fakeServer{envelope: signed(t, onServer, sign), files: map[string]bool{shaCore: true, shaAPK: true}}
	c := &http.Client{Transport: srv}

	cur, err := published(c, testServer, &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	// Only a new core: the APK stays as it is.
	newCore := &coreEntry{Ver: 19, MinShell: 3, SHA256: strings.Repeat("c", 64), Size: 400 << 10}
	m := manifest{Core: newCore, Time: "2026-12-07T12:00:00Z"}
	if err := keep(c, testServer, cur, &m, false, true); err != nil {
		t.Fatal(err)
	}
	if m.Core != newCore {
		t.Errorf("core = %+v, want the new one", m.Core)
	}
	if m.APK == nil || *m.APK != *onServer.APK {
		t.Errorf("apk = %+v, want %+v", m.APK, onServer.APK)
	}
	// What is signed names both, so the server deletes neither.
	text, _ := json.Marshal(m)
	if !strings.Contains(string(text), shaAPK) || !strings.Contains(string(text), newCore.SHA256) {
		t.Errorf("manifest %s does not name both files", text)
	}

	// Both left out: both kept.
	var both manifest
	if err := keep(c, testServer, cur, &both, true, true); err != nil {
		t.Fatal(err)
	}
	if both.Core == nil || *both.Core != *onServer.Core || both.APK == nil || *both.APK != *onServer.APK {
		t.Errorf("kept %+v / %+v, want %+v / %+v", both.Core, both.APK, onServer.Core, onServer.APK)
	}
}

func TestKeepNothingPublishedYet(t *testing.T) {
	key, _ := proto.NewKey()
	c := &http.Client{Transport: &fakeServer{}}
	cur, err := published(c, testServer, &key.PublicKey)
	if err != nil {
		t.Fatalf("no manifest on the server: %v", err)
	}
	var m manifest
	if err := keep(c, testServer, cur, &m, true, true); err != nil {
		t.Fatal(err)
	}
	if m.Core != nil || m.APK != nil {
		t.Errorf("kept %+v / %+v from a server that has nothing", m.Core, m.APK)
	}
}

func TestKeepRefusesAManifestOfAnotherKey(t *testing.T) {
	ours, _ := proto.NewKey()
	other, _ := proto.NewKey()
	onServer := manifest{APK: &apkEntry{Code: 7, SHA256: shaAPK}}
	srv := &fakeServer{
		envelope: signed(t, onServer, func(b []byte) (string, error) { return proto.Sign(other, b) }),
		files:    map[string]bool{shaAPK: true},
	}
	c := &http.Client{Transport: srv}
	cur, err := published(c, testServer, &ours.PublicKey)
	if !errors.Is(err, errNotOurs) {
		t.Fatalf("err = %v, want errNotOurs", err)
	}
	// -check still shows what it offers.
	if cur.APK == nil || cur.APK.SHA256 != shaAPK {
		t.Errorf("manifest = %+v, want the one on the server", cur)
	}

	// A signature over other text does not do either.
	text, _ := json.Marshal(onServer)
	sig, _ := proto.Sign(ours, append(text, ' '))
	env, _ := json.Marshal(map[string]string{"manifest": string(text), "sig": sig})
	srv.envelope = string(env)
	if _, err := published(c, testServer, &ours.PublicKey); !errors.Is(err, errNotOurs) {
		t.Fatalf("err = %v, want errNotOurs", err)
	}
}

func TestKeepRefusesAFileTheServerLost(t *testing.T) {
	key, _ := proto.NewKey()
	onServer := manifest{
		Core: &coreEntry{Ver: 18, SHA256: shaCore},
		APK:  &apkEntry{Code: 7, SHA256: shaAPK},
	}
	srv := &fakeServer{
		envelope: signed(t, onServer, func(b []byte) (string, error) { return proto.Sign(key, b) }),
		files:    map[string]bool{shaCore: true},
	}
	c := &http.Client{Transport: srv}
	cur, err := published(c, testServer, &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := keep(c, testServer, cur, &m, false, true); err == nil {
		t.Errorf("kept an APK whose file the server does not have: %+v", m.APK)
	}
	// The core's file is there.
	m = manifest{}
	if err := keep(c, testServer, cur, &m, true, false); err != nil || m.Core == nil {
		t.Errorf("core: %v, %+v", err, m.Core)
	}
}

func TestPublishedServerError(t *testing.T) {
	key, _ := proto.NewKey()
	c := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	if _, err := published(c, testServer, &key.PublicKey); err == nil {
		t.Error("no error from a server that fails")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
