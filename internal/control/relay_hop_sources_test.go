package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// hopFixture runs tunnels on up to six v2 Agents, with rules created through
// the customer API as the site creates them now.
type hopFixture struct {
	*relayV2Fixture
	last []map[string]relayruntime.V2Command // per Agent, per rule: last command
}

// newHopFixture grows the v2 fixture to n Agents able to take new rules and
// drops the fixture's own route and rule (one billed at its entry).
func newHopFixture(t *testing.T, n int) *hopFixture {
	t.Helper()
	f := newRelayV2Fixture(t)
	addresses := []string{"8.8.8.8", "8.8.4.4", "208.67.222.222", "208.67.220.220", "4.2.2.1", "4.2.2.2"}
	for i := len(f.agents); i < n; i++ {
		token := commerceID() + commerceID()
		f.agents = append(f.agents, RelayAgent{ID: commerceID(), Name: addresses[i], Address: addresses[i], Capability: "relay", Enabled: true, TokenHash: commerceHash(token), LastSeen: time.Now().UnixMilli()})
		f.tokens = append(f.tokens, token)
		f.requests = append(f.requests, relayruntime.V2SyncRequest{ProtocolVersion: 2, AgentID: f.agents[i].ID, AgentInstanceID: commerceID(), Capabilities: append([]string(nil), relayruntime.V2Capabilities...)})
	}
	h := &hopFixture{relayV2Fixture: f, last: make([]map[string]relayruntime.V2Command, n)}
	if err := f.app.Store.Update(func(s *State) error {
		DeleteDoc(s, "user_rules", f.user.ID+":route")
		DeleteDoc(s, "routes", "route")
		for i := range f.agents {
			h.last[i] = map[string]relayruntime.V2Command{}
			f.requests[i].Capabilities = append(f.requests[i].Capabilities, relayruntime.SocksGuardCapability)
			f.agents[i].Capabilities = f.requests[i].Capabilities
			f.agents[i].PortRanges = []PortRange{{Start: 21000 + 100*i, End: 21019 + 100*i}}
			if err := SaveDoc(s, "relay_agents", f.agents[i].ID, f.agents[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

// tunnel saves a route entry → hops → exit candidates, by Agent index.
func (h *hopFixture) tunnel(t *testing.T, id string, entry int, hops [][]int, exits []int) {
	t.Helper()
	stage := func(indexes []int) RouteStage {
		out := RouteStage{Protocol: "tcp", Strategy: "round"}
		for _, i := range indexes {
			out.AgentIDs = append(out.AgentIDs, h.agents[i].ID)
		}
		return out
	}
	route := Route{ID: id, Name: "NAT " + id, Type: "tunnel", EntryAgentID: h.agents[entry].ID, EntryAddress: h.agents[entry].Address, Exit: stage(exits), Enabled: true, RateMbps: 5, Level: 1, TrafficMode: "both", TrafficMultiplierPermille: 1000}
	for _, hop := range hops {
		route.Hops = append(route.Hops, stage(hop))
	}
	if err := h.app.Store.Update(func(s *State) error { return SaveDoc(s, "routes", id, route) }); err != nil {
		t.Fatal(err)
	}
}

func (h *hopFixture) create(t *testing.T, routeID string) UserRule {
	t.Helper()
	w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/"+routeID+"/rules", map[string]any{"config": json.RawMessage(relayTestConfig), "requestId": "hop-" + routeID + "-0001"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("create rule on %s: %d %s", routeID, w.Code, w.Body.String())
	}
	return h.rule(t, h.user.ID+":"+routeID)
}

func (h *hopFixture) acks(i int) []relayruntime.V2Ack {
	acks := []relayruntime.V2Ack{}
	for _, command := range h.last[i] {
		if command.Action == "upsert" {
			acks = append(acks, v2Ready(command))
		} else {
			acks = append(acks, v2Stopped(command))
		}
	}
	return acks
}

// pass syncs every Agent once, confirming what each was last issued, and
// returns what each was issued now.
func (h *hopFixture) pass(t *testing.T) [][]relayruntime.V2Command {
	t.Helper()
	issued := make([][]relayruntime.V2Command, len(h.agents))
	for i := range h.agents {
		issued[i] = h.sync(t, i, h.acks(i)...).Commands
		for _, command := range issued[i] {
			h.last[i][command.RuleID] = command
		}
	}
	return issued
}

// settle passes until two passes in a row issue nothing, and returns every
// command issued meanwhile.
func (h *hopFixture) settle(t *testing.T) [][]relayruntime.V2Command {
	t.Helper()
	all, quiet := make([][]relayruntime.V2Command, len(h.agents)), 0
	for round := 0; round < 16; round++ {
		n := 0
		for i, commands := range h.pass(t) {
			all[i] = append(all[i], commands...)
			n += len(commands)
		}
		if quiet = quiet + 1; n > 0 || round == 0 {
			quiet = 0
		}
		if quiet == 2 {
			return all
		}
	}
	t.Fatal("relay commands did not settle")
	return nil
}

// putRoute saves a stored route back through the admin API, as an editor that
// omits both source switches unless edit sets them.
func (f *relayV2Fixture) putRoute(user *User, id string, edit func(map[string]any)) *httptest.ResponseRecorder {
	var route Route
	_ = f.app.Store.View(func(s *State) error { route, _ = LoadDoc[Route](s, "routes", id); return nil })
	raw, _ := json.Marshal(route)
	payload := map[string]any{}
	_ = json.Unmarshal(raw, &payload)
	delete(payload, "allowAnyFrontSource")
	delete(payload, "allowAnyHopSource")
	if payload["name"] == "" {
		payload["name"] = "Test IX" // the editor requires one; v2 fixture routes have none
	}
	if edit != nil {
		edit(payload)
	}
	return commerceTestRequest(f.mux, user, http.MethodPut, "/api/admin/routes/"+id, payload)
}

func (f *relayV2Fixture) setSwitch(t *testing.T, id, name string, on bool) {
	t.Helper()
	if w := f.putRoute(frontSourceAdmin, id, func(p map[string]any) { p[name] = on }); w.Code != http.StatusOK {
		t.Fatalf("save %s=%v on %s: %d %s", name, on, id, w.Code, w.Body.String())
	}
}

func (f *relayV2Fixture) storedRoute(t *testing.T, id string) Route {
	t.Helper()
	var route Route
	_ = f.app.Store.View(func(s *State) error { route, _ = LoadDoc[Route](s, "routes", id); return nil })
	return route
}

func billingLayout(rule UserRule) []bool {
	out := []bool{}
	for _, seg := range rule.Segments {
		out = append(out, seg.Runtime.Billing)
	}
	return out
}

func TestRelayNewRulesBillAtTheExitLayer(t *testing.T) {
	h := newHopFixture(t, 5)
	h.tunnel(t, "pool", 0, [][]int{{1}}, []int{2, 3})
	h.tunnel(t, "direct", 1, nil, []int{4})
	if err := h.app.Store.Update(func(s *State) error {
		return SaveDoc(s, "routes", "forward", Route{ID: "forward", Name: "forward", Type: "port_forward", EntryAgentID: h.agents[3].ID, EntryAddress: h.agents[3].Address, Enabled: true, RateMbps: 5, Level: 1})
	}); err != nil {
		t.Fatal(err)
	}
	pool := h.create(t, "pool")
	if got := billingLayout(pool); !slices.Equal(got, []bool{false, false, true, true}) {
		t.Fatalf("exit pool billing %v", got)
	}
	entry, middle := []string{h.agents[0].Address}, []string{h.agents[1].Address}
	if !slices.Equal(pool.Segments[1].Runtime.AllowedSources, entry) || !slices.Equal(pool.Segments[2].Runtime.AllowedSources, middle) || !slices.Equal(pool.Segments[3].Runtime.AllowedSources, middle) || len(pool.Segments[0].Runtime.AllowedSources) != 0 {
		t.Fatalf("hops do not admit only their previous layer: %+v", pool.Segments)
	}
	if got := billingLayout(h.create(t, "direct")); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("two-hop billing %v", got)
	}
	if got := billingLayout(h.create(t, "forward")); !slices.Equal(got, []bool{true}) {
		t.Fatalf("port forward billing %v", got)
	}
}

func TestRelayExitBilledEntryWaitsForEveryDownstream(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2, 3})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.pass(t) // handshakes
	issued := h.pass(t)
	if len(issued[0]) != 0 {
		t.Fatal("entry issued before its downstream")
	}
	for i := 1; i < 4; i++ {
		if len(issued[i]) != 1 || issued[i][0].Action != "upsert" || issued[i][0].Rule.Billing != (i > 1) || issued[i][0].BillingPeriodID == "" {
			t.Fatalf("downstream %d not provisioned: %+v", i, issued[i])
		}
	}
	// One exit candidate confirms; the entry still waits for the other.
	h.sync(t, 1, v2Ready(issued[1][0]))
	h.sync(t, 2, v2Ready(issued[2][0]))
	if out := h.sync(t, 0); len(out.Commands) != 0 {
		t.Fatal("entry released before every exit candidate was ready")
	}
	h.sync(t, 3, v2Ready(issued[3][0]))
	out := h.sync(t, 0)
	if len(out.Commands) != 1 || out.Commands[0].Action != "upsert" || out.Commands[0].Rule.Billing {
		t.Fatalf("ready downstream did not release a non-billing entry: %+v", out.Commands)
	}
	if h.rule(t, key).State == "active" {
		t.Fatal("rule active before the entry ACK")
	}
	h.sync(t, 0, v2Ready(out.Commands[0]))
	if h.rule(t, key).State != "active" {
		t.Fatal("rule not active after every ACK")
	}
}

func TestRelayExitPoolAndSharedExitBillOnce(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "pool", 0, nil, []int{2, 3})
	h.tunnel(t, "shared", 1, nil, []int{2})
	pool, shared := h.create(t, "pool"), h.create(t, "shared")
	h.settle(t)
	if h.rule(t, h.user.ID+":pool").State != "active" || h.rule(t, h.user.ID+":shared").State != "active" {
		t.Fatal("rules not deployed")
	}
	entry, exitA, exitB, sharedExit := h.last[0][pool.ID], h.last[2][pool.ID], h.last[3][pool.ID], h.last[2][shared.ID]
	if !exitA.Rule.Billing || !exitB.Rule.Billing || !sharedExit.Rule.Billing || entry.Rule.Billing || h.last[1][shared.ID].Rule.Billing {
		t.Fatal("only exits bill")
	}
	if exitA.Rule.ListenPort == sharedExit.Rule.ListenPort || exitA.BillingPeriodID == sharedExit.BillingPeriodID || exitA.BillingPeriodID == exitB.BillingPeriodID {
		t.Fatal("rules sharing an exit share its port or grant")
	}
	sample := func(command relayruntime.V2Command, epoch string, input, output int64) relayruntime.V2Traffic {
		now := time.Now().UnixMilli()
		return relayruntime.V2Traffic{Traffic: relayruntime.Traffic{ID: command.RuleID, Version: command.Rule.Version, Epoch: epoch, Sequence: 1, InputBytes: input, OutputBytes: output, EntitlementVersion: command.Rule.EntitlementVersion}, BillingPeriodID: command.BillingPeriodID, CollectedFrom: now, CollectedUntil: now}
	}
	report := func(i int, samples ...relayruntime.V2Traffic) int {
		h.requests[i].Traffic = samples
		defer func() { h.requests[i].Traffic = nil }()
		return len(h.sync(t, i, h.acks(i)...).TrafficAcks)
	}
	used := func() int64 {
		var n int64
		_ = h.app.Store.View(func(s *State) error { n = s.Users[h.user.ID].TrafficUsed; return nil })
		return n
	}
	before := used()
	epochs := []string{commerceID(), commerceID(), commerceID(), commerceID()}
	// The entry sees the pool's whole flow, its exits each their own share.
	if report(0, sample(entry, epochs[0], 1300, 2400)) != 1 {
		t.Fatal("entry sample not acknowledged")
	}
	if report(2, sample(exitA, epochs[1], 1000, 2000), sample(sharedExit, epochs[2], 50, 60)) != 2 || report(3, sample(exitB, epochs[3], 300, 400)) != 1 {
		t.Fatal("exit samples not acknowledged")
	}
	// A rule's grant cannot carry another rule's bytes on the shared exit.
	wrong := sample(sharedExit, commerceID(), 7, 7)
	wrong.BillingPeriodID = exitA.BillingPeriodID
	if report(2, wrong) != 0 {
		t.Fatal("a sample crossed rules on the shared exit")
	}
	check := func() {
		t.Helper()
		got := h.rule(t, h.user.ID+":pool")
		if got.TrafficBytes != 3700 || got.InputBytes != 1300 || got.OutputBytes != 2400 {
			t.Fatalf("exit pool billed %d (%d/%d), want 3700 once", got.TrafficBytes, got.InputBytes, got.OutputBytes)
		}
		if got := h.rule(t, h.user.ID+":shared"); got.TrafficBytes != 110 {
			t.Fatalf("shared exit rule billed %d, want 110", got.TrafficBytes)
		}
		if n := used() - before; n != 3810 {
			t.Fatalf("account charged %d, want 3810", n)
		}
	}
	check()
	// Retried reports are acknowledged but not charged again.
	report(2, sample(exitA, epochs[1], 1000, 2000), sample(sharedExit, epochs[2], 50, 60))
	report(0, sample(entry, epochs[0], 1300, 2400))
	check()
}

func TestRelayHopSourceSwitchReissuesOnlyDownstream(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	deployed := h.rule(t, key)
	if deployed.State != "active" {
		t.Fatal("rule not deployed")
	}
	first := []relayruntime.V2Command{h.last[0][deployed.ID], h.last[1][deployed.ID], h.last[2][deployed.ID]}

	h.setSwitch(t, "route", "allowAnyHopSource", true)
	rule := h.rule(t, key)
	if rule.State != "pending" || rule.Segments[0].FrontSourcesPending || !reflect.DeepEqual(rule.Segments[0].Runtime, deployed.Segments[0].Runtime) {
		t.Fatalf("hop switch touched the entry: %s %+v", rule.State, rule.Segments[0])
	}
	for _, seg := range rule.Segments[1:] {
		if !seg.FrontSourcesPending || len(seg.Runtime.AllowedSources) != 0 {
			t.Fatalf("downstream not opened: %+v", seg)
		}
	}
	if !slices.Equal(billingLayout(rule), []bool{false, false, true}) {
		t.Fatal("the switch moved the billing point")
	}
	if n := h.audits(t, "relay_route.hop_sources"); n != 1 {
		t.Fatalf("hop switch audited %d times", n)
	}
	view := managementRules(t, h.mux, frontSourceAdmin, "/api/admin/user-rules")[0]
	if view.SyncState != "syncing" || view.KeepLastConfirmed || view.ReadySegments != 1 {
		t.Fatalf("old ACKs confirmed an unissued policy: %s %d", view.SyncState, view.ReadySegments)
	}
	// The entry keeps running; each downstream hop is re-issued on its port,
	// the exit under the same billing grant.
	if out := h.sync(t, 0, v2Ready(first[0])); len(out.Commands) != 0 {
		t.Fatal("hop switch restarted the entry")
	}
	opened := []relayruntime.V2Command{first[0]}
	for i := 1; i < 3; i++ {
		out := h.sync(t, i, v2Ready(first[i]))
		if len(out.Commands) != 1 {
			t.Fatalf("hop %d: %d commands", i, len(out.Commands))
		}
		c := out.Commands[0]
		if c.Action != "upsert" || c.RuleID != rule.ID || c.Generation <= first[i].Generation || c.Rule.ListenPort != first[i].Rule.ListenPort || !slices.Equal(c.Rule.Targets, first[i].Rule.Targets) || len(c.Rule.AllowedSources) != 0 || c.Rule.Billing != first[i].Rule.Billing || c.BillingPeriodID != first[i].BillingPeriodID {
			t.Fatalf("hop %d update changed more than its sources: %+v", i, c)
		}
		opened = append(opened, c)
		h.last[i][rule.ID] = c
	}
	if got := h.rule(t, key); got.State != "pending" {
		t.Fatal("rule active before the new ACKs")
	}
	for i := 1; i < 3; i++ {
		h.sync(t, i, v2Ready(opened[i]))
	}
	if got := h.rule(t, key); got.State != "active" || got.Segments[1].FrontSourcesPending || got.Segments[2].FrontSourcesPending {
		t.Fatal("new ACKs did not confirm the open hops")
	}

	// An editor without the switch keeps it.
	if w := h.putRoute(frontSourceAdmin, "route", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"allowAnyHopSource":true`) {
		t.Fatalf("omitted switch: %d %s", w.Code, w.Body.String())
	}
	for i := range opened {
		if out := h.sync(t, i, v2Ready(opened[i])); len(out.Commands) != 0 {
			t.Fatal("omitted switch re-issued a hop")
		}
	}

	h.setSwitch(t, "route", "allowAnyHopSource", false)
	rule = h.rule(t, key)
	if !slices.Equal(rule.Segments[1].Runtime.AllowedSources, []string{h.agents[0].Address}) || !slices.Equal(rule.Segments[2].Runtime.AllowedSources, []string{h.agents[1].Address}) || rule.Segments[0].FrontSourcesPending {
		t.Fatalf("switching off did not restore the previous layers: %+v", rule.Segments)
	}
	if out := h.sync(t, 0, v2Ready(opened[0])); len(out.Commands) != 0 {
		t.Fatal("restoring hops restarted the entry")
	}
	for i := 1; i < 3; i++ {
		out := h.sync(t, i, v2Ready(opened[i]))
		if len(out.Commands) != 1 || out.Commands[0].Rule.ListenPort != first[i].Rule.ListenPort || out.Commands[0].RuntimeHash != first[i].RuntimeHash {
			t.Fatalf("hop %d not restored to its first policy: %+v", i, out.Commands)
		}
		h.last[i][rule.ID] = out.Commands[0]
		h.sync(t, i, v2Ready(out.Commands[0]))
	}
	if h.rule(t, key).State != "active" {
		t.Fatal("restored hops not confirmed")
	}

	// An edit rolled back before the next sync matches what the nodes run.
	h.setSwitch(t, "route", "allowAnyHopSource", true)
	h.setSwitch(t, "route", "allowAnyHopSource", false)
	for i, commands := range h.pass(t) {
		if len(commands) != 0 {
			t.Fatalf("rollback re-issued hop %d", i)
		}
	}
	if got := h.rule(t, key); got.State != "active" || got.Segments[1].FrontSourcesPending || got.Segments[2].FrontSourcesPending {
		t.Fatal("rollback left the rule pending")
	}
	if n := h.audits(t, "relay_route.hop_sources"); n != 4 {
		t.Fatalf("hop switch changes audited %d times, want 4", n)
	}
}

func TestRelayHopAndFrontSwitchesAreIndependent(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.setSwitch(t, "route", "allowAnyHopSource", true)
	created := h.create(t, "route")
	if len(created.Segments[1].Runtime.AllowedSources) != 0 || len(created.Segments[2].Runtime.AllowedSources) != 0 {
		t.Fatalf("a new rule ignores its route's hop switch: %+v", created.Segments)
	}
	h.settle(t)
	// Behind a customer front, the entry follows only the front switch.
	h.editRule(t, key, func(rule *UserRule) {
		rule.HasFront, rule.FrontHost = true, frontSourceHost
		rule.Segments[0].Runtime.AllowedSources = []string{frontSourceHost}
	})
	h.settle(t)
	h.setSwitch(t, "route", "allowAnyHopSource", false)
	rule := h.rule(t, key)
	if !slices.Equal(rule.Segments[0].Runtime.AllowedSources, []string{frontSourceHost}) || rule.Segments[0].FrontSourcesPending || !rule.Segments[1].FrontSourcesPending {
		t.Fatalf("hop switch reached the fronted entry: %+v", rule.Segments)
	}
	h.settle(t)
	h.setSwitch(t, "route", "allowAnyFrontSource", true)
	rule = h.rule(t, key)
	if len(rule.Segments[0].Runtime.AllowedSources) != 0 || !rule.Segments[0].FrontSourcesPending || rule.Segments[1].FrontSourcesPending || rule.Segments[2].FrontSourcesPending {
		t.Fatalf("front switch reached the hops: %+v", rule.Segments)
	}
	issued := h.settle(t)
	if len(issued[0]) != 1 || len(issued[1]) != 0 || len(issued[2]) != 0 || h.rule(t, key).State != "active" {
		t.Fatalf("front switch re-issued %d/%d/%d", len(issued[0]), len(issued[1]), len(issued[2]))
	}
}

func TestRelayHopSourceSwitchRefusesEntryBilledRules(t *testing.T) {
	// The v2 fixture's rule is billed at its entry, like every multi-hop rule
	// created before the billing point moved to the exit.
	f, key, commands := frontSourceFixture(t, frontSourceHost)
	before := f.rule(t, key)
	w := f.putRoute(frontSourceAdmin, "route", func(p map[string]any) { p["allowAnyHopSource"] = true })
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "按入口计费") || !strings.Contains(w.Body.String(), "重建") {
		t.Fatalf("hop switch saved over an entry-billed rule: %d %s", w.Code, w.Body.String())
	}
	if got := f.rule(t, key); !reflect.DeepEqual(got, before) {
		t.Fatal("refused switch changed the rule")
	}
	if f.storedRoute(t, "route").AllowAnyHopSource || f.audits(t, "relay_route.hop_sources") != 0 {
		t.Fatal("refused switch was saved")
	}
	// The front switch still works on the same rule, entry only.
	f.setSwitch(t, "route", "allowAnyFrontSource", true)
	got := f.rule(t, key)
	if !got.Segments[0].FrontSourcesPending || len(got.Segments[0].Runtime.AllowedSources) != 0 || got.Segments[1].FrontSourcesPending || !slices.Equal(billingLayout(got), []bool{true, false}) {
		t.Fatalf("front switch on an entry-billed rule: %+v", got.Segments)
	}
	if out := f.sync(t, 1, v2Ready(commands[1])); len(out.Commands) != 0 {
		t.Fatal("front switch reconfigured the exit")
	}
	// A rule being revoked does not hold the switch back.
	f.editRule(t, key, func(rule *UserRule) { rule.State = "revoking" })
	f.setSwitch(t, "route", "allowAnyHopSource", true)
	if got := f.rule(t, key); got.Segments[1].FrontSourcesPending || !slices.Equal(got.Segments[1].Runtime.AllowedSources, []string{f.agents[0].Address}) {
		t.Fatal("revoking rule reopened")
	}
}

func TestRelayHopSourceSwitchCompatibility(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	h.create(t, "route")
	h.settle(t)
	if w := h.putRoute(h.user, "route", func(p map[string]any) { p["allowAnyHopSource"] = true }); w.Code != http.StatusForbidden {
		t.Fatalf("member saved the route: %d", w.Code)
	}
	h.setSwitch(t, "route", "allowAnyHopSource", true)
	h.setSwitch(t, "route", "allowAnyHopSource", true) // unchanged: not another change
	if n := h.audits(t, "relay_route.hop_sources"); n != 1 {
		t.Fatalf("switch audited %d times", n)
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodGet, "/api/routes", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"route"`) || strings.Contains(w.Body.String(), "allowAnyHopSource") {
		t.Fatalf("customer route list: %d %s", w.Code, w.Body.String())
	}
	if w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodGet, "/api/admin/routes", nil); !strings.Contains(w.Body.String(), `"allowAnyHopSource":true`) {
		t.Fatal("administrator cannot see the switch")
	}

	// A port forward has no hop to open, whatever the editor sends.
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/routes", map[string]any{"name": "forward", "type": "port_forward", "entryAgentId": h.agents[1].ID, "enabled": true, "rateMbps": 5, "level": 1, "allowAnyHopSource": true})
	var forward Route
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &forward) != nil || forward.AllowAnyHopSource || h.storedRoute(t, forward.ID).AllowAnyHopSource {
		t.Fatalf("port forward kept the hop switch: %d %s", w.Code, w.Body.String())
	}
	// Nor does a kept value survive turning an empty tunnel into one.
	h.tunnel(t, "spare", 1, nil, []int{2})
	h.setSwitch(t, "spare", "allowAnyHopSource", true)
	w = h.putRoute(frontSourceAdmin, "spare", func(p map[string]any) {
		p["type"], p["hops"], p["exit"] = "port_forward", []any{}, map[string]any{"agentIds": []string{}}
	})
	if w.Code != http.StatusOK || h.storedRoute(t, "spare").AllowAnyHopSource {
		t.Fatalf("port forward inherited the hop switch: %d %s", w.Code, w.Body.String())
	}
}

