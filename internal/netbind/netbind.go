// Package netbind pins the host's traffic to the physical network adapter.
//
// A PC may run a VPN or a proxy in TUN mode that captures every connection.
// Sockets bound to the physical adapter's own addresses leave through that
// adapter instead, so the host talks to the phone and the server directly
// without changing that program's configuration.
package netbind

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// Parts of the names of adapters that are not the physical one (in the
// order of the alphabet: any of them makes an adapter virtual).
var virtualNames = []string{"bluetooth", "clash", "docker", "hamachi", "loopback", "meta", "npcap", "radmin",
	"tailscale", "tap", "tun", "vethernet", "virtualbox", "vmware", "vpn", "wintun", "wireguard", "wsl", "zerotier"}

// Iface is the chosen physical adapter and its addresses.
type Iface struct {
	Name string
	V4   net.IP // private IPv4 behind the home router
	V6   net.IP // a global IPv6 address, if any
}

func isVirtual(name string) bool {
	n := strings.ToLower(name)
	for _, v := range virtualNames {
		if strings.Contains(n, v) {
			return true
		}
	}
	return false
}

// Find picks the physical adapter. If name is not empty, that adapter is used.
func Find(name string) (Iface, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return Iface{}, err
	}
	for _, it := range ifs {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		if name != "" && it.Name != name {
			continue
		}
		if name == "" && isVirtual(it.Name) {
			continue
		}
		addrs, err := it.Addrs()
		if err != nil {
			continue
		}
		var res Iface
		res.Name = it.Name
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipn.IP
			if v4 := ip.To4(); v4 != nil {
				if res.V4 == nil && (v4.IsPrivate() || name != "") {
					res.V4 = v4
				}
			} else if res.V6 == nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
				res.V6 = ip
			}
		}
		if res.V4 != nil || res.V6 != nil {
			return res, nil
		}
	}
	return Iface{}, errors.New("no physical network adapter found")
}

// Names reports whether an interface name belongs to the chosen adapter
// (for pion's interface filter).
func (f Iface) Keep(name string) bool { return name == f.Name }

func (f Iface) localFor(remote net.IP) net.IP {
	if remote != nil && remote.To4() == nil {
		return f.V6
	}
	return f.V4
}

// DialContext dials TCP from the physical adapter.
func (f Iface) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if ip := f.localFor(net.ParseIP(host)); ip != nil {
		d.LocalAddr = &net.TCPAddr{IP: ip}
	}
	return d.DialContext(ctx, network, addr)
}

// Net is a pion transport.Net that binds unspecified local addresses to the
// physical adapter.
type Net struct {
	*stdnet.Net
	f Iface
}

// NewNet wraps the standard network for pion.
func NewNet(f Iface) (*Net, error) {
	n, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &Net{Net: n, f: f}, nil
}

func (n *Net) pick(network string, ip net.IP) net.IP {
	if ip != nil && !ip.IsUnspecified() {
		return ip
	}
	if strings.HasSuffix(network, "6") {
		return n.f.V6
	}
	return n.f.V4
}

func (n *Net) ListenPacket(network, address string) (net.PacketConn, error) {
	host, port, err := net.SplitHostPort(address)
	if err == nil {
		if ip := n.pick(network, net.ParseIP(host)); ip != nil {
			address = net.JoinHostPort(ip.String(), port)
		}
	}
	return n.Net.ListenPacket(network, address)
}

func (n *Net) ListenUDP(network string, laddr *net.UDPAddr) (transport.UDPConn, error) {
	if laddr == nil {
		laddr = &net.UDPAddr{}
	}
	if ip := n.pick(network, laddr.IP); ip != nil {
		laddr = &net.UDPAddr{IP: ip, Port: laddr.Port}
	}
	return n.Net.ListenUDP(network, laddr)
}

func (n *Net) DialUDP(network string, laddr, raddr *net.UDPAddr) (transport.UDPConn, error) {
	if laddr == nil && raddr != nil {
		if ip := n.f.localFor(raddr.IP); ip != nil {
			laddr = &net.UDPAddr{IP: ip}
		}
	}
	return n.Net.DialUDP(network, laddr, raddr)
}

func (n *Net) DialTCP(network string, laddr, raddr *net.TCPAddr) (transport.TCPConn, error) {
	if laddr == nil && raddr != nil {
		if ip := n.f.localFor(raddr.IP); ip != nil {
			laddr = &net.TCPAddr{IP: ip}
		}
	}
	return n.Net.DialTCP(network, laddr, raddr)
}

func (n *Net) Dial(network, address string) (net.Conn, error) {
	return n.f.DialContext(context.Background(), network, address)
}
