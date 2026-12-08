package host

import (
	"encoding/base64"
	"io"
	"log"
	"testing"
	"time"

	"palmdesk/internal/pake"
	"palmdesk/internal/proto"
)

// testPhone is a phone as the server would describe it to the PC.
type testPhone struct{ id, pub string }

func newTestPhone(t *testing.T) testPhone {
	t.Helper()
	k, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := proto.PubB64(&k.PublicKey)
	return testPhone{proto.IDOf(pub), pub}
}

func pairAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{St: &Store{dir: t.TempDir(), Key: key}, Log: log.New(io.Discard, "", 0)}
	code, _, _ := a.OpenPairing() // (not connected to a server: the code is open all the same)
	if len(code) != pairDigits {
		t.Fatalf("code %q", code)
	}
	return a, code
}

// attempt plays a phone that typed a code: what the PC answered, whether the
// phone found the PC's confirmation right, and the phone's own confirmation.
func attempt(t *testing.T, a *Agent, ph testPhone, typed string) (res proto.PairResult, pcProved bool, confirm string) {
	t.Helper()
	side, x, err := pake.NewPhone(typed)
	if err != nil {
		t.Fatal(err)
	}
	res = a.pairBegin(proto.PairRequest{PhoneID: ph.id, PhonePub: ph.pub, PhoneName: "test", Code: typed[:pairRoute], X: base64.StdEncoding.EncodeToString(x)})
	if !res.OK {
		return res, false, ""
	}
	y, _ := base64.StdEncoding.DecodeString(res.Y)
	mac, _ := base64.StdEncoding.DecodeString(res.Mac)
	hostPub := proto.PubB64(&a.St.Key.PublicKey)
	keys, err := side.Finish(y, proto.PairContext(ph.id, proto.IDOf(hostPub), ph.pub, hostPub))
	if err != nil {
		t.Fatal(err)
	}
	return res, pake.Check(mac, keys.PCConfirm), base64.StdEncoding.EncodeToString(keys.PhoneConfirm)
}

func trusted(a *Agent, ph testPhone) bool {
	_, ok := a.St.PhonePub(ph.id, ph.pub)
	return ok
}

func TestPairing(t *testing.T) {
	a, code := pairAgent(t)
	ph := newTestPhone(t)
	res, proved, confirm := attempt(t, a, ph, code)
	if !res.OK || !proved {
		t.Fatalf("the right code: %+v, PC proved %v", res, proved)
	}
	if trusted(a, ph) {
		t.Fatal("the phone is trusted before it confirmed")
	}
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: ph.id, Mac: confirm}); !r.OK {
		t.Fatalf("the right confirmation: %+v", r)
	}
	if !trusted(a, ph) {
		t.Fatal("the phone is not trusted after pairing")
	}
	// The code is used up.
	if res, _, _ := attempt(t, a, newTestPhone(t), code); res.OK || res.Reason != "invalid-code" {
		t.Fatalf("a used code: %+v", res)
	}
}

