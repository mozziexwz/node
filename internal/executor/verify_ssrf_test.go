package executor

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func ssrfDomainConfig(host string, isIP bool, withUDP bool) []byte {
	ports := `[{"port":31234,"protocol":"TCP"}`
	if withUDP {
		ports += `,{"port":31234,"protocol":"UDP"}`
	}
	ports += `]`
	server := `{"ipAddress":"","domainName":"` + host + `","portBindings":` + ports + `}`
	if isIP {
		server = `{"ipAddress":"` + host + `","domainName":"","portBindings":` + ports + `}`
	}
	return []byte(`{"profiles":[{"profileName":"x","user":{"name":"u","password":"p"},"servers":[` + server + `]}],"activeProfile":"x"}`)
}

func TestVerifierDomainSSRFAndResolutionPinning(t *testing.T) {
	blockedCases := []struct {
		name string
		ips  []netip.Addr
	}{
		{"loopback_v4", []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"loopback_v6", []netip.Addr{netip.MustParseAddr("::1")}},
		{"rfc1918_10", []netip.Addr{netip.MustParseAddr("10.0.0.1")}},
		{"rfc1918_192", []netip.Addr{netip.MustParseAddr("192.168.1.1")}},
		{"metadata_link_local_v4", []netip.Addr{netip.MustParseAddr("169.254.169.254")}},
		{"link_local_v6", []netip.Addr{netip.MustParseAddr("fe80::1")}},
		{"ula_v6", []netip.Addr{netip.MustParseAddr("fc00::1")}},
		{"ipv4_mapped_loopback", []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}},
		{"mixed_public_and_loopback", []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}},
		{"mixed_v6_and_metadata", []netip.Addr{netip.MustParseAddr("2606:4700::1111"), netip.MustParseAddr("169.254.169.254")}},
	}

	cfg := ssrfDomainConfig("entry.example.com", false, true)
	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			var reachCalls, openCalls atomic.Int32
			v := &Verifier{
				Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
					return tc.ips, nil
				},
				Reach: func(context.Context, string) (net.Conn, error) {
					reachCalls.Add(1)
					return reachable(context.Background(), "")
				},
				Open: func(context.Context, TunnelProfile) (Tunnel, error) {
					openCalls.Add(1)
					return &fakeTunnel{probe: &fakeProbe{}}, nil
				},
			}
			rep := v.Verify(context.Background(), cfg, VerifyOptions{Mode: "log"})
			if rep.Code != VerifyUnavailable || VerifyBlocks(rep.Code) {
				t.Fatalf("Verify got %+v, want VerifyUnavailable (non-blocking)", rep)
			}
			if udp := v.ProbeUDP(context.Background(), cfg); udp != UDPNotTested {
				t.Fatalf("ProbeUDP got %q, want %q", udp, UDPNotTested)
			}
			if reachCalls.Load() != 0 || openCalls.Load() != 0 {
				t.Fatalf("expected 0 dial/open attempts on SSRF reject, got reach=%d open=%d", reachCalls.Load(), openCalls.Load())
			}
		})
	}
}

func TestVerifierDomainLookupFailureAndTimeout(t *testing.T) {
	cfg := ssrfDomainConfig("entry.example.com", false, true)
	cases := []struct {
		name   string
		lookup func(context.Context, string, string) ([]netip.Addr, error)
	}{
		{
			name: "dns_error",
			lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				return nil, errors.New("dns servfail")
			},
		},
		{
			name: "empty_answers",
			lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				return nil, nil
			},
		},
		{
			name: "dns_timeout",
			lookup: func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
				return nil, context.DeadlineExceeded
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reachCalls, openCalls atomic.Int32
			v := &Verifier{
				Lookup: tc.lookup,
				Reach: func(context.Context, string) (net.Conn, error) {
					reachCalls.Add(1)
					return reachable(context.Background(), "")
				},
				Open: func(context.Context, TunnelProfile) (Tunnel, error) {
					openCalls.Add(1)
					return &fakeTunnel{probe: &fakeProbe{}}, nil
				},
			}
			if rep := v.Verify(context.Background(), cfg, VerifyOptions{Mode: "log"}); rep.Code != VerifyEntryUnreachable {
				t.Fatalf("Verify got %+v, want %s", rep, VerifyEntryUnreachable)
			}
			if udp := v.ProbeUDP(context.Background(), cfg); udp != UDPNotTested {
				t.Fatalf("ProbeUDP got %q, want %q", udp, UDPNotTested)
			}
			if reachCalls.Load() != 0 || openCalls.Load() != 0 {
				t.Fatalf("expected 0 dial/open attempts on lookup failure, got reach=%d open=%d", reachCalls.Load(), openCalls.Load())
			}
		})
	}
}

