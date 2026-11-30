package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

const frontSourceHost = "9.9.9.9"

var frontSourceAdmin = &User{ID: "manager", Role: "admin", Status: "active"}

// putFrontSwitch saves the fixture route as the route editor does. A nil
// switch is omitted, as an editor from before the switch existed sends it.
func (f *relayV2Fixture) putFrontSwitch(user *User, routeID string, allowAny *bool) *httptest.ResponseRecorder {
	payload := map[string]any{
		"name": "Test IX", "entryAgentId": f.agents[0].ID, "enabled": true, "rateMbps": 5,
		"exit": RouteStage{AgentIDs: []string{f.agents[1].ID}, Protocol: "tcp", Strategy: "round"},
	}
	if allowAny != nil {
		payload["allowAnyFrontSource"] = *allowAny
	}
	return commerceTestRequest(f.mux, user, http.MethodPut, "/api/admin/routes/"+routeID, payload)
}

func (f *relayV2Fixture) frontSwitch(t *testing.T, routeID string, allowAny bool) {
	t.Helper()
	if w := f.putFrontSwitch(frontSourceAdmin, routeID, &allowAny); w.Code != http.StatusOK {
		t.Fatalf("save route %s: %d %s", routeID, w.Code, w.Body.String())
	}
}

func (f *relayV2Fixture) editRule(t *testing.T, key string, edit func(*UserRule)) {
	t.Helper()
	if err := f.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", key)
		edit(&rule)
		return SaveDoc(s, "user_rules", key, rule)
	}); err != nil {
		t.Fatal(err)
	}
}

// frontSourceFixture deploys the fixture rule behind a customer front, as it
// was created with the switch off. An empty frontHost is a rule created
// before FrontHost was recorded.
func frontSourceFixture(t *testing.T, frontHost string) (*relayV2Fixture, string, []relayruntime.V2Command) {
	t.Helper()
	f := newRelayV2Fixture(t)
	key := f.user.ID + ":route"
	f.editRule(t, key, func(rule *UserRule) {
		rule.HasFront, rule.EntryAddress, rule.EntryPort, rule.FrontHost = true, frontSourceHost, 30000, frontHost
		rule.Segments[0].Runtime.AllowedSources = []string{frontSourceHost}
		rule.Segments[1].Runtime.AllowedSources = []string{f.agents[0].Address}
	})
	commands := f.ready(t)
	if rule := f.rule(t, key); rule.State != "active" || !slices.Equal(commands[0].Rule.AllowedSources, []string{frontSourceHost}) {
		t.Fatalf("front rule not deployed: %s %v", rule.State, commands[0].Rule.AllowedSources)
	}
	return f, key, commands
}