// A phone that lost its link to the server sends its claim again on the
// next one, not knowing whether the first got here, and it may well get the
// answer to the first after all: the PC answers the same claim the same, at
// no attempt's cost, so that whichever answer the phone goes by counts.
func TestPairingClaimAgain(t *testing.T) {
	a, code := pairAgent(t)
	ph := newTestPhone(t)
	side, x, err := pake.NewPhone(code)
	if err != nil {
		t.Fatal(err)
	}
	claim := proto.PairRequest{PhoneID: ph.id, PhonePub: ph.pub, PhoneName: "test", Code: code[:pairRoute], X: base64.StdEncoding.EncodeToString(x)}
	first := a.pairBegin(claim)
	again := a.pairBegin(claim)
	if !first.OK || !again.OK || again.Y != first.Y || again.Mac != first.Mac || again.HostName != first.HostName {
		t.Fatalf("the same claim twice: %+v, then %+v", first, again)
	}
	if a.pairTries != 1 {
		t.Fatalf("the same claim twice used up %d attempts", a.pairTries)
	}
	y, _ := base64.StdEncoding.DecodeString(first.Y)
	hostPub := proto.PubB64(&a.St.Key.PublicKey)
	keys, err := side.Finish(y, proto.PairContext(ph.id, proto.IDOf(hostPub), ph.pub, hostPub))
	if err != nil {
		t.Fatal(err)
	}
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: ph.id, Mac: base64.StdEncoding.EncodeToString(keys.PhoneConfirm)}); !r.OK || !trusted(a, ph) {
		t.Fatalf("the confirmation of the first answer: %+v", r)
	}
	// Once paired, the code is used up: the claim again is refused, not
	// answered from what was kept for it.
	if r := a.pairBegin(claim); r.OK || r.Reason != "invalid-code" {
		t.Fatalf("the same claim once paired: %+v", r)
	}

	// The code typed again is another message: a new exchange and another
	// attempt, and only the last one counts.
	a, code = pairAgent(t)
	_, _, before := attempt(t, a, ph, code)
	res, proved, _ := attempt(t, a, ph, code)
	if !res.OK || !proved || a.pairTries != 2 {
		t.Fatalf("the code typed again: %+v, PC proved %v, %d attempts", res, proved, a.pairTries)
	}
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: ph.id, Mac: before}); r.OK {
		t.Fatal("the confirmation of an exchange that was replaced was taken")
	}

	// Nor is an answer given again once its time is up: that is a new
	// exchange, and an attempt.
	a, code = pairAgent(t)
	if _, x, err = pake.NewPhone(code); err != nil {
		t.Fatal(err)
	}
	claim = proto.PairRequest{PhoneID: ph.id, PhonePub: ph.pub, Code: code[:pairRoute], X: base64.StdEncoding.EncodeToString(x)}
	first = a.pairBegin(claim)
	a.mu.Lock()
	w := a.pairWait[ph.id]
	w.until = time.Now().Add(-time.Second)
	a.pairWait[ph.id] = w
	a.mu.Unlock()
	if again = a.pairBegin(claim); !first.OK || !again.OK || again.Y == first.Y || a.pairTries != 2 {
		t.Fatalf("the same claim after its time: %+v (attempts %d)", again, a.pairTries)
	}

	// Another phone's claim with the same message is not that phone's
	// claim again: an exchange of its own, and an attempt.
	other := newTestPhone(t)
	claim.PhoneID, claim.PhonePub = other.id, other.pub
	if r := a.pairBegin(claim); !r.OK || r.Y == again.Y || a.pairTries != 3 {
		t.Fatalf("another phone with the same message: %+v (attempts %d)", r, a.pairTries)
	}
}

func TestPairingWrongCode(t *testing.T) {
	a, code := pairAgent(t)
	wrong := code[:8] + string('0'+(code[8]-'0'+1)%10) // the digits the server sees are right
	ph := newTestPhone(t)
	for i := 1; i <= pairMaxTries; i++ {
		res, proved, confirm := attempt(t, a, ph, wrong)
		if !res.OK {
			t.Fatalf("attempt %d: %+v", i, res)
		}
		if proved {
			t.Fatal("a wrong code: the phone found the PC's confirmation right")
		}
		// A phone that confirms all the same (it could not have made the
		// right confirmation) is not trusted.
		if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: ph.id, Mac: confirm}); r.OK || trusted(a, ph) {
			t.Fatalf("attempt %d: a wrong code was taken", i)
		}
	}
	// After that many attempts the code is closed, for the right one too.
	if res, _, _ := attempt(t, a, ph, code); res.OK || res.Reason != "too-many-attempts" {
		t.Fatalf("after %d attempts: %+v", pairMaxTries, res)
	}
	if res, _, _ := attempt(t, a, ph, code); res.OK || res.Reason != "invalid-code" {
		t.Fatalf("a closed code: %+v", res)
	}
	// Other digits than the three the server finds this PC by.
	a, code = pairAgent(t)
	other := string('0'+(code[0]-'0'+1)%10) + code[1:]
	if res, _, _ := attempt(t, a, ph, other); res.OK || res.Reason != "invalid-code" {
		t.Fatalf("other routing digits: %+v", res)
	}
}

