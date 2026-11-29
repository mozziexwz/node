package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// The entry admits only the front's registered address, so the front must
// reach it in its own address family: an IPv4 front sent to a dual-stack
// name that resolved to IPv6 would be cut off silently after connecting.
func TestFrontForwardsInItsOwnAddressFamily(t *testing.T) {
	f := newRelayV2Fixture(t)
	_ = f.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", f.agents[0].ID)
		agent.Addresses = []string{"8.8.8.8", "2001:4860:4860::8888"}
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	})
	cases := []struct {
		name, entry, front, want, err string
		configured                    []string
	}{
		{name: "named entry, ipv4 front", entry: "entry.example.com", front: "9.9.9.9", want: "8.8.8.8"},
		{name: "named entry, ipv6 front", entry: "entry.example.com", front: "2606:4700::1111", want: "2001:4860:4860::8888"},
		{name: "ipv6 entry, ipv4 front", entry: "2001:4860:4860::8888", front: "9.9.9.9", want: "8.8.8.8"},
		{name: "fitting entry kept", entry: "8.8.8.8", front: "9.9.9.9", want: "8.8.8.8"},
		{name: "configured entry preferred", entry: "entry.example.com", configured: []string{"entry.example.com", "1.0.0.1"}, front: "9.9.9.9", want: "1.0.0.1"},
	}
	for _, c := range cases {
		_ = f.app.Store.View(func(s *State) error {
			route, _ := LoadDoc[Route](s, "routes", "route")
			route.EntryAddresses = c.configured
			got, err := relayFrontForward(s, route, c.entry, c.front)
			if err != nil || got != c.want {
				t.Errorf("%s: %q %v, want %q", c.name, got, err, c.want)
			}
			return nil
		})
	}
	_ = f.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", f.agents[0].ID)
		agent.Address, agent.Addresses = "8.8.8.8", nil
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	})
	_ = f.app.Store.View(func(s *State) error {
		route, _ := LoadDoc[Route](s, "routes", "route")
		if got, err := relayFrontForward(s, route, "entry.example.com", "2606:4700::1111"); err == nil || !strings.Contains(err.Error(), "IPv6") {
			t.Errorf("IPv6 front to an IPv4-only entry: %q %v", got, err)
		}
		return nil
	})
}

// The executor is told the entry address in the front's family, and the
// front's result is held to it.
func TestFrontIsProvisionedToTheFittingEntryAddress(t *testing.T) {
	f := newRelayV2Fixture(t)
	f.ready(t)
	var rule UserRule
	_ = f.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", f.agents[0].ID)
		agent.Addresses = []string{"8.8.8.8", "2001:4860:4860::8888"}
		if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
			return err
		}
		rule, _ = LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
		rule.State, rule.EntryAddress, rule.EntryPort = "awaiting_front", "entry.example.com", rule.Segments[0].Runtime.ListenPort
		return SaveDoc(s, "user_rules", f.user.ID+":route", rule)
	})
	asked := make(chan string, 1)
	f.app.SetFrontProvisioner(func(_ context.Context, _ string, ssh executor.SSH, host string, port int, _ bool) (executor.Hop, error) {
		asked <- host
		return executor.Hop{FromHost: ssh.Host, FromPort: 30000, ToHost: host, ToPort: port}, nil
	})
	f.app.startRelayFront(rule, executor.SSH{Host: "2606:4700::1111"}, []byte(relayTestConfig))
	select {
	case host := <-asked:
		if host != "2001:4860:4860::8888" {
			t.Fatalf("IPv6 front sent to %s", host)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("front not provisioned")
	}
	f.app.relayWorkWG.Wait()
	current := f.rule(t, f.user.ID+":route")
	if current.State != "pending" || !current.HasFront || current.EntryAddress != "2606:4700::1111" || current.EntryPort != 30000 {
		t.Fatalf("rule after its front: state=%s front=%v entry=%s:%d", current.State, current.HasFront, current.EntryAddress, current.EntryPort)
	}
}
