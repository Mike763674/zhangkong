// Package proto defines the signaling protocol shared by the server, the
// Windows host and (by mirroring the JSON) the Android client.
//
// Every message is a JSON object sent as one WebSocket text frame.
package proto

import "encoding/json"

// Version of the signaling protocol.
const Version = 1

// Msg is the envelope of every signaling message.
type Msg struct {
	T    string          `json:"t"`
	Sid  string          `json:"sid,omitempty"`
	From string          `json:"from,omitempty"`
	To   string          `json:"to,omitempty"`
	D    json.RawMessage `json:"d,omitempty"`
	Err  string          `json:"err,omitempty"`
}

// New builds a message with a JSON payload.
func New(t string, d any) Msg {
	m := Msg{T: t}
	if d != nil {
		m.D, _ = json.Marshal(d)
	}
	return m
}

// Decode unmarshals the payload into v.
func (m Msg) Decode(v any) error { return json.Unmarshal(m.D, v) }

// Message types.
const (
	TChallenge   = "challenge"    // server → client, first message
	THello       = "hello"        // client → server
	TAuth        = "auth"         // client → server, signature over the challenge
	TWelcome     = "welcome"      // server → client, identity accepted
	TPairOpen    = "pair-open"    // host → server, publish a pairing code
	TPairClaim   = "pair-claim"   // phone → server, use a pairing code
	TPairRequest = "pair-request" // server → host, a phone used the code
	TPairResult  = "pair-result"  // host → server
	TPaired      = "paired"       // server → phone
	TPairConfirm = "pair-confirm" // phone → server → host, the phone's confirmation
	TConnect     = "connect"      // phone → server → host (signed inside its options from protocol 9 on, see ConnectAuth)
	TAccept      = "accept"       // host → server → phone (the server adds session TURN credentials)
	TReject      = "reject"       // host → server → phone
	TSignal      = "signal"       // either side, relayed inside a session
	TBye         = "bye"          // either side, ends a session (a phone's signed, protocol 9, see ByePayload)
	TStatus      = "status"       // phone ↔ server, which hosts are online
	TUnpair      = "unpair"       // phone → server → host, signed by the phone
	TError       = "error"        // server → client
)

// Roles.
const (
	RoleHost  = "host"
	RolePhone = "phone"
)

type Hello struct {
	Role string `json:"role"`
	Pub  string `json:"pub"` // base64 PKIX DER, P-256
	Name string `json:"name"`
	Ver  int    `json:"ver"`
}

type Challenge struct {
	Nonce string `json:"nonce"`
}

type Auth struct {
	Sig string `json:"sig"` // base64 DER ECDSA over AuthPayload
}

type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// Welcome carries the ICE servers a client may use. Hosts get TURN
// credentials; phones get them per session, in Accept.
type Welcome struct {
	ID  string      `json:"id"`
	ICE []ICEServer `json:"ice"`
}

// Pairing. The code a PC shows is nine digits: the first three are all the
// server ever sees (PairOpen.Code, PairClaim.Code: they find the PC), the
// other six stay between the phone and the PC, which prove to each other
// that they know them with a key exchange (internal/pake): X is the phone's
// message, Y the PC's, Mac a side's confirmation. Their long-term public
// keys are part of what is confirmed, so a server that swapped a key, or
// tried to pair a phone of its own, is found out: it would have to guess
// the six digits, once per attempt.
//
// In order: PairClaim (phone) → PairRequest (PC) → PairResult with Y and Mac
// (PC) → Paired with Y and Mac (phone, which checks them) → PairConfirm
// (phone) → PairConfirmReq (PC, which checks it and trusts the phone) →
// PairResult without Y (PC) → Paired without Y (phone: now it keeps the PC).
type PairOpen struct {
	Code string `json:"code"`
	TTL  int    `json:"ttl"` // seconds
}

type PairClaim struct {
	Code string `json:"code"`
	Name string `json:"name"`
	X    string `json:"x,omitempty"`
}