func TestRelayFrontSourceSwitchIsAdminOnlyAndHidden(t *testing.T) {
	f, key, _ := frontSourceFixture(t, frontSourceHost)
	on := true
	if w := f.putFrontSwitch(f.user, "route", &on); w.Code != http.StatusForbidden {
		t.Fatalf("member saved the route: %d", w.Code)
	}
	if rule := f.rule(t, key); len(rule.Segments[0].Runtime.AllowedSources) != 1 {
		t.Fatal("a refused save changed the entry")
	}
	f.frontSwitch(t, "route", true)
	f.frontSwitch(t, "route", true) // unchanged: not another change
	if n := f.audits(t, "relay_route.front_sources"); n != 1 {
		t.Fatalf("switch changes audited %d times", n)
	}
	w := commerceTestRequest(f.mux, f.user, http.MethodGet, "/api/routes", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"route"`) || strings.Contains(w.Body.String(), "allowAnyFrontSource") {
		t.Fatalf("customer route list: %d %s", w.Code, w.Body.String())
	}
	if w := commerceTestRequest(f.mux, frontSourceAdmin, http.MethodGet, "/api/admin/routes", nil); !strings.Contains(w.Body.String(), `"allowAnyFrontSource":true`) {
		t.Fatal("administrator cannot see the switch")
	}
	w = commerceTestRequest(f.mux, f.user, http.MethodGet, "/api/user/rules", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), f.ruleID) || strings.Contains(w.Body.String(), "frontHost") || strings.Contains(w.Body.String(), frontSourceHost) {
		t.Fatalf("customer rule list: %d %s", w.Code, w.Body.String())
	}
	if view := managementRules(t, f.mux, frontSourceAdmin, "/api/admin/user-rules")[0]; view.FrontHost != frontSourceHost {
		t.Fatal("administrator cannot see the registered front")
	}
}

func TestRelayFrontSourceSwitchReissuesOnlyTheEntry(t *testing.T) {
	f, key, commands := frontSourceFixture(t, frontSourceHost)
	f.frontSwitch(t, "route", true)
	rule := f.rule(t, key)
	entry, exit := rule.Segments[0], rule.Segments[1]
	if rule.State != "pending" || !entry.FrontSourcesPending || len(entry.Runtime.AllowedSources) != 0 || exit.FrontSourcesPending || !slices.Equal(exit.Runtime.AllowedSources, []string{f.agents[0].Address}) {
		t.Fatalf("switch did not open only the entry: %s %+v %+v", rule.State, entry, exit)
	}
	view := managementRules(t, f.mux, frontSourceAdmin, "/api/admin/user-rules")[0]
	if view.SyncState != "syncing" || view.KeepLastConfirmed || view.ReadySegments != 1 {
		t.Fatalf("old ACK confirmed an unissued policy: %s %d", view.SyncState, view.ReadySegments)
	}
	if out := f.sync(t, 1, v2Ready(commands[1])); len(out.Commands) != 0 || f.rule(t, key).State == "active" {
		t.Fatal("the exit was reconfigured or confirmed the entry")
	}
	update := f.sync(t, 0, v2Ready(commands[0]))
	if len(update.Commands) != 1 {
		t.Fatalf("expected one entry update, got %d", len(update.Commands))
	}
	open := update.Commands[0]
	if open.Action != "upsert" || open.RuleID != f.ruleID || open.Generation <= commands[0].Generation || open.Rule.ListenPort != commands[0].Rule.ListenPort || !slices.Equal(open.Rule.Targets, commands[0].Rule.Targets) || len(open.Rule.AllowedSources) != 0 {
		t.Fatalf("entry update changed more than its sources: %+v", open)
	}
	if got := f.rule(t, key); got.State != "pending" || got.Segments[0].FrontSourcesPending {
		t.Fatal("issued update not awaiting its ACK")
	}
	f.sync(t, 0, v2Ready(open))
	if got := f.rule(t, key); got.State != "active" || got.Segments[0].FrontSourcesPending {
		t.Fatal("new ACK did not confirm the open entry")
	}

	// An editor without the switch leaves it on and the entry as it is.
	if w := f.putFrontSwitch(frontSourceAdmin, "route", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"allowAnyFrontSource":true`) {
		t.Fatalf("omitted switch: %d %s", w.Code, w.Body.String())
	}
	if out := f.sync(t, 0, v2Ready(open)); len(out.Commands) != 0 || f.rule(t, key).State != "active" {
		t.Fatal("omitted switch changed the entry")
	}

	f.frontSwitch(t, "route", false)
	if got := f.rule(t, key); got.State != "pending" || !slices.Equal(got.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
		t.Fatal("switching off did not restore the registered front")
	}
	closed := f.sync(t, 0, v2Ready(open)).Commands
	if len(closed) != 1 || closed[0].Rule.ListenPort != open.Rule.ListenPort || !slices.Equal(closed[0].Rule.AllowedSources, []string{frontSourceHost}) {
		t.Fatalf("restored entry not issued on its port: %+v", closed)
	}
	f.sync(t, 0, v2Ready(closed[0]))
	if f.rule(t, key).State != "active" {
		t.Fatal("restored entry not confirmed")
	}

	// An edit rolled back before the next sync matches what the node runs.
	f.frontSwitch(t, "route", true)
	f.frontSwitch(t, "route", false)
	if out := f.sync(t, 0, v2Ready(closed[0])); len(out.Commands) != 0 {
		t.Fatal("rollback restarted the entry")
	}
	if got := f.rule(t, key); got.State != "active" || got.Segments[0].FrontSourcesPending {
		t.Fatal("rollback left the rule pending")
	}
	if out := f.sync(t, 1, v2Ready(commands[1])); len(out.Commands) != 0 {
		t.Fatal("the exit was reconfigured")
	}
}

func TestRelayFrontSourceSwitchRestoresRulesFromBeforeFrontHost(t *testing.T) {
	t.Run("deployed", func(t *testing.T) {
		f, key, commands := frontSourceFixture(t, "")
		f.frontSwitch(t, "route", true)
		if got := f.rule(t, key); got.FrontHost != frontSourceHost {
			t.Fatal("front not recorded before the entry opened")
		}
		open := f.sync(t, 0, v2Ready(commands[0])).Commands
		f.sync(t, 0, v2Ready(open[0]))
		// Without the recorded copy, a deployed front is still the client entry.
		f.editRule(t, key, func(rule *UserRule) { rule.FrontHost = "" })
		f.frontSwitch(t, "route", false)
		if got := f.rule(t, key); !slices.Equal(got.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
			t.Fatalf("legacy front not restored: %v", got.Segments[0].Runtime.AllowedSources)
		}
	})
	t.Run("deploying", func(t *testing.T) {
		// While the front deploys, the entry ACL holds the only copy of it.
		f := newRelayV2Fixture(t)
		key := f.user.ID + ":route"
		f.editRule(t, key, func(rule *UserRule) {
			rule.State, rule.EntryAddress = "awaiting_front", f.agents[0].Address
			rule.Segments[0].Runtime.AllowedSources = []string{frontSourceHost}
		})
		f.frontSwitch(t, "route", true)
		if got := f.rule(t, key); got.State != "awaiting_front" || got.FrontHost != frontSourceHost || len(got.Segments[0].Runtime.AllowedSources) != 0 {
			t.Fatalf("deploying front: %+v", got)
		}
		f.frontSwitch(t, "route", false)
		if got := f.rule(t, key); got.State != "awaiting_front" || !slices.Equal(got.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
			t.Fatalf("deploying front not restored: %v", got.Segments[0].Runtime.AllowedSources)
		}
	})
}

