package control

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// A replaced entry with no grace period still takes clients until its revoke
// is confirmed, so the first hop keeps admitting it until then.
func TestRelayLeavingEntryWithoutGraceHoldsItsDownstreamUntilRevoked(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	oldEntry, newEntry := h.agents[0], h.agents[3]

	h.confirmRoute(t, "route", func(p map[string]any) {
		p["entryAgentId"], p["entryAddress"], p["entryAddresses"] = newEntry.ID, newEntry.Address, []string{newEntry.Address}
		p["graceHours"] = 0
	})
	for round := 0; round < 3; round++ {
		h.step(t, 3)
		h.step(t, 1)
	}
	cut := h.rule(t, key)
	if cut.Migration == nil || cut.Migration.Stage != "tightening_acl" || len(cut.Migration.ACLHolds) != 1 {
		t.Fatalf("no cutover: %+v", cut.Migration)
	}
	if len(cut.RetiringSegments) != 1 || cut.RetiringSegments[0].AgentID != oldEntry.ID || cut.RetiringSegments[0].GraceUntil != 0 {
		t.Fatalf("the old entry is not leaving without grace: %+v", cut.RetiringSegments)
	}
	if retired := cut.Migration.ACLHolds[0].WaitRetired; len(retired) != 1 || retired[0].AgentID != oldEntry.ID {
		t.Fatalf("the first hop does not wait for the old entry's revoke: %+v", retired)
	}
	// The old entry has not confirmed its revoke: the hop keeps admitting it.
	for round := 0; round < 3; round++ {
		for _, i := range []int{1, 2, 3} {
			h.step(t, i)
		}
		if got := h.rule(t, key).Segments[1].Runtime.AllowedSources; !slices.Contains(got, oldEntry.Address) {
			t.Fatalf("the hop narrowed before the old entry confirmed its revoke: %v", got)
		}
	}
	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || len(after.RetiringSegments) != 0 {
		t.Fatalf("the change did not finish: %+v retiring %d", after.Migration, len(after.RetiringSegments))
	}
	if got := after.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{newEntry.Address}) {
		t.Fatalf("the hop still admits the old entry: %v", got)
	}
}

// An upstream confirmed stopped sends nothing, and may never be issued a
// newer command: it does not hold a barrier.
func TestRelayStoppedUpstreamSatisfiesItsCutoverWait(t *testing.T) {
	stopped := RelaySegment{AgentID: "up", ProtocolVersion: relayruntime.ProtocolV2, LastCommandAction: "pause", StopConfirmed: true, ConfigGeneration: 4, AppliedGeneration: 4, AckState: "stopped"}
	running := RelaySegment{AgentID: "other", ProtocolVersion: relayruntime.ProtocolV2, LastCommandAction: "upsert", ConfigGeneration: 4, AppliedGeneration: 4, AckState: "ready"}
	rule := UserRule{ID: "rule", State: "active", Segments: []RelaySegment{running, stopped}}
	wait := []UpstreamCutoverWait{{AgentID: "up", DeployID: "rule", RequiredGeneration: 5}}
	if !relayWaitsSatisfied(rule, wait, nil, 1000) {
		t.Fatal("an upstream stopped before the cutover holds the barrier forever")
	}
	rule.Segments[1] = RelaySegment{AgentID: "up", ProtocolVersion: relayruntime.ProtocolV2, LastCommandAction: "upsert", ConfigGeneration: 4, AppliedGeneration: 4, AckState: "ready"}
	if relayWaitsSatisfied(rule, wait, nil, 1000) {
		t.Fatal("a running upstream that has not switched satisfied the barrier")
	}
}