type PairRequest struct {
	PhoneID   string `json:"phoneId"`
	PhonePub  string `json:"phonePub"`
	PhoneName string `json:"phoneName"`
	Code      string `json:"code"`
	X         string `json:"x,omitempty"`
}

// PairConfirm is the phone's confirmation, after it has checked the PC's.
type PairConfirm struct {
	HostID string `json:"hostId"`
	Mac    string `json:"mac"`
}

// PairConfirmReq is what the PC receives for a PairConfirm.
type PairConfirmReq struct {
	PhoneID string `json:"phoneId"`
	Mac     string `json:"mac"`
}

// PairContext is what a phone and a PC must agree on besides the code: who
// they are and their long-term public keys.
func PairContext(phoneID, hostID, phonePub, hostPub string) []byte {
	return []byte(phoneID + "|" + hostID + "|" + phonePub + "|" + hostPub)
}

type PairResult struct {
	PhoneID  string `json:"phoneId"`
	OK       bool   `json:"ok"`
	HostName string `json:"hostName,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Y        string `json:"y,omitempty"`
	Mac      string `json:"mac,omitempty"`
}

type Paired struct {
	HostID   string `json:"hostId"`
	HostPub  string `json:"hostPub"`
	HostName string `json:"hostName"`
	Y        string `json:"y,omitempty"`
	Mac      string `json:"mac,omitempty"`
}

// Connect is sent by the phone; Opts is passed to the host untouched.
type Connect struct {
	HostID string          `json:"hostId"`
	Opts   json.RawMessage `json:"opts,omitempty"`
}

// ConnectAuth is a phone's signature on a connect through the server, from
// protocol 9 on: the object "auth" in the connect's options, beside the
// options themselves (which a host from before goes by, not knowing it). O
// is the options as signed, a JSON string; TS the phone's clock in
// milliseconds; Sig its signature over ConnectPayload. A host that knows it
// goes by O alone, and takes a request once, while TS is close to its own
// clock (see internal/host/connauth.go).
type ConnectAuth struct {
	O   string `json:"o"`
	TS  int64  `json:"ts"`
	Sig string `json:"sig"`
}

// Signed is a signature carried in a message's D (from protocol 9 on): a
// phone's on its bye (ByePayload), a host's on what it says about a session
// on the local network (LanCtlPayload). Peers from before take no notice
// of it.
type Signed struct {
	Sig string `json:"sig"`
}

// ConnectReq is what the host receives for a Connect. ICE holds fresh
// credentials for the host (a host can stay connected for days).
type ConnectReq struct {
	PhoneID   string          `json:"phoneId"`
	PhonePub  string          `json:"phonePub"`
	PhoneName string          `json:"phoneName"`
	Opts      json.RawMessage `json:"opts,omitempty"`
	ICE       []ICEServer     `json:"ice,omitempty"`
}

// Accept is what the phone receives when the host accepts: ICE servers with
// TURN credentials that only work while this session exists.
type Accept struct {
	ICE []ICEServer `json:"ice,omitempty"`
}

// Signal carries SDP or ICE candidates end to end. Sig is the sender's
// signature over SignalPayload, checked by the receiver against the key it
// learned at pairing, so the server cannot forge or alter it.
type Signal struct {
	Kind    string `json:"kind"` // offer | answer | candidate
	Payload string `json:"payload"`
	Sig     string `json:"sig,omitempty"`
}

type Status struct {
	HostIDs []string        `json:"hostIds,omitempty"`
	Online  map[string]bool `json:"online,omitempty"`
}

// Unpair is sent by a phone that forgets a host; Sig is over UnpairPayload.
type Unpair struct {
	HostID string `json:"hostId"`
	Sig    string `json:"sig"`
}

// UnpairReq is what the host receives for an Unpair.
type UnpairReq struct {
	PhoneID  string `json:"phoneId"`
	PhonePub string `json:"phonePub"`
	Sig      string `json:"sig"`
}
