// Command sigtest exercises a palmdesk server end to end: a fake host and a
// fake phone pair, open a session, exchange signed signals, get session TURN
// credentials and allocate relays, and check that the credentials die with
// the session, that unpairing is forwarded and that unknown hosts are
// refused when the server has an allow list.
//
// It needs the server's -pin, or -insecure for a server of one's own that
// it then takes on trust (the default address is such a one, on this PC).
//
// Its TURN steps need a server that hands out TURN: one started with -open,
// or one whose list of hosts has the test host on it (run this with -dir,
// which keeps the test host's ID from run to run, and put the ID it prints
// into the file hosts in the server's -data folder, read as the server
// starts). Without a list or -open the server hands out STUN alone, and
// those steps fail.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pion/turn/v5"

	"palmdesk/internal/pake"
	"palmdesk/internal/proto"
	"palmdesk/internal/sigclient"
)

func main() {
	url := flag.String("url", "wss://127.0.0.1:13478/ws", "server URL")
	pin := flag.String("pin", "", "server SPKI pin")
	insecure := flag.Bool("insecure", false, "go without -pin, or to a ws:// URL: the server is not checked (a test server of your own)")
	dir := flag.String("dir", "", "keep the test host's key here (so it can be on the server's allow list); empty: a new key each run")
	allowList := flag.Bool("allowlist", false, "also check that an unknown host is refused")
	udp := flag.Bool("udp", false, "also test TURN over UDP")
	flag.Parse()
	if err := (sigclient.Config{URL: *url, Pin: *pin, Insecure: *insecure}).Check(); err != nil {
		log.Fatalf("%v: pass the server's -pin (what palmdesk-server -print-pin says), or -insecure for a test server of your own", err)
	}
	ctx := context.Background()
	must := func(err error, what string) {
		if err != nil {
			log.Fatalf("FAIL %s: %v", what, err)
		}
	}
	hostKey, _ := proto.NewKey()
	if *dir != "" {
		k, err := proto.LoadOrCreateKey(filepath.Join(*dir, "sigtest-host.key"))
		must(err, "host key")
		hostKey = k
	}
	phoneKey, _ := proto.NewKey()
	fmt.Println("test host id:", proto.IDOf(proto.PubB64(&hostKey.PublicKey)))

	t0 := time.Now()
	host, err := sigclient.Dial(ctx, sigclient.Config{URL: *url, Pin: *pin, Insecure: *insecure, Role: proto.RoleHost, Name: "test-host", Key: hostKey})
	must(err, "host dial")
	fmt.Printf("ok  host connected id=%s (%v)\n", host.ID, time.Since(t0).Round(time.Millisecond))
	phone, err := sigclient.Dial(ctx, sigclient.Config{URL: *url, Pin: *pin, Insecure: *insecure, Role: proto.RolePhone, Name: "test-phone", Key: phoneKey})
	must(err, "phone dial")
	for _, c := range []*sigclient.Client{host, phone} {
		if c.WelcomeID != c.ID {
			log.Fatalf("FAIL the welcome of %s named it %q", c.ID, c.WelcomeID)
		}
	}
	for _, s := range phone.ICE {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") {
				log.Fatal("FAIL phone got TURN credentials without a session")
			}
		}
	}
	fmt.Printf("ok  phone connected id=%s, no TURN before a session (%d STUN entries)\n", phone.ID, len(phone.ICE))

	if *allowList {
		other, _ := proto.NewKey()
		_, err := sigclient.Dial(ctx, sigclient.Config{URL: *url, Pin: *pin, Insecure: *insecure, Role: proto.RoleHost, Name: "intruder", Key: other})
		if err == nil || !strings.Contains(err.Error(), "host-not-allowed") {
			log.Fatalf("FAIL unknown host was not refused: %v", err)
		}
		fmt.Println("ok  unknown host refused")
	}

	recv := func(c *sigclient.Client, want string) proto.Msg {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				log.Fatalf("FAIL waiting for %s: connection closed: %v", want, c.Err())
			}
			if m.T != want {
				log.Fatalf("FAIL wanted %s, got %s (%s)", want, m.T, m.Err)
			}
			return m
		case <-time.After(10 * time.Second):
			log.Fatalf("FAIL timeout waiting for %s", want)
		}
		return proto.Msg{}
	}

	// Pairing: the server sees three digits of the code; the other six the
	// two sides prove to each other (see proto.PairOpen).
	code := fmt.Sprintf("%09d", time.Now().UnixNano()%1000000000)
	hostPubB64, phonePubB64 := proto.PubB64(&hostKey.PublicKey), proto.PubB64(&phoneKey.PublicKey)
	must(host.Send(proto.New(proto.TPairOpen, proto.PairOpen{Code: code[:3], TTL: 120})), "pair-open")
	recv(host, proto.TPairOpen)
	// pairWith plays one attempt with the code the phone typed; it returns
	// whether the phone found the PC's confirmation right, and what the
	// phone received.
	pairWith := func(typed string, confirm bool) (bool, proto.Paired) {
		ph, x, err := pake.NewPhone(typed)
		must(err, "phone's part of the exchange")
		must(phone.Send(proto.New(proto.TPairClaim, proto.PairClaim{Code: typed[:3], Name: "test-phone", X: base64.StdEncoding.EncodeToString(x)})), "pair-claim")
		m := recv(host, proto.TPairRequest)
		var pr proto.PairRequest
		must(m.Decode(&pr), "decode pair-request")
		if pr.PhoneID != phone.ID || pr.Code != code[:3] {
			log.Fatal("FAIL pair-request: phone id or code")
		}
		gotX, _ := base64.StdEncoding.DecodeString(pr.X)
		pc, y, err := pake.NewPC(code)
		must(err, "PC's part of the exchange")
		hk, err := pc.Finish(gotX, proto.PairContext(pr.PhoneID, host.ID, pr.PhonePub, hostPubB64))
		must(err, "PC finishing the exchange")
		must(host.Send(proto.New(proto.TPairResult, proto.PairResult{PhoneID: pr.PhoneID, OK: true, HostName: "test-host",
			Y: base64.StdEncoding.EncodeToString(y), Mac: base64.StdEncoding.EncodeToString(hk.PCConfirm)})), "pair-result")
		m = recv(phone, proto.TPaired)
		var paired proto.Paired
		must(m.Decode(&paired), "decode paired")
		if paired.HostID != host.ID {
			log.Fatal("FAIL paired host id mismatch")
		}
		gotY, _ := base64.StdEncoding.DecodeString(paired.Y)
		gotMac, _ := base64.StdEncoding.DecodeString(paired.Mac)
		pk, err := ph.Finish(gotY, proto.PairContext(phone.ID, paired.HostID, phonePubB64, paired.HostPub))
		must(err, "phone finishing the exchange")
		if !pake.Check(gotMac, pk.PCConfirm) {
			return false, paired
		}
		if !confirm {
			return true, paired
		}
		must(phone.Send(proto.New(proto.TPairConfirm, proto.PairConfirm{HostID: paired.HostID, Mac: base64.StdEncoding.EncodeToString(pk.PhoneConfirm)})), "pair-confirm")
		m = recv(host, proto.TPairConfirm)
		var pcr proto.PairConfirmReq
		must(m.Decode(&pcr), "decode pair-confirm")
		gotMac, _ = base64.StdEncoding.DecodeString(pcr.Mac)
		if pcr.PhoneID != phone.ID || !pake.Check(gotMac, hk.PhoneConfirm) {
			log.Fatal("FAIL the phone's confirmation did not arrive as sent")
		}
		must(host.Send(proto.New(proto.TPairResult, proto.PairResult{PhoneID: pcr.PhoneID, OK: true, HostName: "test-host"})), "pair-result (kept)")
		m = recv(phone, proto.TPaired)
		var kept proto.Paired
		must(m.Decode(&kept), "decode paired (kept)")
		if kept.HostID != host.ID || kept.Y != "" {
			log.Fatal("FAIL the PC's last word did not arrive")
		}
		return true, paired
	}
	// A wrong last digit: the server finds the PC all the same (it sees three
	// digits), the phone finds the PC's confirmation wrong, and the code
	// stays open for another attempt.
	wrong := code[:8] + string('0'+(code[8]-'0'+1)%10)
	if ok, _ := pairWith(wrong, false); ok {
		log.Fatal("FAIL a wrong code agreed with the PC's")
	}
	fmt.Println("ok  wrong pairing code found out by the phone, code still open")
	ok, paired := pairWith(code, true)
	if !ok {
		log.Fatal("FAIL the right code did not agree")
	}
	hostPub, err := proto.ParsePub(paired.HostPub)
	must(err, "parse host pub")
	fmt.Println("ok  pairing (the server saw 3 of 9 digits)")

	// The code is used up; digits that find no PC are refused by the server.
	must(phone.Send(proto.New(proto.TPairClaim, proto.PairClaim{Code: code[:3], Name: "x", X: "AA=="})), "claim after pairing")
	if m := recv(phone, proto.TError); m.Err != "invalid-code" {
		log.Fatalf("FAIL a used code: %s", m.Err)
	}
	other := fmt.Sprintf("%03d", (time.Now().UnixNano()/7+1)%1000)
	if other == code[:3] {
		other = fmt.Sprintf("%03d", (int(code[0]-'0')*100+int(code[1]-'0')*10+int(code[2]-'0')+1)%1000)
	}
	must(phone.Send(proto.New(proto.TPairClaim, proto.PairClaim{Code: other, Name: "x"})), "bad claim")
	if m := recv(phone, proto.TError); m.Err != "invalid-code" {
		log.Fatalf("FAIL bad code: %s", m.Err)
	}
	fmt.Println("ok  used and unknown pairing codes refused")
	var m proto.Msg

	// Status.
	must(phone.Send(proto.New(proto.TStatus, proto.Status{HostIDs: []string{host.ID, "deadbeef"}})), "status")
	m = recv(phone, proto.TStatus)
	var st proto.Status
	_ = m.Decode(&st)
	if !st.Online[host.ID] || st.Online["deadbeef"] {
		log.Fatalf("FAIL status %v", st.Online)
	}
	fmt.Println("ok  status")

	// Session + signed signals.
	sid := fmt.Sprintf("s%016x", time.Now().UnixNano())
	opts, _ := json.Marshal(map[string]int{"w": 1080, "h": 2400, "v": 2})
	must(phone.Send(proto.Msg{T: proto.TConnect, Sid: sid, D: mustJSON(proto.Connect{HostID: host.ID, Opts: opts})}), "connect")
	m = recv(host, proto.TConnect)
	var cr proto.ConnectReq
	must(m.Decode(&cr), "decode connect")
	if len(cr.ICE) == 0 {
		log.Fatal("FAIL connect carries no fresh ICE servers for the host")
	}
	phonePub, err := proto.ParsePub(cr.PhonePub)
	must(err, "parse phone pub")
	must(host.Send(proto.Msg{T: proto.TAccept, Sid: sid}), "accept")
	m = recv(phone, proto.TAccept)
	var acc proto.Accept
	must(m.Decode(&acc), "decode accept")
	if len(acc.ICE) == 0 {
		log.Fatal("FAIL accept carries no session ICE servers")
	}
	fmt.Println("ok  session accepted with session TURN credentials")
	offer := "v=0 fake offer"
	sig, _ := proto.Sign(hostKey, proto.SignalPayload(sid, "offer", offer))
	must(host.Send(proto.Msg{T: proto.TSignal, Sid: sid, D: mustJSON(proto.Signal{Kind: "offer", Payload: offer, Sig: sig})}), "send offer")
	m = recv(phone, proto.TSignal)
	var s proto.Signal
	_ = m.Decode(&s)
	if !proto.Verify(hostPub, proto.SignalPayload(sid, s.Kind, s.Payload), s.Sig) {
		log.Fatal("FAIL offer signature")
	}
	sig, _ = proto.Sign(phoneKey, proto.SignalPayload(sid, "answer", "fake answer"))
	must(phone.Send(proto.Msg{T: proto.TSignal, Sid: sid, D: mustJSON(proto.Signal{Kind: "answer", Payload: "fake answer", Sig: sig})}), "send answer")
	m = recv(host, proto.TSignal)
	_ = m.Decode(&s)
	if !proto.Verify(phonePub, proto.SignalPayload(sid, s.Kind, s.Payload), s.Sig) {
		log.Fatal("FAIL answer signature")
	}
	fmt.Println("ok  signed offer/answer relayed")

	// TURN: the host's own credentials, and the phone's session ones.
	transports := []string{"tcp"}
	if *udp {
		transports = append(transports, "udp")
	}
	for _, transport := range transports {
		if err := tryTURN(host.ICE, transport); err != nil {
			log.Fatalf("FAIL host turn/%s: %v%s", transport, err, noRelayHint(host.ICE, transport))
		}
		fmt.Printf("ok  host turn/%s allocation\n", transport)
		if err := tryTURN(acc.ICE, transport); err != nil {
			log.Fatalf("FAIL phone turn/%s during the session: %v%s", transport, err, noRelayHint(acc.ICE, transport))
		}
		fmt.Printf("ok  phone turn/%s allocation during the session\n", transport)
	}

	must(phone.Send(proto.Msg{T: proto.TBye, Sid: sid}), "bye")
	recv(host, proto.TBye)
	fmt.Println("ok  bye")
	if err := tryTURN(acc.ICE, "tcp"); err == nil {
		log.Fatal("FAIL phone TURN credentials still work after the session ended")
	}
	fmt.Println("ok  phone TURN credentials refused after the session")

	// Unpair is forwarded to the host with the phone's identity.
	usig, _ := proto.Sign(phoneKey, proto.UnpairPayload(host.ID, phone.ID))
	must(phone.Send(proto.New(proto.TUnpair, proto.Unpair{HostID: host.ID, Sig: usig})), "unpair")
	m = recv(host, proto.TUnpair)
	var ur proto.UnpairReq
	must(m.Decode(&ur), "decode unpair")
	if ur.PhoneID != phone.ID || !proto.Verify(phonePub, proto.UnpairPayload(host.ID, ur.PhoneID), ur.Sig) {
		log.Fatal("FAIL unpair request")
	}
	recv(phone, proto.TUnpair)
	fmt.Println("ok  unpair forwarded")

	host.Close()
	phone.Close()
	os.Exit(0)
}

