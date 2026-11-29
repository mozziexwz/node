package executor

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// IPv6 relay entries. Executors before this capability ran mihomo with IPv6
// switched off, so every check of an IPv6 entry failed as tunnel_failed, and an
// executor without an IPv6 route cannot reach such an entry at all. A check
// that dials an IPv6 address therefore goes only to an executor declaring
// this; while none is online the check simply has no result (unavailable).
const (
	RelayVerifyIPv6Capability = "relay_verify_ipv6_v1"
	RelayVerifyIPv6Header     = "X-MSBOOST-Relay-Verify-IPv6"
)

// VerifyNeedsIPv6 reports whether a request's check dials an IPv6 address:
// for relay-verify the configuration's entry; for a customer relay with a
// check the relay server, and its front too, which older executors checked
// through and which every executor has to reach over SSH anyway. A name is
// never resolved here: an entry given as a name does not count.
func VerifyNeedsIPv6(r Request) bool {
	var hosts []string
	switch {
	case r.Kind == "relay-verify":
		if info, err := ParseClientConfig(r.ClientConfig); err == nil {
			hosts = append(hosts, info.TargetHost)
		}
	case r.Verify != nil:
		hosts = append(hosts, r.SSH.Host)
		if r.Front != nil {
			hosts = append(hosts, r.Front.Host)
		}
	}
	for _, host := range hosts {
		if addr, err := netip.ParseAddr(host); err == nil && addr.Unmap().Is6() {
			return true
		}
	}
	return false
}

var ipv6Route struct {
	sync.Mutex
	checked time.Time
	ok      bool
}

// ipv6RouteProbe is the address whose route is looked up. Connecting a UDP
// socket only selects a route and a source address; nothing is sent to it.
var ipv6RouteProbe = "[2001:4860:4860::8888]:53"

// hasIPv6Route reports whether this host can send to the IPv6 internet from a
// global address, checked at most once a minute.
func hasIPv6Route() bool {
	ipv6Route.Lock()
	defer ipv6Route.Unlock()
	if !ipv6Route.checked.IsZero() && time.Since(ipv6Route.checked) < time.Minute {
		return ipv6Route.ok
	}
	ipv6Route.checked, ipv6Route.ok = time.Now(), false
	conn, err := net.Dial("udp6", ipv6RouteProbe)
	if err != nil {
		return false
	}
	defer conn.Close()
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	ipv6Route.ok = ok && local.IP.To4() == nil && local.IP.IsGlobalUnicast() && !local.IP.IsPrivate()
	return ipv6Route.ok
}
