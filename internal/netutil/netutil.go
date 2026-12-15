// Package netutil finds the LAN addresses a tablet can use to reach this PC.
package netutil

import (
	"net"
	"sort"
	"strings"
)

// virtualPrefixes are interface names that are never the Wi-Fi/LAN the
// tablet is on (Docker, VMs, VPN tunnels, ...).
var virtualPrefixes = []string{"lo", "docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "cni", "flannel", "podman", "lxc", "lxd", "tun", "wg", "zt"}

// IsVirtual reports whether an interface name looks like a virtual one.
func IsVirtual(name string) bool {
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Addr is a candidate LAN address.
type Addr struct {
	IP        net.IP
	Interface string
}

// LANAddrs returns IPv4 addresses on up, non-virtual interfaces, most
// likely LAN first (192.168/16, then 10/8, then 172.16/12, then others).
func LANAddrs() []Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []Addr
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || IsVirtual(ifc.Name) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, Addr{IP: ip4, Interface: ifc.Name})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].IP) < rank(out[j].IP) })
	return out
}

func rank(ip net.IP) int {
	switch {
	case ip[0] == 192 && ip[1] == 168:
		return 0
	case ip[0] == 10:
		return 1
	case ip[0] == 172 && ip[1]&0xf0 == 16:
		return 2
	default:
		return 3
	}
}
