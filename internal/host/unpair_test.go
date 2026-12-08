//go:build windows

package host

import (
	"strings"
	"testing"
	"time"

	"palmdesk/internal/proto"
)

// An unpair counts when it was signed for this PC as its key makes it, not
// as the server names it: a server that names this PC as another one the
// phone once unpaired from does not get that unpair taken here.
func TestUnpairSignedForThisPC(t *testing.T) {
	a, logged := newPairAgent(t)
	phoneKey, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	phonePub := proto.PubB64(&phoneKey.PublicKey)
	phoneID := proto.IDOf(phonePub)
	if err := a.St.Trust(Phone{ID: phoneID, Pub: phonePub, Name: "test", Added: time.Now()}); err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("ab", 16) // another PC, whose id the server gave this one
	a.id = other
	unpair := func(hostID string) proto.Msg {
		sig, err := proto.Sign(phoneKey, proto.UnpairPayload(hostID, phoneID))
		if err != nil {
			t.Fatal(err)
		}
		return proto.New(proto.TUnpair, proto.UnpairReq{PhoneID: phoneID, PhonePub: phonePub, Sig: sig})
	}
	paired := func() bool {
		_, ok := a.St.PhonePub(phoneID, phonePub)
		return ok
	}
	a.handle(unpair(other))
	if !paired() {
		t.Fatal("an unpair signed for another PC was taken")
	}
	a.handle(unpair(a.hostID()))
	if paired() {
		t.Fatal("an unpair signed for this PC was ignored")
	}
	if !strings.Contains(logged.String(), "with a bad signature") || !strings.Contains(logged.String(), "forgot this PC") {
		t.Errorf("log: %q", logged.String())
	}
}

// What the server and phones send goes into the log on one line, however
// it was made.
func TestPeerStringsInLog(t *testing.T) {
	a, logged := newPairAgent(t)
	forged := "x\n2024/12/07 12:00:00 pairing: phone 0123 (x) ok=true" + string(rune(0x2028)) + string(rune(0x202e))
	a.handle(proto.New(proto.TPairRequest, proto.PairRequest{PhoneID: forged, PhonePub: "AA==", PhoneName: forged, Code: "123"}))
	a.handle(proto.New(proto.TPairConfirm, proto.PairConfirmReq{PhoneID: forged}))
	a.handle(proto.New(proto.TUnpair, proto.UnpairReq{PhoneID: forged}))
	a.handle(proto.Msg{T: proto.TError, Err: forged})
	lines := strings.Split(strings.TrimSuffix(logged.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d lines for 4 messages: %q", len(lines), logged.String())
	}
	for _, l := range lines {
		if strings.ContainsAny(l, "\r"+string(rune(0x2028))+string(rune(0x202e))) {
			t.Errorf("%q", l)
		}
	}
	// The name of a phone that is not what it says is left out.
	if strings.Count(lines[0], "ok=true") != 1 {
		t.Errorf("pairing refused: %q", lines[0])
	}
}
