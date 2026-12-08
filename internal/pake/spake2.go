// Package pake is the password-authenticated key exchange palmdesk pairs
// with: SPAKE2 (RFC 9382) over P-256 with SHA-256. A phone and a PC that
// both know the pairing code agree on keys and prove to each other that
// they hold them, tied to their long-term public keys, while whoever
// carries their messages (the rendezvous server) learns nothing about the
// code: it can do no better than try one code per pairing attempt.
//
// The two points M and N must have discrete logarithms nobody knows. They
// are made here from a hash, not copied from the RFC: the first x from
// SHA-256("palmdesk SPAKE2 point M" + counter byte) that is on the curve,
// with the even y (TestConstants derives them again).
package pake

import (
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
)

var curve = elliptic.P256()

type point struct{ x, y *big.Int }

// derive makes a curve point from a label, as described above.
func derive(label string) point {
	p := curve.Params().P
	three := big.NewInt(3)
	for i := 0; i < 256; i++ {
		h := sha256.Sum256(append([]byte(label), byte(i)))
		x := new(big.Int).SetBytes(h[:])
		if x.Cmp(p) >= 0 {
			continue
		}
		// y^2 = x^3 - 3x + b
		y2 := new(big.Int).Exp(x, three, p)
		y2.Sub(y2, new(big.Int).Mul(three, x))
		y2.Add(y2, curve.Params().B)
		y2.Mod(y2, p)
		y := new(big.Int).ModSqrt(y2, p)
		if y == nil {
			continue
		}
		if y.Bit(0) == 1 {
			y.Sub(p, y)
		}
		return point{x, y}
	}
	panic("pake: no point")
}

var pointM, pointN = derive("palmdesk SPAKE2 point M"), derive("palmdesk SPAKE2 point N")

func add(a, b point) point {
	x, y := curve.Add(a.x, a.y, b.x, b.y)
	return point{x, y}
}

func neg(a point) point {
	return point{a.x, new(big.Int).Sub(curve.Params().P, a.y)}
}

func mul(a point, k *big.Int) point {
	x, y := curve.ScalarMult(a.x, a.y, k.Bytes())
	return point{x, y}
}

func base(k *big.Int) point {
	x, y := curve.ScalarBaseMult(k.Bytes())
	return point{x, y}
}

func (p point) bytes() []byte { return elliptic.Marshal(curve, p.x, p.y) }

func parse(b []byte) (point, error) {
	x, y := elliptic.Unmarshal(curve, b)
	if x == nil {
		return point{}, errors.New("pake: not a point on the curve")
	}
	return point{x, y}, nil
}

// secret turns the pairing code into the exchange's scalar.
func secret(code string) *big.Int {
	h := sha256.Sum256([]byte("palmdesk-pair-v2:" + code))
	w := new(big.Int).SetBytes(h[:])
	return w.Mod(w, curve.Params().N)
}

// Side is one end of an exchange: the phone starts it (NewPhone), the PC
// answers (NewPC).
type Side struct {
	phone bool
	w, k  *big.Int
	mine  point
}

func newSide(code string, phone bool, random io.Reader) (*Side, []byte, error) {
	n := curve.Params().N
	k, err := rand.Int(random, n)
	if err != nil {
		return nil, nil, err
	}
	if k.Sign() == 0 {
		k.SetInt64(1)
	}
	s := &Side{phone: phone, w: secret(code), k: k}
	mask := pointN
	if phone {
		mask = pointM
	}
	s.mine = add(base(k), mul(mask, s.w))
	return s, s.mine.bytes(), nil
}

// NewPhone begins an exchange on the phone; msg goes to the PC.
func NewPhone(code string) (*Side, []byte, error) { return newSide(code, true, rand.Reader) }

// NewPC begins the PC's part; msg goes to the phone.
func NewPC(code string) (*Side, []byte, error) { return newSide(code, false, rand.Reader) }

// Keys are what an exchange ends in: each side sends its own confirmation
// and checks the other's (Check).
type Keys struct {
	PhoneConfirm []byte // what the phone sends
	PCConfirm    []byte // what the PC sends
}

// Finish takes the other side's message and what both sides must agree on
// besides the code (who they are and their long-term public keys: context,
// the same bytes on both sides).
func (s *Side) Finish(theirs []byte, context []byte) (Keys, error) {
	other, err := parse(theirs)
	if err != nil {
		return Keys{}, err
	}
	mask := pointM // the phone's message carries M, the PC's N
	if s.phone {
		mask = pointN
	}
	bare := add(other, neg(mul(mask, s.w)))
	if bare.x.Sign() == 0 && bare.y.Sign() == 0 {
		// (Only someone who knows the code can send its mask alone; there is
		// nothing to agree on with them all the same.)
		return Keys{}, errors.New("pake: no shared point")
	}
	shared := mul(bare, s.k)
	phoneMsg, pcMsg := s.mine.bytes(), theirs
	if !s.phone {
		phoneMsg, pcMsg = theirs, s.mine.bytes()
	}
	h := sha256.New()
	for _, part := range [][]byte{[]byte("palmdesk-pair-v2"), context, phoneMsg, pcMsg, shared.bytes(), s.w.FillBytes(make([]byte, 32))} {
		var l [8]byte
		binary.LittleEndian.PutUint64(l[:], uint64(len(part)))
		h.Write(l[:])
		h.Write(part)
	}
	tt := h.Sum(nil)
	mac := func(label string) []byte {
		m := hmac.New(sha256.New, tt)
		m.Write([]byte(label))
		return m.Sum(nil)
	}
	return Keys{PhoneConfirm: mac("phone confirms"), PCConfirm: mac("PC confirms")}, nil
}

// Check compares a confirmation received with the one expected.
func Check(got, want []byte) bool { return len(want) > 0 && hmac.Equal(got, want) }