// A server that puts its own phone in the place of the one that typed the
// code gets nowhere: who pairs is part of what the two sides confirm.
func TestPairingSwappedPhone(t *testing.T) {
	a, code := pairAgent(t)
	real, intruder := newTestPhone(t), newTestPhone(t)
	side, x, _ := pake.NewPhone(code)
	// The real phone's message, passed on under the intruder's name.
	res := a.pairBegin(proto.PairRequest{PhoneID: intruder.id, PhonePub: intruder.pub, PhoneName: "intruder", Code: code[:pairRoute], X: base64.StdEncoding.EncodeToString(x)})
	if !res.OK {
		t.Fatalf("%+v", res)
	}
	y, _ := base64.StdEncoding.DecodeString(res.Y)
	mac, _ := base64.StdEncoding.DecodeString(res.Mac)
	hostPub := proto.PubB64(&a.St.Key.PublicKey)
	keys, err := side.Finish(y, proto.PairContext(real.id, proto.IDOf(hostPub), real.pub, hostPub))
	if err != nil {
		t.Fatal(err)
	}
	if pake.Check(mac, keys.PCConfirm) {
		t.Fatal("the real phone did not notice that the PC was told another phone")
	}
	// And the real phone's confirmation does not make the intruder trusted.
	confirm := base64.StdEncoding.EncodeToString(keys.PhoneConfirm)
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: intruder.id, Mac: confirm}); r.OK || trusted(a, intruder) {
		t.Fatal("the intruder was trusted")
	}
	// A phone whose id is not its key's is refused outright.
	if res := a.pairBegin(proto.PairRequest{PhoneID: real.id, PhonePub: intruder.pub, Code: code[:pairRoute], X: base64.StdEncoding.EncodeToString(x)}); res.OK {
		t.Fatal("an id that is not the key's was taken")
	}
}

func TestPairingOldAppAndLateness(t *testing.T) {
	a, code := pairAgent(t)
	ph := newTestPhone(t)
	// An app from before the exchange sends no message of its own: refused,
	// and it does not use up an attempt.
	if res := a.pairBegin(proto.PairRequest{PhoneID: ph.id, PhonePub: ph.pub, Code: code[:pairRoute]}); res.OK || res.Reason != "old-app" {
		t.Fatalf("an old app: %+v", res)
	}
	if a.pairTries != 0 {
		t.Fatalf("an old app used up %d attempts", a.pairTries)
	}
	// A message that is no point of the curve.
	if res := a.pairBegin(proto.PairRequest{PhoneID: ph.id, PhonePub: ph.pub, Code: code[:pairRoute], X: "AAAA"}); res.OK {
		t.Fatalf("a bad message: %+v", res)
	}
	// A confirmation that comes too late.
	res, proved, confirm := attempt(t, a, ph, code)
	if !res.OK || !proved {
		t.Fatalf("%+v", res)
	}
	a.mu.Lock()
	p := a.pairWait[ph.id]
	p.until = time.Now().Add(-time.Second)
	a.pairWait[ph.id] = p
	a.mu.Unlock()
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: ph.id, Mac: confirm}); r.OK || trusted(a, ph) {
		t.Fatal("a late confirmation was taken")
	}
	// A confirmation nobody asked for.
	if r := a.pairConfirm(proto.PairConfirmReq{PhoneID: newTestPhone(t).id, Mac: confirm}); r.OK {
		t.Fatal("a confirmation without an exchange was taken")
	}
	// The code itself runs out.
	a, code = pairAgent(t)
	a.mu.Lock()
	a.pairUntil = time.Now().Add(-time.Second)
	a.mu.Unlock()
	if res, _, _ := attempt(t, a, ph, code); res.OK || res.Reason != "invalid-code" {
		t.Fatalf("a code that ran out: %+v", res)
	}
}
