package main

import (
	"errors"
	"net"
	"testing"

	"github.com/pion/turn/v5"
)

// sentTo records where a relay's packets went.
type sentTo struct {
	net.PacketConn
	to []string
}

func (s *sentTo) WriteTo(p []byte, a net.Addr) (int, error) {
	s.to = append(s.to, a.String())
	return len(p), nil
}

func TestRelaysUDPOnly(t *testing.T) {
	g := udpRelays{}
	if _, _, err := g.AllocateListener(turn.AllocateListenerConfig{}); !errors.Is(err, errNoTCPRelays) {
		t.Errorf("a TCP relay listener: %v", err)
	}
	if _, err := g.AllocateConn(turn.AllocateConnConfig{}); !errors.Is(err, errNoTCPRelays) {
		t.Errorf("a TCP relay connection: %v", err)
	}
}

// The TURN server checks its relay generator as it starts (and stops the
// server when the check fails): the wrapper passes the check on to the
// generator it wraps.
func TestRelaysValidate(t *testing.T) {
	g := udpRelays{RelayAddressGenerator: &turn.RelayAddressGeneratorPortRange{
		RelayAddress: net.ParseIP("203.0.113.5"), Address: "0.0.0.0", MinPort: 49160, MaxPort: 49200,
	}}
	if err := g.Validate(); err != nil {
		t.Fatalf("a configured generator: %v", err)
	}
	if err := (udpRelays{RelayAddressGenerator: &turn.RelayAddressGeneratorPortRange{Address: "0.0.0.0"}}).Validate(); err == nil {
		t.Fatal("a generator without its ports and address passed")
	}
}

func TestRelayNotToSelf(t *testing.T) {
	const self = "203.0.113.5"
	rec := &sentTo{}
	g := selfGuard{PacketConn: rec, self: net.ParseIP(self), min: 49160, max: 49200}
	udp := func(ip string, port int) net.Addr { return &net.UDPAddr{IP: net.ParseIP(ip), Port: port} }
	for _, c := range []struct {
		to   net.Addr
		sent bool
	}{
		{udp(self, 49160), true}, // another relay here
		{udp(self, 49200), true},
		{udp("::ffff:"+self, 49181), true},
		{udp(self, 3478), false}, // the server's own TURN port
		{udp(self, 53), false},
		{udp(self, 49159), false},
		{udp(self, 49201), false},
		{udp("::ffff:"+self, 3478), false},
		{udp("198.51.100.7", 3478), true}, // anyone else, any port
		{udp("198.51.100.7", 53), true},
	} {
		rec.to = nil
		n, err := g.WriteTo([]byte("data"), c.to)
		if n != 4 || err != nil {
			t.Errorf("to %v: %d, %v", c.to, n, err)
		}
		if sent := len(rec.to) == 1; sent != c.sent {
			t.Errorf("to %v: sent %v, want %v", c.to, sent, c.sent)
		}
	}
}
