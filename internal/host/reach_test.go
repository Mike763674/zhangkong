//go:build windows

package host

import (
	"net"
	"testing"
)

func TestReachVerdict(t *testing.T) {
	local := net.ParseIP("2001:db8:a:1::10")
	outside := net.ParseIP("2001:db8:b:2::5678")
	inside := net.ParseIP("2001:db8:a:1:1111:2222:3333:4444")
	ok := &reachReply{"ok", "ok", "cellular"}
	blocked := &reachReply{"timeout", "no answer", "cellular"}
	refused := &reachReply{"failed to connect to /2001:db8:a:1::10 (port 50001): connect failed: ECONNREFUSED (Connection refused)", "no answer", "cellular"}
	noRoute := &reachReply{"failed to connect: connect failed: ENETUNREACH (Network is unreachable)", "sendto failed: ENETUNREACH (Network is unreachable)", "other"}
	for _, c := range []struct {
		name  string
		from  []net.IP
		reply *reachReply
		want  string
	}{
		{"the word arrived from outside", []net.IP{outside}, ok, "open"},
		{"it arrived although the phone gave up waiting", []net.IP{outside}, blocked, "open"},
		{"nothing arrived, the phone timed out", nil, blocked, "closed"},
		{"nothing arrived, the phone was refused (a router that says no)", nil, refused, "closed"},
		{"the phone was at home after all", []net.IP{inside}, ok, "unknown"},
		{"the phone has no IPv6", nil, noRoute, "unknown"},
		{"the phone said nothing", nil, nil, "unknown"},
	} {
		if got, note := reachVerdict(local, c.from, c.reply); got != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, got, note, c.want)
		}
	}
	if !globalV6(local) || globalV6(net.ParseIP("192.168.1.10")) || globalV6(net.ParseIP("fe80::1")) || globalV6(net.ParseIP("fd00::1")) {
		t.Error("globalV6 takes the wrong addresses")
	}
}

func TestLogSafe(t *testing.T) {
	if got := logSafe("a\nb\x00c\x7fd", 100); got != "a b c d" {
		t.Errorf("%q", got)
	}
	if got := logSafe("一二三四五六", 4); got != "一二三四" {
		t.Errorf("%q", got)
	}
	// Unicode's own line breaks, and marks that show text the other way round.
	u := func(r rune) string { return string(r) }
	if got := logSafe("a"+u(0x85)+"b"+u(0x2028)+"c"+u(0x2029)+"d"+u(0x202e)+"e"+u(0x2066)+"f"+u(0x200f)+"g\r", 100); got != "a b c d e f g " {
		t.Errorf("%q", got)
	}
	if got := logSafe("ok: 测试 ✓ é", 100); got != "ok: 测试 ✓ é" {
		t.Errorf("%q", got)
	}
}
