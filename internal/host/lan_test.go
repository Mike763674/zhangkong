//go:build windows

package host

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"palmdesk/internal/proto"
)

func TestDeviceIDAndSid(t *testing.T) {
	k, _ := proto.NewKey()
	if id := proto.IDOf(proto.PubB64(&k.PublicKey)); !isDeviceID(id) {
		t.Errorf("a real id %q is refused", id)
	}
	for _, s := range []string{"", "0123456789abcdef0123456789abcde", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdeg", "0123456789abcdef\n123456789abcdef"} {
		if isDeviceID(s) {
			t.Errorf("%q taken for a device id", s)
		}
	}
	for _, s := range []string{"p0123456789abcdef01234567", "t0000000000000a", "s0123456789abcdef", "a-b_c-d_"} {
		if !validSid(s) {
			t.Errorf("%q refused as a session id", s)
		}
	}
	for _, s := range []string{"p123456", strings.Repeat("p", 65), "p0123456\n2024/12/07 forged", "p0123456 789", "p01234567é"} {
		if validSid(s) {
			t.Errorf("%q taken as a session id", s)
		}
	}
}

// syncBuffer is a log that tests read while connections write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Anyone on the local network can knock: what is not a phone's request is
// dropped without a line in the log, and refusals are logged once a minute
// for an address.
func TestLanRefusals(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var logged syncBuffer
	a := &Agent{St: &Store{dir: t.TempDir(), Key: key}, Log: log.New(&logged, "", 0)}
	ls := &lanServer{recent: map[string][]time.Time{}, logged: map[string]time.Time{}}
	// knock sends the connect request m after the PC's hello, and returns
	// the PC's answer ("" when it hung up).
	knock := func(m proto.Msg) string {
		pc, phone := net.Pipe()
		done := make(chan struct{})
		go func() {
			a.lanConn(ls, pc)
			close(done)
		}()
		defer func() {
			phone.Close()
			<-done
		}()
		_ = phone.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(phone)
		if _, err := r.ReadBytes('\n'); err != nil {
			t.Fatalf("no hello: %v", err)
		}
		b, _ := json.Marshal(m)
		if _, err := phone.Write(append(b, '\n')); err != nil {
			t.Fatalf("writing the request: %v", err)
		}
		answer, _ := r.ReadBytes('\n')
		var got proto.Msg
		if json.Unmarshal(answer, &got) != nil {
			return ""
		}
		return got.T + " " + got.Err
	}
	stranger, _ := proto.NewKey()
	pub := proto.PubB64(&stranger.PublicKey)
	connect := func(sid, phone string) proto.Msg {
		return proto.Msg{T: proto.TConnect, Sid: sid, D: mustMarshal(t, lanConnect{Phone: phone, Pub: pub, Name: "x\nlocal network: forged", Opts: "{}"})}
	}
	sid := "p0123456789abcdef01234567"

	// Not even the shape of a request: no answer, no line.
	forged := "0123456789abcdef\n2024/12/07 12:00:00 pairing: phone 0123 (x) ok=true"
	if got := knock(connect(sid, forged)); got != "" {
		t.Errorf("a phone id with a line in it: %q", got)
	}
	if got := knock(connect("p0123\n2024/12/07 forged", proto.IDOf(pub))); got != "" {
		t.Errorf("a session id with a line in it: %q", got)
	}
	if s := logged.String(); s != "" {
		t.Errorf("logged: %q", s)
	}

	// A phone that is not paired: refused each time, logged once.
	for i := 0; i < 3; i++ {
		if got := knock(connect(sid, proto.IDOf(pub))); got != "reject not-paired" {
			t.Errorf("knock %d: %q", i, got)
		}
	}
	if n := strings.Count(logged.String(), "\n"); n != 1 || !strings.Contains(logged.String(), "rejected unpaired phone "+proto.IDOf(pub)) {
		t.Errorf("logged %d lines: %q", n, logged.String())
	}
	if !ls.quiet("pipe") || ls.quiet("192.0.2.7") {
		t.Error("quiet does not go by address")
	}
}

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
