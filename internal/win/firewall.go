//go:build windows

package win

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

// FirewallState says whether this PC's own firewall (Windows Defender
// Firewall) is on: "on", "off", or which of its three profiles are (a
// policy's setting goes before the local one). Read only.
func FirewallState() string {
	profiles := []struct{ name, key string }{{"domain", "DomainProfile"}, {"private", "StandardProfile"}, {"public", "PublicProfile"}}
	on := 0
	var parts []string
	for _, p := range profiles {
		state := "unknown"
		for _, base := range []string{
			`SOFTWARE\Policies\Microsoft\WindowsFirewall\` + p.key,
			`SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy\` + p.key,
		} {
			k, err := registry.OpenKey(registry.LOCAL_MACHINE, base, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			v, _, err := k.GetIntegerValue("EnableFirewall")
			k.Close()
			if err != nil {
				continue
			}
			if v != 0 {
				state = "on"
				on++
			} else {
				state = "off"
			}
			break
		}
		parts = append(parts, p.name+" "+state)
	}
	switch {
	case on == len(profiles):
		return "on"
	case on == 0 && !strings.Contains(strings.Join(parts, ","), "unknown"):
		return "off"
	}
	return strings.Join(parts, ", ")
}
