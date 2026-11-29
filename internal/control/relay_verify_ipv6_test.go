package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/mozziexwz/node/internal/executor"
)

// A check that dials an IPv6 entry goes only to an executor that declared it
// can: older executors ran their tunnel client with IPv6 off and reported
// every IPv6 entry as tunnel_failed.
func TestIPv6EntryChecksNeedAnIPv6Executor(t *testing.T) {
	config := func(host string) []byte {
		raw, err := executor.RewriteClientConfig([]byte(relayTestConfig), host, 20000)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	needs := func(r executor.Request) bool {
		return slices.Contains(requiredCapabilities(r), executor.RelayVerifyIPv6Capability)
	}
	log := &executor.VerifyOptions{Mode: "log"}
	front := executor.SSH{Host: "2001:4860:4860::8844", Port: 22, User: "root", Password: "x"}
	for _, c := range []struct {
		name    string
		request executor.Request
		want    bool
	}{
		{"ipv6 route entry", executor.Request{Kind: "relay-verify", ClientConfig: config("2606:4700::1111"), Verify: log}, true},
		{"ipv4 route entry", executor.Request{Kind: "relay-verify", ClientConfig: config("8.8.4.4"), Verify: log}, false},
		{"named route entry", executor.Request{Kind: "relay-verify", ClientConfig: config("entry.example.com"), Verify: log}, false},
		{"checked ipv6 relay", executor.Request{Kind: "relay-code", SSH: executor.SSH{Host: "2606:4700::1111"}, Verify: log}, true},
		{"checked relay behind an ipv6 front", executor.Request{Kind: "relay-code", SSH: executor.SSH{Host: "8.8.4.4"}, Front: &front, Verify: log}, true},
		{"unchecked ipv6 relay", executor.Request{Kind: "relay", SSH: executor.SSH{Host: "2606:4700::1111"}}, false},
		{"checked ipv4 relay", executor.Request{Kind: "relay-code", SSH: executor.SSH{Host: "8.8.4.4"}, Verify: log}, false},
	} {
		if got := needs(c.request); got != c.want {
			t.Errorf("%s: needs IPv6 executor = %v, want %v", c.name, got, c.want)
		}
	}

	h := newRelayCodeHarness(t)
	h.verifyCapable(true)
	if _, err := h.service.VerifyRoute(context.Background(), h.friend.ID, config("2606:4700::1111"), executor.VerifyOptions{Mode: "log"}); err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Fatalf("IPv6 entry queued for an executor without IPv6: %v", err)
	}
	h.state(func(s *State) {
		if !h.service.hasExecutorFor(s, executor.Request{Kind: "relay-verify", ClientConfig: config("8.8.4.4"), Verify: log}) {
			t.Fatal("IPv4 entry no longer runs on a verifying executor")
		}
	})
	_ = h.app.Store.Update(func(s *State) error {
		record, _ := LoadDoc[ExecutorRecord](s, "executors", "executor-test")
		record.Capabilities = append(record.Capabilities, executor.RelayVerifyIPv6Capability)
		return SaveDoc(s, "executors", record.ID, record)
	})
	h.state(func(s *State) {
		if !h.service.hasExecutorFor(s, executor.Request{Kind: "relay-verify", ClientConfig: config("2606:4700::1111"), Verify: log}) {
			t.Fatal("IPv6 entry not accepted by an IPv6 executor")
		}
	})
}