func TestRelayHopSourceSwitchRuleStates(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		h := newHopFixture(t, 3)
		h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
		key := h.user.ID + ":route"
		rule := h.create(t, "route")
		h.settle(t)
		if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
			t.Fatalf("pause: %d %s", w.Code, w.Body.String())
		}
		h.setSwitch(t, "route", "allowAnyHopSource", true)
		if got := h.rule(t, key); got.State != "paused" || len(got.Segments[2].Runtime.AllowedSources) != 0 {
			t.Fatalf("paused rule: %s %v", got.State, got.Segments[2].Runtime.AllowedSources)
		}
		if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": false}); w.Code != http.StatusOK {
			t.Fatalf("resume: %d %s", w.Code, w.Body.String())
		}
		h.settle(t)
		exit := h.last[2][rule.ID]
		if h.rule(t, key).State != "active" || exit.Action != "upsert" || len(exit.Rule.AllowedSources) != 0 || !exit.Rule.Billing {
			t.Fatalf("resumed exit did not run the new policy: %+v", exit)
		}
	})
	t.Run("recovery", func(t *testing.T) {
		h := newHopFixture(t, 3)
		h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
		key := h.user.ID + ":route"
		h.create(t, "route")
		h.settle(t)
		h.editRule(t, key, func(rule *UserRule) { rule.ReconcileState = "recovery_required" })
		before := h.rule(t, key)
		w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) { p["allowAnyHopSource"] = true })
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "恢复核对") {
			t.Fatalf("switch saved over a recovering rule: %d %s", w.Code, w.Body.String())
		}
		if got := h.rule(t, key); !reflect.DeepEqual(got, before) || h.storedRoute(t, "route").AllowAnyHopSource {
			t.Fatal("refused switch was saved")
		}
	})
	t.Run("other routes", func(t *testing.T) {
		h := newHopFixture(t, 4)
		h.tunnel(t, "a", 0, nil, []int{2})
		h.tunnel(t, "b", 1, nil, []int{2, 3})
		h.create(t, "a")
		h.create(t, "b")
		h.settle(t)
		other := h.rule(t, h.user.ID+":b")
		h.setSwitch(t, "a", "allowAnyHopSource", true)
		if got := h.rule(t, h.user.ID+":a"); len(got.Segments[1].Runtime.AllowedSources) != 0 {
			t.Fatal("route not opened")
		}
		if got := h.rule(t, h.user.ID+":b"); !reflect.DeepEqual(got, other) {
			t.Fatal("another route's rule changed")
		}
	})
}
