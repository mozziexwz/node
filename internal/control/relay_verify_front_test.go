package control

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// frontRule makes the fixture's rule one with a customer front: its stored
// configuration leads to the front, and the route entry admits only the front.
func (f *relayV2Fixture) frontRule(t *testing.T, check *RuleVerify) string {
	t.Helper()
	key := f.verifiedRule(t, check)
	if err := f.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", key)
		config, err := executor.RewriteClientConfig([]byte(relayTestConfig), "9.9.9.9", 30000)
		if err != nil {
			return err
		}
		if rule.SealedConfig, err = f.app.Seal(config); err != nil {
			return err
		}
		rule.HasFront, rule.EntryAddress, rule.EntryPort = true, "9.9.9.9", 30000
		return SaveDoc(s, "user_rules", key, rule)
	}); err != nil {
		t.Fatal(err)
	}
	return key
}

// exitAnswers makes the route exit's TCP check of the node answer as given,
// recording the targets it was asked about.
func (f *relayV2Fixture) exitAnswers(answer string) *[]string {
	var mu sync.Mutex
	asked := &[]string{}
	f.app.relayVerify.exitProbe = func(_ context.Context, _ string, target string) string {
		mu.Lock()
		defer mu.Unlock()
		*asked = append(*asked, target)
		return answer
	}
	return asked
}

func (f *relayV2Fixture) audits(t *testing.T, action string) int {
	t.Helper()
	n := 0
	_ = f.app.Store.View(func(s *State) error {
		for _, entry := range ListDocs[map[string]any](s, "commerce_audit") {
			if entry["action"] == action {
				n++
			}
		}
		return nil
	})
	return n
}

func setDonation(t *testing.T, f *relayV2Fixture, mode string) {
	t.Helper()
	_ = f.app.Store.Update(func(s *State) error {
		v := relayVerifySettings(s)
		v.Donation = mode
		s.Settings["relayVerify"] = v
		return nil
	})
}

// A rule with a customer front is checked at its node, not through the front:
// a domestic front with an allowlist, or a congested border, must not fail a
// working node. The node's last UDP result stays, since a direct check has
// no relay UDP to try.
func TestFrontRuleIsCheckedAtTheNode(t *testing.T) {
	f := newRelayV2Fixture(t)
	f.ready(t)
	stub := &stubRouteVerifier{}
	f.app.SetRouteVerifier(stub.verify)
	asked := f.exitAnswers("reachable")
	key := f.frontRule(t, &RuleVerify{State: "unchecked", UDP: "reachable"})
	f.runVerify(t, key)
	rule := f.rule(t, key)
	if len(stub.configs) != 1 || stub.configs[0].TargetHost != "1.1.1.1" || stub.configs[0].TargetPort != 443 {
		t.Fatalf("checked %+v instead of the node", stub.configs)
	}
	if rule.Verify.State != "ok" || rule.Verify.UDP != "reachable" {
		t.Fatalf("after a direct pass: %+v", rule.Verify)
	}
	if len(*asked) != 0 {
		t.Fatal("exit asked about a node that passed")
	}
}