func TestRelayRuleFrontHostSources(t *testing.T) {
	entry := func(sources ...string) RelaySegment {
		return RelaySegment{Runtime: relayruntime.Rule{AllowedSources: sources}}
	}
	cases := []struct {
		name string
		rule UserRule
		seg  RelaySegment
		want string
	}{
		{"recorded", UserRule{FrontHost: "2001:db8::9", HasFront: true, EntryAddress: "9.9.9.8"}, entry(), "2001:db8::9"},
		{"deployed", UserRule{HasFront: true, EntryAddress: "9.9.9.8"}, entry(), "9.9.9.8"},
		{"deploying", UserRule{EntryAddress: "8.8.8.8"}, entry("9.9.9.7"), "9.9.9.7"},
		{"missing", UserRule{EntryAddress: "8.8.8.8"}, entry(), ""},
		{"zone", UserRule{FrontHost: "fe80::1%eth0"}, entry(), ""},
		{"name", UserRule{HasFront: true, EntryAddress: "front.example.test"}, entry(), ""},
	}
	for _, tc := range cases {
		got, err := relayRuleFrontHost(tc.rule, tc.seg)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q %v", tc.name, got, err)
		}
	}
}

func TestRelayFrontSourceSwitchForNewAndDeployingRules(t *testing.T) {
	f := newRelayV2Fixture(t)
	for i := range f.requests {
		f.requests[i].Capabilities = append(f.requests[i].Capabilities, relayruntime.SocksGuardCapability)
	}
	if err := f.app.Store.Update(func(s *State) error {
		DeleteDoc(s, "user_rules", f.user.ID+":route")
		for i, agent := range f.agents {
			agent.Capabilities = f.requests[i].Capabilities
			agent.PortRanges = []PortRange{{Start: 21000 + 100*i, End: 21009 + 100*i}}
			if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
				return err
			}
		}
		return SaveDoc(s, "routes", "route-b", Route{ID: "route-b", Name: "Test IX B", EntryAgentID: f.agents[0].ID, Enabled: true, RateMbps: 5, Order: 2, Exit: RouteStage{AgentIDs: []string{f.agents[1].ID}, Protocol: "tcp", Strategy: "round"}})
	}); err != nil {
		t.Fatal(err)
	}
	// Fronts stay deploying: no Agent syncs, so the entries never get ready.
	f.app.SetFrontProvisioner(func(_ context.Context, _ string, ssh executor.SSH, target string, port int, udp bool) (executor.Hop, error) {
		return executor.Hop{FromHost: ssh.Host, FromPort: 31000, ToHost: target, ToPort: port, UDP: udp}, nil
	})
	t.Cleanup(func() { f.app.relayWorkCancel(); f.app.relayWorkWG.Wait() })
	front := taskSSHFixture()
	front.Host = frontSourceHost
	create := func(routeID, requestID string) UserRule {
		t.Helper()
		w := commerceTestRequest(f.mux, f.user, http.MethodPost, "/api/user/routes/"+routeID+"/rules", map[string]any{
			"config": json.RawMessage(relayTestConfig), "requestId": requestID, "front": front,
		})
		if w.Code != http.StatusAccepted || strings.Contains(w.Body.String(), "frontHost") || strings.Contains(w.Body.String(), frontSourceHost) {
			t.Fatalf("create front rule: %d %s", w.Code, w.Body.String())
		}
		rule := f.rule(t, f.user.ID+":"+routeID)
		if rule.State != "awaiting_front" || rule.FrontHost != frontSourceHost || !slices.Equal(rule.Segments[1].Runtime.AllowedSources, []string{f.agents[0].Address}) {
			t.Fatalf("front rule on %s: %+v", routeID, rule)
		}
		return rule
	}
	f.frontSwitch(t, "route", true)
	open := create("route", "front-source-open-1")
	closed := create("route-b", "front-source-closed-1")
	if len(open.Segments[0].Runtime.AllowedSources) != 0 || !slices.Equal(closed.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
		t.Fatalf("new entries ignore their route: %v / %v", open.Segments[0].Runtime.AllowedSources, closed.Segments[0].Runtime.AllowedSources)
	}

	// Each route's switch reaches only its own rules, deploying ones included.
	f.frontSwitch(t, "route", false)
	open = f.rule(t, f.user.ID+":route")
	if open.State != "awaiting_front" || !open.Segments[0].FrontSourcesPending || !slices.Equal(open.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) {
		t.Fatalf("deploying rule not restored from its front: %+v", open.Segments[0])
	}
	if got := f.rule(t, f.user.ID+":route-b"); !reflect.DeepEqual(got, closed) {
		t.Fatal("another route's rule changed")
	}
	f.frontSwitch(t, "route-b", true)
	if got := f.rule(t, f.user.ID+":route-b"); got.State != "awaiting_front" || len(got.Segments[0].Runtime.AllowedSources) != 0 {
		t.Fatalf("second route not opened: %v", got.Segments[0].Runtime.AllowedSources)
	}
	if got := f.rule(t, f.user.ID+":route"); !reflect.DeepEqual(got, open) {
		t.Fatal("another route's rule changed")
	}
}