// Adding a hop candidate widens the kept exit outright (no ACL hold): the
// cutover still waits for the exit to apply it.
func TestRelayCutoverWaitsForAnOutrightWidenedKeptSegment(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)

	h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{h.stage(1, 3)} })
	planned := h.rule(t, key)
	m := planned.Migration
	if m == nil || len(m.ACLHolds) != 0 || len(m.PendingSegments) != 1 {
		t.Fatalf("pool hop plan %+v", m)
	}
	if got := planned.Segments[2].Runtime.AllowedSources; !slices.Equal(got, []string{h.agents[1].Address, h.agents[3].Address}) || !planned.Segments[2].FrontSourcesPending {
		t.Fatalf("the kept exit is not widened: %v", got)
	}
	for round := 0; round < 3; round++ {
		h.step(t, 3)
	}
	if got := h.rule(t, key); got.Migration == nil || got.Migration.Stage != "preparing_downstream" {
		t.Fatal("cutover before the kept exit applied its widened sources")
	}
	h.step(t, 2)
	if got := h.rule(t, key); got.Migration == nil {
		t.Fatal("cutover while the widened exit had not confirmed it")
	}
	h.step(t, 2)
	h.step(t, 3)
	if got := h.rule(t, key); !slices.Equal(h.agentsOf(got.Segments), []string{"0", "1", "3", "2"}) {
		t.Fatalf("no cutover once the exit admitted the new hop: %v %+v", h.agentsOf(got.Segments), got.Migration)
	}
}

// A front deployed before FrontTargetHost existed, whose old forward cannot
// be worked out, is asked to update when the entry addresses change.
func TestRelayLegacyFrontWithUnknownForwardIsAskedToUpdate(t *testing.T) {
	s := &State{Docs: map[string]map[string]json.RawMessage{}}
	agent := RelayAgent{ID: "entry", Address: "8.8.8.8", Enabled: true}
	if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
		t.Fatal(err)
	}
	route := Route{ID: "route", EntryAgentID: agent.ID, EntryAddress: "8.8.8.8", EntryAddresses: []string{"8.8.8.8"}}
	// Only a private address: no forward can be derived from it.
	old := route
	old.EntryAddress, old.EntryAddresses = "10.0.0.1", []string{"10.0.0.1"}
	rule := UserRule{ID: "rule", HasFront: true, FrontHost: frontSourceHost, Segments: []RelaySegment{{AgentID: agent.ID}}}
	a := &App{}

	var change relayRuleChange
	got := rule
	if err := a.relayPlanEntryAddress(s, &got, route, relayPlanOptions{OldRoute: &old, Now: 1000}, &change); err != nil {
		t.Fatal(err)
	}
	if !got.FrontReprovisionNeeded || !change.FrontRedeploy || got.EntryAddressUpdatedAt != 1000 {
		t.Fatalf("a legacy front was not asked to update: %+v", got)
	}

	// The same entry addresses: nothing moved.
	change = relayRuleChange{}
	got = rule
	same := route
	if err := a.relayPlanEntryAddress(s, &got, route, relayPlanOptions{OldRoute: &same, Now: 1000}, &change); err != nil {
		t.Fatal(err)
	}
	if got.FrontReprovisionNeeded || change.FrontRedeploy {
		t.Fatal("an unchanged entry asked a legacy front to update")
	}
}

// An administrator's exemption follows the rule to its new route.
func TestRelayCrossRouteMigrationKeepsAVerificationExemption(t *testing.T) {
	h := newHopFixture(t, 4)
	setDonation(t, h.relayV2Fixture, "enforce")
	h.tunnel(t, "a", 0, nil, []int{1})
	h.tunnel(t, "b", 2, nil, []int{3})
	source := h.create(t, "a")
	if err := h.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", h.user.ID+":a")
		rule.Verify = &RuleVerify{State: "exempt", ExemptReason: "客户自建节点，已人工核查"}
		return SaveDoc(s, "user_rules", h.user.ID+":a", rule)
	}); err != nil {
		t.Fatal(err)
	}
	h.settle(t)
	report := h.migrateRules(t, "a", map[string]any{"targetRouteId": "b", "migrationId": "batch-exempt-1"})
	if len(report.Accepted) != 1 || report.Accepted[0].RuleID != source.ID {
		t.Fatalf("report %+v", report)
	}
	target := h.rule(t, h.user.ID+":b")
	if target.Verify == nil || target.Verify.State != "exempt" || target.Verify.ExemptReason != "客户自建节点，已人工核查" {
		t.Fatalf("the exemption was dropped: %+v", target.Verify)
	}
	h.settle(t)
	if ready := h.rule(t, h.user.ID+":b"); ready.DownloadReadyAt == 0 {
		t.Fatal("an exempt target waits for a check it is exempt from")
	}
}

