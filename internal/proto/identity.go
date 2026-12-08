package proto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strconv"
)

// NewKey creates a P-256 identity key.
func NewKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// PubB64 encodes a public key as base64 PKIX DER (what Java's
// PublicKey.getEncoded() returns).
func PubB64(pub *ecdsa.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(der)
}

// ParsePub decodes a base64 PKIX DER P-256 public key.
func ParsePub(s string) (*ecdsa.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("not a P-256 key")
	}
	return ec, nil
}

// IDOf derives a device ID from a base64 public key: the first 16 bytes of
// the SHA-256 of its DER, in hex.
func IDOf(pubB64 string) string {
	der, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(der)
	return hex.EncodeToString(h[:16])
}

// Sign returns a base64 DER ECDSA signature over SHA-256(msg).
func Sign(k *ecdsa.PrivateKey, msg []byte) (string, error) {
	h := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, k, h[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// Verify checks a base64 DER ECDSA signature over SHA-256(msg).
func Verify(pub *ecdsa.PublicKey, msg []byte, sigB64 string) bool {
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	h := sha256.Sum256(msg)
	return ecdsa.VerifyASN1(pub, h[:], sig)
}

// AuthPayload is what a client signs to prove it holds its key.
func AuthPayload(role, nonce string) []byte {
	return []byte("palmdesk-auth:" + role + ":" + nonce)
}

// SignalPayload is what a peer signs for every Signal it sends.
func SignalPayload(sid, kind, payload string) []byte {
	return []byte("palmdesk-signal:" + sid + ":" + kind + ":" + payload)
}

// LanHelloPayload is what a host signs when a phone reaches it directly on
// the local network: a nonce of its own, so the phone knows the PC that
// made it is its own. It is not fresh for the phone (anyone may show it an
// old one again): what the PC says about a session is signed by itself
// (LanCtlPayload).
func LanHelloPayload(hostID, nonce string) []byte {
	return []byte("palmdesk-lan-hello:" + hostID + ":" + nonce)
}

// LanConnectPayload is what a phone signs to start a session directly on the
// local network, over the host's nonce (so it cannot be replayed).
func LanConnectPayload(hostID, nonce, sid, opts string) []byte {
	return []byte("palmdesk-lan-connect:" + hostID + ":" + nonce + ":" + sid + ":" + opts)
}

// LanCtlPayload is what a host signs, from protocol 9 on, for each word of
// its own about a session on the local network (t: accept, reject, bye or
// error; err as the message has it, "" for none), carried in the message's
// D as Signed. The session id is the one the phone picked for this request,
// new each time, which makes the signature fresh: nobody else on the
// network can refuse, end or answer a session in the PC's name.
func LanCtlPayload(hostID, sid, t, err string) []byte {
	return []byte("palmdesk-lan-ctl:" + hostID + ":" + sid + ":" + t + ":" + err)
}

// ConnectPayload is what a phone signs, from protocol 9 on, to ask a host
// for a session through the server (see ConnectAuth): the host's ID, the
// session id, the phone's clock in milliseconds and the options as a JSON
// string. The server can then neither ask in the phone's name nor change
// what it asks for, and the host takes a request only once, while it is
// fresh.
func ConnectPayload(hostID, sid string, ts int64, opts string) []byte {
	return []byte("palmdesk-connect:" + hostID + ":" + sid + ":" + strconv.FormatInt(ts, 10) + ":" + opts)
}

// ByePayload is what a phone signs, from protocol 9 on, to end a session
// (err as its bye has it, "" for none), carried in the bye's D as Signed.
// The session id is new for each session: no time is needed.
func ByePayload(sid, err string) []byte {
	return []byte("palmdesk-bye:" + sid + ":" + err)
}

// UnpairPayload is what a phone signs to ask a host to forget it.
func UnpairPayload(hostID, phoneID string) []byte {
	return []byte("palmdesk-unpair:" + hostID + ":" + phoneID)
}

// UploadPayload is what the release key signs to upload an update file
// (named by its SHA-256 in hex) to the server.
func UploadPayload(sha256hex string) []byte {
	return []byte("palmdesk-upload:" + sha256hex)
}

// LoadOrCreateKey reads a PKCS#8 PEM key, creating it (0600) if missing.
func LoadOrCreateKey(path string) (*ecdsa.PrivateKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		blk, _ := pem.Decode(b)
		if blk == nil {
			return nil, errors.New("bad key file " + path)
		}
		k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
		if err != nil {
			return nil, err
		}
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("key is not ECDSA")
		}
		return ec, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	k, err := NewKey()
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return nil, err
	}
	return k, nil
}

// SPKIPin returns base64(SHA-256(SubjectPublicKeyInfo)) of a certificate,
// the value clients pin for the server.
func SPKIPin(cert *x509.Certificate) string {
	h := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(h[:])
}