func TestVerifierPinsPublicAddressesAgainstDNSRebindingAndLiteralBypass(t *testing.T) {
	// 1. Direct non-public literal IP fails before Reach/Open.
	var directReach, directOpen atomic.Int32
	vDirect := &Verifier{
		Reach: func(context.Context, string) (net.Conn, error) {
			directReach.Add(1)
			return nil, errors.New("should not dial")
		},
		Open: func(context.Context, TunnelProfile) (Tunnel, error) {
			directOpen.Add(1)
			return nil, errors.New("should not open")
		},
	}
	if rep := vDirect.Verify(context.Background(), ssrfDomainConfig("127.0.0.1", true, true), VerifyOptions{Mode: "log"}); rep.Code != VerifyUnavailable {
		t.Fatalf("non-public literal IP got %+v, want %s", rep, VerifyUnavailable)
	}
	if udp := vDirect.ProbeUDP(context.Background(), ssrfDomainConfig("127.0.0.1", true, true)); udp != UDPOff {
		t.Fatalf("non-public literal IP ProbeUDP got %q, want %q", udp, UDPOff)
	}
	if directReach.Load() != 0 || directOpen.Load() != 0 {
		t.Fatal("non-public literal IP triggered Reach or Open")
	}

	// 2. DNS rebinding protection: Verify resolves once, dials pinned IP literal, and Open receives pinned IP literal.
	for _, tc := range []struct {
		name string
		ip   string
		host string
	}{
		{"ipv4_public", "8.8.8.8", "8.8.8.8:31234"},
		{"ipv6_public", "2606:4700::1111", "[2606:4700::1111]:31234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lookupCalls atomic.Int32
			var reachAddr string
			var opened []TunnelProfile
			v := &Verifier{
				Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
					if lookupCalls.Add(1) == 1 {
						return []netip.Addr{netip.MustParseAddr(tc.ip)}, nil
					}
					// If queried a second time, return loopback to fail any rebinding bug.
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
				},
				Reach: func(_ context.Context, addr string) (net.Conn, error) {
					reachAddr = addr
					return reachedAt(tc.ip)(context.Background(), addr)
				},
				Open: func(_ context.Context, p TunnelProfile) (Tunnel, error) {
					opened = append(opened, p)
					return &fakeTunnel{probe: &fakeProbe{}}, nil
				},
			}
			cfg := ssrfDomainConfig("rebind.example.com", false, true)
			rep := v.Verify(context.Background(), cfg, VerifyOptions{Mode: "log"})
			if rep.Code != VerifyOK || rep.UDP != "reachable" {
				t.Fatalf("Verify got %+v", rep)
			}
			if lookupCalls.Load() != 1 {
				t.Fatalf("Lookup called %d times during Verify, want 1", lookupCalls.Load())
			}
			if reachAddr != tc.host {
				t.Fatalf("Reach received %q, want pinned %q", reachAddr, tc.host)
			}
			if len(opened) != 2 || opened[0].Host != tc.ip || opened[1].Host != tc.ip || strings.Contains(opened[0].Host, "example.com") {
				t.Fatalf("Open received unexpected profiles: %+v", opened)
			}
		})
	}

	// 3. Direct ProbeUDP resolves once and pins approved public IPv6/IPv4 literal.
	var udpOpened TunnelProfile
	vUDP := &Verifier{
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("2606:4700::1111")}, nil
		},
		Open: func(_ context.Context, p TunnelProfile) (Tunnel, error) {
			udpOpened = p
			return &fakeTunnel{probe: &fakeProbe{}}, nil
		},
	}
	if got := vUDP.ProbeUDP(context.Background(), ssrfDomainConfig("udp6.example.com", false, true)); got != "reachable" {
		t.Fatalf("ProbeUDP got %q, want reachable", got)
	}
	if udpOpened.Host != "2606:4700::1111" || udpOpened.Transport != "UDP" {
		t.Fatalf("ProbeUDP opened %+v, want pinned IPv6", udpOpened)
	}

	// 4. Custom Reach returning non-public RemoteAddr is rejected before Open.
	var badRemoteOpen atomic.Int32
	vBadRemote := &Verifier{
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
		Reach: reachedAt("127.0.0.1"),
		Open: func(context.Context, TunnelProfile) (Tunnel, error) {
			badRemoteOpen.Add(1)
			return &fakeTunnel{probe: &fakeProbe{}}, nil
		},
	}
	if rep := vBadRemote.Verify(context.Background(), ssrfDomainConfig("entry.example.com", false, false), VerifyOptions{Mode: "log"}); rep.Code != VerifyUnavailable {
		t.Fatalf("non-public RemoteAddr got %+v, want %s", rep, VerifyUnavailable)
	}
	if badRemoteOpen.Load() != 0 {
		t.Fatal("Open called despite non-public RemoteAddr")
	}
}
