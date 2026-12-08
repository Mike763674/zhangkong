package pake

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"
)

// The two masking points are on the curve and are what the hash gives: the
// Java side (the phone) has the same numbers written out.
func TestConstants(t *testing.T) {
	for name, p := range map[string]point{"M": pointM, "N": pointN} {
		if !curve.IsOnCurve(p.x, p.y) {
			t.Fatalf("%s is not on the curve", name)
		}
		t.Logf("%s x %064x", name, p.x)
		t.Logf("%s y %064x", name, p.y)
	}
	if pointM.x.Cmp(pointN.x) == 0 {
		t.Fatal("M and N are the same point")
	}
}

func run(t *testing.T, phoneCode, pcCode string, phoneCtx, pcCtx []byte) (Keys, Keys) {
	t.Helper()
	ph, m1, err := NewPhone(phoneCode)
	if err != nil {
		t.Fatal(err)
	}
	pc, m2, err := NewPC(pcCode)
	if err != nil {
		t.Fatal(err)
	}
	k1, err := ph.Finish(m2, phoneCtx)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := pc.Finish(m1, pcCtx)
	if err != nil {
		t.Fatal(err)
	}
	return k1, k2
}

func TestExchange(t *testing.T) {
	ctx := []byte("phone-id|pc-id|phone-key|pc-key")
	a, b := run(t, "123456789", "123456789", ctx, ctx)
	if !Check(a.PCConfirm, b.PCConfirm) || !Check(b.PhoneConfirm, a.PhoneConfirm) {
		t.Fatal("the same code and the same context: the two sides do not agree")
	}
	if bytes.Equal(a.PhoneConfirm, a.PCConfirm) {
		t.Fatal("the two confirmations are the same")
	}
	// Another code, or another key in what both must agree on: no agreement.
	a, b = run(t, "123456789", "123456780", ctx, ctx)
	if Check(a.PCConfirm, b.PCConfirm) || Check(b.PhoneConfirm, a.PhoneConfirm) {
		t.Fatal("different codes agreed")
	}
	a, b = run(t, "123456789", "123456789", ctx, []byte("phone-id|pc-id|another-key|pc-key"))
	if Check(a.PCConfirm, b.PCConfirm) || Check(b.PhoneConfirm, a.PhoneConfirm) {
		t.Fatal("a key swapped on the way went unnoticed")
	}
	// A message that is not a point is refused.
	ph, _, _ := NewPhone("1")
	if _, err := ph.Finish([]byte{4, 1, 2, 3}, ctx); err == nil {
		t.Fatal("a message that is no point was taken")
	}
}

// Fixed numbers, for checking the phone's implementation against this one
// (tools/testing/Spake2Check.java prints the same lines).
func TestVector(t *testing.T) {
	x, _ := new(big.Int).SetString("1f2e3d4c5b6a79880123456789abcdef0fedcba9876543211122334455667788", 16)
	y, _ := new(big.Int).SetString("0a1b2c3d4e5f60718293a4b5c6d7e8f900112233445566778899aabbccddeeff", 16)
	w := secret("123456789")
	ph := &Side{phone: true, w: w, k: x}
	ph.mine = add(base(x), mul(pointM, w))
	pc := &Side{phone: false, w: w, k: y}
	pc.mine = add(base(y), mul(pointN, w))
	ctx := []byte("context")
	k1, err := ph.Finish(pc.mine.bytes(), ctx)
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := pc.Finish(ph.mine.bytes(), ctx)
	if !bytes.Equal(k1.PhoneConfirm, k2.PhoneConfirm) || !bytes.Equal(k1.PCConfirm, k2.PCConfirm) {
		t.Fatal("the two sides differ")
	}
	t.Logf("w %064x", w)
	t.Logf("phone message %s", hex.EncodeToString(ph.mine.bytes()))
	t.Logf("pc message %s", hex.EncodeToString(pc.mine.bytes()))
	t.Logf("phone confirms %s", hex.EncodeToString(k1.PhoneConfirm))
	t.Logf("pc confirms %s", hex.EncodeToString(k1.PCConfirm))
}