func mustJSON(v any) json.RawMessage { b, _ := json.Marshal(v); return b }

// turnServer is the TURN server for transport among ice: its address and
// credentials ("" when there is none).
func turnServer(ice []proto.ICEServer, transport string) (server, user, pass string) {
	for _, s := range ice {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") && strings.HasSuffix(u, "transport="+transport) {
				server = strings.TrimSuffix(strings.TrimPrefix(u, "turn:"), "?transport="+transport)
				user, pass = s.Username, s.Credential
			}
		}
	}
	return
}

// noRelayHint says, for a failure to get a relay, why the server may have
// handed out no TURN server for transport (with a line break before it),
// or "" when it did hand one out.
func noRelayHint(ice []proto.ICEServer, transport string) string {
	if server, _, _ := turnServer(ice, transport); server != "" {
		return ""
	}
	for _, s := range ice {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") {
				return fmt.Sprintf("\n    the server offers TURN, but not over %s (over UDP only with -udp-public)", transport)
			}
		}
	}
	return "\n    the server hands out no TURN relay credentials, as it does without a list of the hosts it allows:" +
		" run a test server of your own with -open, or put the test host ID printed above into its hosts file" +
		" (-hosts, or the file hosts in its -data folder, read as it starts) and run this with -dir, which keeps that ID from run to run"
}

func tryTURN(ice []proto.ICEServer, transport string) error {
	server, user, pass := turnServer(ice, transport)
	if server == "" {
		return fmt.Errorf("no turn url")
	}
	var conn net.PacketConn
	if transport == "udp" {
		c, err := net.ListenPacket("udp4", "0.0.0.0:0")
		if err != nil {
			return err
		}
		conn = c
	} else {
		c, err := net.DialTimeout("tcp", server, 10*time.Second)
		if err != nil {
			return err
		}
		conn = turn.NewSTUNConn(c)
	}
	defer conn.Close()
	cl, err := turn.NewClient(&turn.ClientConfig{STUNServerAddr: server, TURNServerAddr: server, Conn: conn, Username: user, Password: pass, Realm: "palmdesk", RTO: 2 * time.Second})
	if err != nil {
		return err
	}
	defer cl.Close()
	if err := cl.Listen(); err != nil {
		return err
	}
	relay, err := cl.Allocate()
	if err != nil {
		return err
	}
	fmt.Printf("    relay address %s via %s\n", relay.LocalAddr(), transport)
	return relay.Close()
}
