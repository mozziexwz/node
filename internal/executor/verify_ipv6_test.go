package executor

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"sync"
	"testing"
)

// The check's tunnel client must be able to dial an IPv6 relay entry: with
// IPv6 switched off mihomo refuses every IPv6 address before trying, and
// every check of an IPv6 entry failed as tunnel_failed.
func TestMihomoVerifyConfigDialsIPv6(t *testing.T) {
	raw, err := mihomoVerifyConfig(TunnelProfile{Host: "2001:db8::7", Port: 31234, Username: "u", Password: "p", Transport: "UDP", TrafficPattern: "IgIQAQ=="}, 40000)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		IPv6      bool `json:"ipv6"`
		AllowLAN  bool `json:"allow-lan"`
		Listeners []struct {
			Listen string `json:"listen"`
			Port   int    `json:"port"`
			UDP    bool   `json:"udp"`
		} `json:"listeners"`
		Proxies []map[string]any `json:"proxies"`
		Rules   []string         `json:"rules"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if !config.IPv6 || config.AllowLAN {
		t.Fatalf("ipv6=%v allow-lan=%v", config.IPv6, config.AllowLAN)
	}
	if len(config.Listeners) != 1 || config.Listeners[0].Listen != "127.0.0.1" || config.Listeners[0].Port != 40000 || config.Listeners[0].UDP {
		t.Fatalf("listener %+v", config.Listeners)
	}
	if len(config.Proxies) != 1 {
		t.Fatalf("proxies %+v", config.Proxies)
	}
	proxy := config.Proxies[0]
	if proxy["server"] != "2001:db8::7" || proxy["port"] != float64(31234) || proxy["transport"] != "UDP" || proxy["traffic-pattern"] != "IgIQAQ==" {
		t.Fatalf("proxy %+v", proxy)
	}
	if len(config.Rules) != 1 || config.Rules[0] != "MATCH,verify" {
		t.Fatalf("rules %v", config.Rules)
	}
	raw, _ = mihomoVerifyConfig(TunnelProfile{Host: "8.8.8.8", Port: 1}, 1)
	_ = json.Unmarshal(raw, &config)
	if config.Proxies[0]["transport"] != "TCP" {
		t.Fatalf("default transport %+v", config.Proxies[0])
	}
}

// reachedConn is a reached entry that reports the address it was reached at.
type reachedConn struct {
	net.Conn
	remote net.Addr
}

func (c reachedConn) RemoteAddr() net.Addr { return c.remote }

func reachedAt(ip string) func(context.Context, string) (net.Conn, error) {
	return func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		server.Close()
		return reachedConn{Conn: client, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 31234}}, nil
	}
}

// The tunnel goes to the address the TCP check reached, for TCP and UDP
// alike, so mihomo never resolves a name of its own and both steps use one
// address family.
func TestVerifyTunnelsToTheReachedAddress(t *testing.T) {
	for _, c := range []struct {
		name, entry, reached string
	}{
		{"ipv6 entry", "2606:4700::1111", "2606:4700::1111"},
		{"ipv4 entry", "8.8.8.8", "8.8.8.8"},
		{"name resolved to ipv6", "entry.example.com", "2606:4700::1111"},
		{"name resolved to ipv4", "entry.example.com", "1.0.0.1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			config, err := RewriteClientConfig(verifyConfig(t, ""), c.entry, 31234)
			if err == nil {
				config, err = WithUDPBinding(config)
			}
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var opened []TunnelProfile
			v := &Verifier{
				Reach: reachedAt(c.reached),
				Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr(c.reached)}, nil
				},
				Open: func(_ context.Context, p TunnelProfile) (Tunnel, error) {
				mu.Lock()
				opened = append(opened, p)
				mu.Unlock()
				return &fakeTunnel{probe: &fakeProbe{}}, nil
			}}
			report := v.Verify(context.Background(), config, VerifyOptions{Mode: "log"})
			if report.Code != VerifyOK || report.UDP != "reachable" {
				t.Fatalf("report %+v", report)
			}
			if len(opened) != 2 || opened[0].Transport == "UDP" || opened[1].Transport != "UDP" {
				t.Fatalf("tunnels %+v", opened)
			}
			for _, p := range opened {
				if p.Host != c.reached || p.Port != 31234 {
					t.Fatalf("tunnel to %s:%d, reached %s", p.Host, p.Port, c.reached)
				}
			}
		})
	}
}

// A front forwards to the paid-route entry in its own address family: the
// entry admits it only from its registered address.
func TestFrontTargetNameResolvesInTheFrontsFamily(t *testing.T) {
	saved := lookupNetIP
	defer func() { lookupNetIP = saved }()
	lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:4860:4860::8888"), netip.MustParseAddr("8.8.8.8")}, nil
	}
	for like, want := range map[string]string{"9.9.9.9": "8.8.8.8", "2606:4700::1111": "2001:4860:4860::8888", "": "2001:4860:4860::8888"} {
		if got, err := resolvePublicTargetLike(context.Background(), "entry.example.com", like); err != nil || got != want {
			t.Errorf("front %q: %s %v, want %s", like, got, err, want)
		}
	}
	// An address is used as given, whatever the front.
	if got, err := resolvePublicTargetLike(context.Background(), "2001:4860:4860::8888", "9.9.9.9"); err != nil || got != "2001:4860:4860::8888" {
		t.Fatalf("literal: %s %v", got, err)
	}
	lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")}, nil
	}
	if _, err := resolvePublicTargetLike(context.Background(), "entry.example.com", "9.9.9.9"); err == nil {
		t.Fatal("a name with an internal address accepted")
	}
}

// A relay to a dual-stack node name forwards in the relay server's own
// family: an IPv4 relay must not be given the node's IPv6 address.
func TestRelayTargetNameResolvesInTheRelaysFamily(t *testing.T) {
	saved := lookupNetIP
	defer func() { lookupNetIP = saved }()
	lookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:4860:4860::8888"), netip.MustParseAddr("8.8.8.8")}, nil
	}
	info, err := ParseClientConfig([]byte(sampleConfig))
	if err != nil {
		t.Fatal(err)
	}
	config, err := RewriteClientConfig([]byte(sampleConfig), "node.example.com", info.TargetPort)
	if err != nil {
		t.Fatal(err)
	}
	remote := relayRemote()
	out := verifyingEngine(remote, nil).Execute(context.Background(), Job{ID: "famjob", Request: Request{Kind: "relay", SSH: testSSH("1.1.1.1"), ClientConfig: config}})
	if out.State != "succeeded" {
		t.Fatalf("relay: %+v", out)
	}
	if scriptsFor(remote, "1.1.1.1", encodedAssignment("target_host", "8.8.8.8")) != 1 {
		t.Fatal("IPv4 relay was not given the node's IPv4 address")
	}
}
