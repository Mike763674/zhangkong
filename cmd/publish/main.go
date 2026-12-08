// Command publish signs a phone app release with the release key and uploads
// it to the palmdesk server, where the app finds it.
//
//	publish -genkey     create the release key (once); prints the public key
//	publish             upload the core (hot update) and the APK built by Gradle
//	publish -apk=       upload only the core; the APK the server has stays
//
// The core is our own code as one dex file: phones load a newer one without
// reinstalling. The APK is only needed when the shell itself changes; the
// app then offers it as an in-app update. The first install uses the link
// this command prints.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"palmdesk/internal/proto"
)

// serverSettings reads the server the app is built for and the pin of its
// certificate from android/keystore/server.properties (server=wss://HOST:PORT/ws
// and pin=...), the file the Android build takes them from: what is
// published goes where the app looks for it. The server comes back as the
// base URL for uploads (https://HOST:PORT).
func serverSettings(path string) (base, pin string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		switch strings.TrimSpace(k) {
		case "server":
			base = strings.TrimSuffix(strings.TrimSpace(v), "/ws")
			base = strings.Replace(strings.Replace(base, "wss://", "https://", 1), "ws://", "http://", 1)
		case "pin":
			pin = strings.TrimSpace(v)
		}
	}
	return base, pin
}

type coreInfo struct {
	Ver      int `json:"ver"`
	MinShell int `json:"minShell"`
}

type shellInfo struct {
	Code  int    `json:"code"`
	Name  string `json:"name"`
	Shell int    `json:"shell"`
}

type manifest struct {
	Core  *coreEntry `json:"core,omitempty"`
	APK   *apkEntry  `json:"apk,omitempty"`
	Notes string     `json:"notes,omitempty"`
	Time  string     `json:"time"`
}

type coreEntry struct {
	Ver      int    `json:"ver"`
	MinShell int    `json:"minShell"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
}

type apkEntry struct {
	Code   int    `json:"code"`
	Name   string `json:"name"`
	Shell  int    `json:"shell"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// source says where a release takes an entry of its manifest (the core or
// the APK) from.
type source int

const (
	fromBuild  source = iota // the file -core or -apk names, uploaded
	fromServer               // the entry of the manifest the server has now
	dropped                  // none: the server then deletes the file
)

// sourceOf decides it from the flags: path is -core or -apk (empty: keep
// what the server has), given whether it was on the command line, drop
// -drop-core or -drop-apk. Dropping takes the place of the default path,
// not of one that was asked for.
func sourceOf(path string, given, drop bool) (source, error) {
	switch {
	case drop && given && path != "":
		return 0, errors.New("say one or the other")
	case drop:
		return dropped, nil
	case path == "":
		return fromServer, nil
	}
	return fromBuild, nil
}

// misread finds the marks of a command line that lost an empty value on
// the way: Windows PowerShell 5.1 does not pass "" on, so -apk "" -notes x
// arrives as -apk -notes x, which reads as an APK named "-notes" and a
// stray x. -apk= is empty in every shell.
func misread(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		v := f.Value.String()
		name, _, _ := strings.Cut(strings.TrimLeft(v, "-"), "=")
		if err == nil && strings.HasPrefix(v, "-") && fs.Lookup(name) != nil {
			err = fmt.Errorf("-%s took the flag %s for its value: an empty value of -%s was lost on the way (Windows PowerShell 5.1 drops \"\"); write -%s= instead", f.Name, v, f.Name, f.Name)
		}
	})
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("unexpected %q: publish takes flags only (an empty value is written -apk= or -core=)", fs.Args())
	}
	return err
}