func TestRelayFrontSourceSwitchLeavesRulesWithoutFront(t *testing.T) {
	f := newRelayV2Fixture(t)
	key := f.user.ID + ":route"
	commands := f.ready(t)
	for _, on := range []bool{true, false} {
		f.frontSwitch(t, "route", on)
		rule := f.rule(t, key)
		if rule.State != "active" || rule.FrontHost != "" || len(rule.Segments[0].Runtime.AllowedSources) != 0 || rule.Segments[0].FrontSourcesPending {
			t.Fatalf("rule without a front changed: %+v", rule)
		}
		if out := f.sync(t, 0, v2Ready(commands[0])); len(out.Commands) != 0 {
			t.Fatal("rule without a front was re-issued")
		}
	}
}

func TestRelayFrontSourceSwitchRuleStates(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		f, key, commands := frontSourceFixture(t, frontSourceHost)
		if w := commerceTestRequest(f.mux, f.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
			t.Fatalf("pause: %d %s", w.Code, w.Body.String())
		}
		f.frontSwitch(t, "route", true)
		if got := f.rule(t, key); got.State != "paused" || len(got.Segments[0].Runtime.AllowedSources) != 0 {
			t.Fatalf("paused rule: %s %v", got.State, got.Segments[0].Runtime.AllowedSources)
		}
		if w := commerceTestRequest(f.mux, f.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": false}); w.Code != http.StatusOK {
			t.Fatalf("resume: %d %s", w.Code, w.Body.String())
		}
		last := []relayruntime.V2Command{commands[0], commands[1]}
		for round := 0; round < 4 && f.rule(t, key).State != "active"; round++ {
			for _, i := range []int{1, 0} {
				for _, command := range f.sync(t, i, v2Ready(last[i])).Commands {
					last[i] = command
					f.sync(t, i, v2Ready(command))
				}
			}
		}
		if f.rule(t, key).State != "active" || last[0].Generation == commands[0].Generation || len(last[0].Rule.AllowedSources) != 0 {
			t.Fatalf("resumed entry did not run the new policy: %+v", last[0])
		}
	})
	t.Run("revoking", func(t *testing.T) {
		f, key, _ := frontSourceFixture(t, frontSourceHost)
		f.editRule(t, key, func(rule *UserRule) { rule.State = "revoking" })
		before := f.rule(t, key)
		f.frontSwitch(t, "route", true)
		if got := f.rule(t, key); !reflect.DeepEqual(got.Segments, before.Segments) || got.State != "revoking" {
			t.Fatal("revoking rule changed")
		}
	})
	t.Run("recovery", func(t *testing.T) {
		f, key, _ := frontSourceFixture(t, frontSourceHost)
		f.editRule(t, key, func(rule *UserRule) { rule.ReconcileState = "recovery_required" })
		before := f.rule(t, key)
		on := true
		if w := f.putFrontSwitch(frontSourceAdmin, "route", &on); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "恢复核对") {
			t.Fatalf("switch saved over a recovering rule: %d %s", w.Code, w.Body.String())
		}
		if got := f.rule(t, key); !reflect.DeepEqual(got, before) {
			t.Fatal("refused switch changed the rule")
		}
		_ = f.app.Store.View(func(s *State) error {
			if route, _ := LoadDoc[Route](s, "routes", "route"); route.AllowAnyFrontSource {
				t.Error("refused switch was saved")
			}
			return nil
		})
	})
}
