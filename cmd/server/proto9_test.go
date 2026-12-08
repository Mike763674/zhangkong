package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"palmdesk/internal/proto"
)

// proto9Wire is m as the receiving side reads it: written as the
// connection's writer writes it (wsjson, that is encoding/json), and read
// back.
func proto9Wire(t *testing.T, m proto.Msg) proto.Msg {
	t.Helper()
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(m); err != nil {
		t.Fatal(err)
	}
	var got proto.Msg
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// Protocol 9 needs nothing of the server: what a phone signs in its connect
// (inside the options) and in its bye (in D) reaches the PC as the phone
// wrote it, and the signatures check out there. The options are written as
// the app's org.json writes them (a slash comes as "\/"), with a letter
// that is not ASCII and characters HTML would take for markup besides.
func TestSignedConnectAndByePassThrough(t *testing.T) {
	h := testHub(true)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sid := "p0123456789abcdef01234567"
	o := `{"w":1080,"h":2400,"scale":250,"v":9,"modes":[[2400,1080]],"fps":120,"x":"a/b é <&>"}`
	const ts = int64(1765000000000)
	sig, err := proto.Sign(key, proto.ConnectPayload(hostA, sid, ts, o))
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(o)
	quoted = bytes.ReplaceAll(quoted, []byte("/"), []byte(`\/`))
	opts := json.RawMessage(`{"w":1080,"h":2400,"scale":250,"v":9,"modes":[[2400,1080]],"fps":120,"x":"a\/b é <&>","auth":{"o":` + string(quoted) + `,"ts":1765000000000,"sig":"` + sig + `"}}`)
	if len(opts) > maxOpts/4 {
		t.Fatalf("signed options of %d bytes: too close to the server's %d", len(opts), maxOpts)
	}

	in := proto9Wire(t, msg(proto.TConnect, sid, proto.Connect{HostID: hostA, Opts: opts}))
	h.dispatch(phone, in)
	m := proto9Wire(t, next(t, host))
	var r proto.ConnectReq
	if m.T != proto.TConnect || m.Sid != sid || m.Decode(&r) != nil {
		t.Fatalf("host got %s %s", m.T, m.Sid)
	}
	var a struct {
		Auth proto.ConnectAuth `json:"auth"`
	}
	if err := json.Unmarshal(r.Opts, &a); err != nil {
		t.Fatal(err)
	}
	if a.Auth.O != o || a.Auth.TS != ts || !proto.Verify(&key.PublicKey, proto.ConnectPayload(hostA, sid, a.Auth.TS, a.Auth.O), a.Auth.Sig) {
		t.Fatalf("the signed request did not come through as signed: %s", r.Opts)
	}
	var want, got any
	_ = json.Unmarshal(opts, &want)
	_ = json.Unmarshal(r.Opts, &got)
	if wb, _ := json.Marshal(want); !bytes.Equal(wb, proto9JSON(t, got)) {
		t.Fatalf("the options changed on the way:\n%s\n%s", opts, r.Opts)
	}

	h.dispatch(host, proto.Msg{T: proto.TAccept, Sid: sid})
	if m := next(t, phone); m.T != proto.TAccept {
		t.Fatalf("phone got %s", m.T)
	}
	byeSig, err := proto.Sign(key, proto.ByePayload(sid, "end"))
	if err != nil {
		t.Fatal(err)
	}
	h.dispatch(phone, proto9Wire(t, proto.Msg{T: proto.TBye, Sid: sid, Err: "end", D: json.RawMessage(`{"sig":"` + byeSig + `"}`)}))
	m = proto9Wire(t, next(t, host))
	var s proto.Signed
	if m.T != proto.TBye || m.Err != "end" || m.Decode(&s) != nil || !proto.Verify(&key.PublicKey, proto.ByePayload(m.Sid, m.Err), s.Sig) {
		t.Fatalf("the signed bye did not come through: %+v", m)
	}
}

func proto9JSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