func main() {
	root := "."
	keyPath := flag.String("key", filepath.Join(root, "android", "keystore", "update-release.key"), "release key (PKCS#8 PEM)")
	defaultServer, defaultPin := serverSettings(filepath.Join(root, "android", "keystore", "server.properties"))
	server := flag.String("server", defaultServer, "server base URL (default: from android/keystore/server.properties)")
	pin := flag.String("pin", defaultPin, "server TLS pin (default: from the same file)")
	out := filepath.Join(root, "android", "app", "build", "palmdesk")
	coreDir := flag.String("core", filepath.Join(out, "core"), "folder with core.dex and core.json (empty: keep the core the server has)")
	apk := flag.String("apk", filepath.Join(root, "android", "app", "build", "outputs", "apk", "release", "app-release.apk"), "APK (empty: keep the APK the server has)")
	dropCore := flag.Bool("drop-core", false, "take the published core away: the new manifest names none")
	dropAPK := flag.Bool("drop-apk", false, "take the published APK away (and with it the first-install link)")
	shellJSON := flag.String("shell", filepath.Join(out, "shell.json"), "shell version info written by Gradle")
	notes := flag.String("notes", "", "release notes shown in the app")
	genkey := flag.Bool("genkey", false, "create the release key and print its public key")
	check := flag.Bool("check", false, "say what the server offers now and what would be published; nothing is uploaded")
	flag.Parse()
	if err := misread(flag.CommandLine); err != nil {
		log.Fatal(err)
	}

	if *genkey {
		k, err := proto.LoadOrCreateKey(*keyPath)
		if err != nil {
			log.Fatal(err)
		}
		pub := proto.PubB64(&k.PublicKey)
		pubPath := strings.TrimSuffix(*keyPath, filepath.Ext(*keyPath)) + ".pub"
		if err := os.WriteFile(pubPath, []byte(pub+"\n"), 0o644); err != nil {
			log.Fatal(err)
		}
		fmt.Println(pub)
		return
	}

	if *server == "" || *pin == "" {
		log.Fatal("no server: write server=wss://HOST:PORT/ws and pin=... into android/keystore/server.properties, or pass -server and -pin")
	}
	// Never create a key here: a new key would not match the one built into
	// the app, and phones would reject everything signed with it.
	if _, err := os.Stat(*keyPath); err != nil {
		log.Fatalf("release key: %v (create it with -genkey)", err)
	}
	key, err := proto.LoadOrCreateKey(*keyPath)
	if err != nil {
		log.Fatal(err)
	}
	c := pinnedClient(*pin)
	if *check {
		now, err := published(c, *server, &key.PublicKey)
		if err != nil && !errors.Is(err, errNotOurs) {
			log.Fatalf("server: %v", err)
		}
		fmt.Printf("the server offers (%s): %s; %s\n", now.Time, describe(now.Core), describe(now.APK))
		if err != nil {
			fmt.Println(err)
		}
		var ci coreInfo
		var si shellInfo
		_ = readJSON(filepath.Join(*coreDir, "core.json"), &ci)
		_ = readJSON(*shellJSON, &si)
		fmt.Printf("built here: core v%d, apk %s (code %d)\n", ci.Ver, si.Name, si.Code)
		return
	}

	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	coreFrom, err := sourceOf(*coreDir, given["core"], *dropCore)
	if err != nil {
		log.Fatalf("-core and -drop-core: %v", err)
	}
	apkFrom, err := sourceOf(*apk, given["apk"], *dropAPK)
	if err != nil {
		log.Fatalf("-apk and -drop-apk: %v", err)
	}
	if coreFrom == fromServer && apkFrom == fromServer {
		log.Fatal("nothing to publish: neither a core nor an APK (-check only looks)")
	}
	m := manifest{Notes: *notes, Time: time.Now().UTC().Format(time.RFC3339)}

	// The manifest replaces the one before, and the server deletes the files
	// a manifest no longer names: an entry this release leaves out is kept
	// as the server has it, unless it is dropped.
	keepCore, keepAPK := coreFrom == fromServer, apkFrom == fromServer
	if keepCore || keepAPK {
		cur, err := published(c, *server, &key.PublicKey)
		if err == nil {
			err = keep(c, *server, cur, &m, keepCore, keepAPK)
		}
		if err != nil {
			log.Fatalf("keeping what the server has: %v (publish both, or say -drop-core or -drop-apk)", err)
		}
		if keepCore {
			fmt.Printf("keeping what the server has: %s\n", describe(m.Core))
		}
		if keepAPK {
			fmt.Printf("keeping what the server has: %s\n", describe(m.APK))
		}
	}

	if coreFrom == fromBuild {
		dex, err := os.ReadFile(filepath.Join(*coreDir, "core.dex"))
		if err != nil {
			log.Fatal(err)
		}
		var ci coreInfo
		if err := readJSON(filepath.Join(*coreDir, "core.json"), &ci); err != nil {
			log.Fatal(err)
		}
		sha, err := upload(c, *server, key, dex)
		if err != nil {
			log.Fatalf("core: %v", err)
		}
		m.Core = &coreEntry{Ver: ci.Ver, MinShell: ci.MinShell, SHA256: sha, Size: int64(len(dex))}
		fmt.Printf("core v%d (needs shell %d): %d KB\n", ci.Ver, ci.MinShell, len(dex)/1024)
	}
	if apkFrom == fromBuild {
		data, err := os.ReadFile(*apk)
		if err != nil {
			log.Fatal(err)
		}
		var si shellInfo
		if err := readJSON(*shellJSON, &si); err != nil {
			log.Fatal(err)
		}
		sha, err := upload(c, *server, key, data)
		if err != nil {
			log.Fatalf("apk: %v", err)
		}
		m.APK = &apkEntry{Code: si.Code, Name: si.Name, Shell: si.Shell, SHA256: sha, Size: int64(len(data))}
		fmt.Printf("apk %s (code %d, shell %d): %.1f MB\n", si.Name, si.Code, si.Shell, float64(len(data))/1e6)
	}

	// An empty manifest would take the published core and APK away (it did,
	// for a minute, on 2026-12-06).
	if m.Core == nil && m.APK == nil {
		log.Fatal("nothing to publish: the manifest would name neither a core nor an APK, and the server would take both away")
	}
	text, _ := json.Marshal(m)
	sig, err := proto.Sign(key, text)
	if err != nil {
		log.Fatal(err)
	}
	env, _ := json.Marshal(map[string]string{"manifest": string(text), "sig": sig})
	if err := put(c, *server+"/update/manifest", env, ""); err != nil {
		log.Fatalf("manifest: %v", err)
	}
	fmt.Println("published")
	if m.APK != nil {
		host := strings.TrimPrefix(strings.TrimPrefix(*server, "https://"), "http://")
		fmt.Printf("first install: http://%s/dl/%s\n", host, m.APK.SHA256[:32])
	}
}