// Every new exit of a pool is checked before traffic moves to the pool.
func TestRelayEveryNewExitOfAPoolIsChecked(t *testing.T) {
	h := newHopFixture(t, 5)
	for _, i := range []int{3, 4} {
		h.requests[i].Capabilities = append(h.requests[i].Capabilities, relayruntime.TargetProbeCapability)
	}
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3, 4) })
	for round := 0; round < 2; round++ {
		h.step(t, 3)
		h.step(t, 4)
	}
	verifying := h.rule(t, key)
	if verifying.Migration == nil || verifying.Migration.Stage != "verifying_new_exit" || verifying.Migration.ExitCount != 2 {
		t.Fatalf("no exit check before the cutover: %+v", verifying.Migration)
	}
	deployOf := map[string]string{}
	for _, seg := range verifying.Migration.PendingSegments {
		deployOf[seg.AgentID] = seg.DeployID
	}
	pass := func(i int) {
		t.Helper()
		h.app.relayCheckMigrationExits(context.Background())
		out := h.sync(t, i, h.acks(i)...)
		if len(out.TargetProbes) != 1 || out.TargetProbes[0].RuleID != deployOf[h.agents[i].ID] {
			t.Fatalf("exit %d was not asked to check the target: %+v", i, out.TargetProbes)
		}
		h.requests[i].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: out.TargetProbes[0].ID, RuleID: out.TargetProbes[0].RuleID, Status: "success", LatencyMS: 5}}
		h.step(t, i)
		h.requests[i].TargetProbeResults = nil
	}
	pass(3)
	checked := h.awaitRule(t, key, func(r UserRule) bool { return r.Migration != nil && len(r.Migration.VerifiedExits) == 1 })
	h.step(t, 1)
	if got := h.rule(t, key); got.Migration == nil || got.Migration.Stage != "verifying_new_exit" {
		t.Fatalf("cutover with one exit of the pool unchecked: %+v", checked.Migration)
	}
	pass(4)
	h.awaitRule(t, key, func(r UserRule) bool { return r.Migration == nil || len(r.Migration.VerifiedExits) == 2 })
	h.settle(t)
	if after := h.rule(t, key); after.Migration != nil || !slices.Equal(h.agentsOf(after.Segments), []string{"0", "1", "3", "4"}) {
		t.Fatalf("no cutover once every exit passed: %v", h.agentsOf(after.Segments))
	}
}

// The estimate follows the busiest node's command batches, and a batch's
// migrations get three times that before they count as stalled.
func TestRelayEstimateAndDeadlineFollowTheBusiestNode(t *testing.T) {
	migrating := relayImpact{MigratingRuleCount: 1}
	if got := relayEstimateSeconds(migrating, map[string]int{"a": 3}); got != 120 {
		t.Fatalf("small migration estimate %d", got)
	}
	if got := relayEstimateSeconds(migrating, map[string]int{"a": 1000, "b": 10}); got != 32*relaySyncSeconds*3 {
		t.Fatalf("large migration estimate %d", got)
	}
	if got := relayEstimateSeconds(relayImpact{InPlaceRuleCount: 1}, map[string]int{"a": 320}); got != 50 {
		t.Fatalf("in-place estimate %d", got)
	}
	s := &State{Docs: map[string]map[string]json.RawMessage{}}
	rule := UserRule{ID: "r", UserID: "u", RouteID: "route", Migration: &RuleMigration{StartedAt: 1000, DeadlineAt: 1000 + relayMigrationDeadlineMS}}
	if err := SaveDoc(s, "user_rules", "u:route", rule); err != nil {
		t.Fatal(err)
	}
	if err := relayScaleMigrationDeadlines(s, []string{"u:route"}, 480); err != nil {
		t.Fatal(err)
	}
	got, _ := LoadDoc[UserRule](s, "user_rules", "u:route")
	if got.Migration.DeadlineMS != 1440*1000 || got.Migration.DeadlineAt != 1000+1440*1000 || got.Migration.deadlineSpan() != 1440*1000 {
		t.Fatalf("scaled deadline %+v", got.Migration)
	}
}
