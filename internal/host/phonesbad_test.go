//go:build windows

package host

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// While phones.json is damaged no pairing code opens, the control API's
// /pair and /phones say why, and the list is not given out as empty; with
// a good one, they do as before.
func TestPairingWhilePhonesDamaged(t *testing.T) {
	a, logged := newPairAgent(t)
	// What a power cut can leave of a file written in place.
	if err := os.WriteFile(filepath.Join(a.St.dir, "phones.json"), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.St.loadPhones(t.Logf); err != nil {
		t.Fatal(err)
	}
	if a.St.PhonesDamaged() == nil {
		t.Fatal("a phones.json of zeros was taken")
	}

	sent := 0
	send := func(code string, ttl int, wait bool) (*pairOpen, error) {
		sent++
		return &pairOpen{code: code, at: time.Now()}, nil
	}
	code, until, _, err := a.openPairing(send)
	if err == nil || !strings.Contains(err.Error(), "phones.json is damaged") || code != "" || !until.IsZero() {
		t.Fatalf("opened %q until %v: %v", code, until, err)
	}
	if sent != 0 || openCode(a) != "" {
		t.Errorf("%d pair-opens sent, code %q open", sent, openCode(a))
	}
	if !strings.Contains(logged.String(), "pairing: no code open: phones.json is damaged") {
		t.Errorf("the log says: %q", logged.String())
	}
	if code, _, err := a.OpenPairing(); err == nil || code != "" {
		t.Errorf("OpenPairing: %q, %v", code, err)
	}

	rec := httptest.NewRecorder()
	a.servePair(rec, httptest.NewRequest(http.MethodPost, "/pair", nil))
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("/pair: %v: %q", err, rec.Body.String())
	}
	if e, _ := resp["error"].(string); !strings.Contains(e, "phones.json is damaged") || resp["code"] != nil {
		t.Errorf("/pair: %v", resp)
	}

	rec = httptest.NewRecorder()
	a.servePhones(rec, httptest.NewRequest(http.MethodGet, "/phones", nil))
	if rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), "phones.json is damaged") {
		t.Errorf("/phones: %d %q", rec.Code, rec.Body.String())
	}

	// A good list: given out as it is.
	b, _ := newPairAgent(t)
	if err := b.St.Trust(Phone{ID: "0123456789abcdef0123456789abcdef", Pub: "pub", Name: "phone", Added: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	b.servePhones(rec, httptest.NewRequest(http.MethodGet, "/phones", nil))
	var phones []Phone
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &phones) != nil || len(phones) != 1 || phones[0].Name != "phone" {
		t.Errorf("/phones with one phone: %d %q", rec.Code, rec.Body.String())
	}
}