// describe says what a manifest's entry offers.
func describe(e any) string {
	switch e := e.(type) {
	case *coreEntry:
		if e != nil {
			return fmt.Sprintf("core v%d (%d KB)", e.Ver, e.Size/1024)
		}
		return "no core"
	case *apkEntry:
		if e != nil {
			return fmt.Sprintf("apk %s, code %d (%.1f MB)", e.Name, e.Code, float64(e.Size)/1e6)
		}
		return "no apk"
	}
	return ""
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func pinnedClient(pin string) *http.Client {
	return &http.Client{Timeout: 10 * time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by the pin check
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			if proto.SPKIPin(leaf) != pin {
				return errors.New("server pin mismatch")
			}
			return nil
		},
	}}}
}

// errNotOurs: the manifest on the server was not signed by this release key.
var errNotOurs = errors.New("the manifest on the server is not signed by this release key")

// published reads the manifest the server offers now (the zero manifest
// when it has none) and checks that this release key signed it. One it did
// not sign comes back with errNotOurs: nothing of it may be signed again.
func published(c *http.Client, server string, pub *ecdsa.PublicKey) (manifest, error) {
	var m manifest
	resp, err := c.Get(server + "/update/manifest")
	if err != nil {
		return m, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return m, nil
	default:
		return m, fmt.Errorf("manifest: %s", resp.Status)
	}
	var env struct{ Manifest, Sig string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return m, fmt.Errorf("manifest: %v", err)
	}
	if err := json.Unmarshal([]byte(env.Manifest), &m); err != nil {
		return manifest{}, fmt.Errorf("manifest: %v", err)
	}
	if !proto.Verify(pub, []byte(env.Manifest), env.Sig) {
		return m, errNotOurs
	}
	return m, nil
}

// keep puts into m the entries of cur, the manifest the server has, that
// this release leaves out (the core, the APK or both), once it has checked
// that the server still has their files: it refuses a manifest that names
// a file it does not have.
func keep(c *http.Client, server string, cur manifest, m *manifest, core, apk bool) error {
	stored := func(what, sha string) error {
		ok, err := has(c, server, sha)
		if err == nil && !ok {
			err = fmt.Errorf("its manifest names %s, but the server does not have that file", what)
		}
		return err
	}
	if core && cur.Core != nil {
		if err := stored(describe(cur.Core), cur.Core.SHA256); err != nil {
			return err
		}
		m.Core = cur.Core
	}
	if apk && cur.APK != nil {
		if err := stored(describe(cur.APK), cur.APK.SHA256); err != nil {
			return err
		}
		m.APK = cur.APK
	}
	return nil
}

// has says whether the server stores the file with this SHA-256.
func has(c *http.Client, server, sha string) (bool, error) {
	resp, err := c.Head(server + "/update/file/" + sha)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK, nil
}

// upload stores data on the server under its SHA-256 (skipping it if the
// server has it already) and returns the hash.
func upload(c *http.Client, server string, key *ecdsa.PrivateKey, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if ok, _ := has(c, server, sha); ok {
		return sha, nil
	}
	sig, err := proto.Sign(key, proto.UploadPayload(sha))
	if err != nil {
		return "", err
	}
	return sha, put(c, server+"/update/file/"+sha, data, sig)
}

func put(c *http.Client, url string, body []byte, sig string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if sig != "" {
		req.Header.Set("X-Palmdesk-Sig", sig)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}
