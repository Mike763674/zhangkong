//go:build windows

package win

import "testing"

func TestFirewallState(t *testing.T) {
	s := FirewallState()
	if s == "" {
		t.Fatal("no state")
	}
	t.Logf("this PC's firewall: %s", s)
}