// At the node, an unreachable entry is the node: the exit tells a stopped
// node apart from one that took no connection from the executor, and a front
// rule then falls back to the way through its front.
func TestDirectCheckOfAnUnreachableNode(t *testing.T) {
	cases := []struct {
		name      string
		front     bool
		exit      string
		codes     []string
		wantCode  string
		wantHosts []string
		frontDown bool
	}{
		{"stopped node", true, "unreachable", []string{executor.VerifyEntryUnreachable}, executor.VerifyTargetDown, []string{"1.1.1.1"}, false},
		{"node refuses the executor", true, "reachable", []string{executor.VerifyEntryUnreachable, executor.VerifyOK}, executor.VerifyOK, []string{"1.1.1.1", "9.9.9.9"}, false},
		{"exit cannot tell", true, "unknown", []string{executor.VerifyEntryUnreachable, executor.VerifyOK}, executor.VerifyOK, []string{"1.1.1.1", "9.9.9.9"}, false},
		{"front unreachable too", true, "reachable", []string{executor.VerifyEntryUnreachable, executor.VerifyEntryUnreachable}, executor.VerifyEntryUnreachable, []string{"1.1.1.1", "9.9.9.9"}, true},
		{"paused node refuses the executor", false, "reachable", []string{executor.VerifyEntryUnreachable}, executor.VerifyUnavailable, []string{"1.1.1.1"}, false},
		{"paused node, exit cannot tell", false, "unknown", []string{executor.VerifyEntryUnreachable}, executor.VerifyUnavailable, []string{"1.1.1.1"}, false},
		{"paused node stopped", false, "unreachable", []string{executor.VerifyEntryUnreachable}, executor.VerifyTargetDown, []string{"1.1.1.1"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRelayV2Fixture(t)
			f.ready(t)
			stub := &stubRouteVerifier{codes: c.codes}
			f.app.SetRouteVerifier(stub.verify)
			asked := f.exitAnswers(c.exit)
			var key string
			if c.front {
				key = f.frontRule(t, &RuleVerify{State: "ok", PassedAt: 1})
			} else {
				// Only an enforced policy keeps a verification pause.
				setDonation(t, f, "enforce")
				key = f.verifiedRule(t, &RuleVerify{State: "paused", PausedAt: time.Now().UnixMilli(), FailedSince: 1})
				_ = f.app.Store.Update(func(s *State) error {
					rule, _ := LoadDoc[UserRule](s, "user_rules", key)
					rule.State = "paused"
					return SaveDoc(s, "user_rules", key, rule)
				})
			}
			f.runVerify(t, key)
			rule := f.rule(t, key)
			if rule.Verify.Code != c.wantCode {
				t.Fatalf("code %s, want %s", rule.Verify.Code, c.wantCode)
			}
			if len(stub.configs) != len(c.wantHosts) {
				t.Fatalf("checked %+v, want %v", stub.configs, c.wantHosts)
			}
			for i, host := range c.wantHosts {
				if stub.configs[i].TargetHost != host {
					t.Fatalf("check %d went to %s, want %s", i, stub.configs[i].TargetHost, host)
				}
			}
			if len(*asked) != 1 || (*asked)[0] != "1.1.1.1:443" {
				t.Fatalf("exit asked about %v", *asked)
			}
			if n := f.audits(t, "relay.verify.route_problem"); n != 0 {
				t.Fatalf("a node or front problem reported as a route problem %d times", n)
			}
			if n := f.audits(t, "relay.verify.front_unreachable"); (n == 1) != c.frontDown {
				t.Fatalf("front_unreachable audits: %d", n)
			}
			if c.wantCode == executor.VerifyOK && rule.Verify.State != "ok" {
				t.Fatalf("passing through the front: %+v", rule.Verify)
			}
			if !c.front && rule.State != "paused" {
				t.Fatalf("paused rule resumed without passing: %s", rule.State)
			}
		})
	}
}

// Through the route entry nothing changes: a failed tunnel to a node the exit
// cannot reach is target_down, asked about the check's own target.
func TestEntryCheckAsksTheExitAboutItsTarget(t *testing.T) {
	f := newRelayV2Fixture(t)
	f.ready(t)
	stub := &stubRouteVerifier{codes: []string{executor.VerifyTunnelFailed}}
	f.app.SetRouteVerifier(stub.verify)
	asked := f.exitAnswers("unreachable")
	key := f.verifiedRule(t, &RuleVerify{State: "ok", PassedAt: 1})
	f.runVerify(t, key)
	if len(stub.configs) != 1 || stub.configs[0].TargetHost != f.agents[0].Address {
		t.Fatalf("checked %+v instead of the entry", stub.configs)
	}
	if rule := f.rule(t, key); rule.Verify.Code != executor.VerifyTargetDown || rule.Verify.State != "ok" {
		t.Fatalf("after tunnel failure to a stopped node: %+v", rule.Verify)
	}
	if len(*asked) != 1 || (*asked)[0] != "1.1.1.1:443" {
		t.Fatalf("exit asked about %v", *asked)
	}
}

// A name resolves to several targets and the relay forwards to each in turn;
// a direct check must not always pick the same one.
func TestDirectCheckTargetIsChosenAtRandom(t *testing.T) {
	rule := UserRule{TargetPort: 443, Segments: []RelaySegment{{}, {}}}
	rule.Segments[1].Runtime.Targets = []string{"8.8.8.8:443", "1.1.1.1:443", "10.0.0.1:443", "1.0.0.1:80", "bad"}
	if got := relayVerifyTargets(rule); len(got) != 2 || got[0] != "1.1.1.1:443" || got[1] != "8.8.8.8:443" {
		t.Fatalf("targets %v", got)
	}
	if target, err := relayDiagnosticTarget(rule); err != nil || target != "1.1.1.1:443" {
		t.Fatalf("diagnostic target %s %v", target, err)
	}
	seen := map[string]int{}
	for i := 0; i < 64; i++ {
		seen[relayVerifyTarget(rule)]++
	}
	if len(seen) != 2 || seen["1.1.1.1:443"] == 0 || seen["8.8.8.8:443"] == 0 {
		t.Fatalf("picked %v", seen)
	}
	if relayVerifyTarget(UserRule{TargetPort: 443}) != "" {
		t.Fatal("target for a rule without segments")
	}
}
