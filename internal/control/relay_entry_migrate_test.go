package control

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRelayEntryNodeChangeServesTheOldEntryThroughItsGrace(t *testing.T) {
	h := newHopFixture(t, 4)
	// The new entry can keep the client-facing port.
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[3].ID)
		agent.PortRanges = []PortRange{{Start: 21000, End: 21019}}
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	}); err != nil {
		t.Fatal(err)
	}
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)
	oldEntry, newEntry := h.agents[0], h.agents[3]

	impact := h.confirmRoute(t, "route", func(p map[string]any) {
		p["entryAgentId"], p["entryAddress"], p["entryAddresses"] = newEntry.ID, newEntry.Address, []string{newEntry.Address}
	})
	if impact.ImpactLevel != "redownload" || impact.MigratingRuleCount != 1 || impact.RedownloadRuleCount != 1 || !strings.Contains(strings.Join(impact.Warnings, ""), "过渡期") {
		t.Fatalf("entry change impact %+v", impact)
	}
	planned := h.rule(t, key)
	m := planned.Migration
	if m == nil || m.GraceHours != relayEntryGraceDefault || m.EntryPort != before.Segments[0].Runtime.ListenPort || len(m.ACLHolds) != 1 || m.ACLHolds[0].Target.AgentID != h.agents[1].ID {
		t.Fatalf("entry change plan %+v", m)
	}
	if got := planned.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{oldEntry.Address, newEntry.Address}) {
		t.Fatalf("the first hop does not admit both entries: %v", got)
	}
	if h.sealedConfig(t, planned) != h.sealedConfig(t, before) || planned.EntryAddress != oldEntry.Address {
		t.Fatal("members were pointed at the new entry before it runs")
	}

	h.settle(t)
	cut := h.rule(t, key)
	if !slices.Equal(h.agentsOf(cut.Segments), []string{"3", "1", "2"}) || cut.Migration == nil || cut.Migration.Stage != "tightening_acl" {
		t.Fatalf("after the cutover: %v %+v", h.agentsOf(cut.Segments), cut.Migration)
	}
	if len(cut.RetiringSegments) != 1 || cut.RetiringSegments[0].AgentID != oldEntry.ID || cut.RetiringSegments[0].GraceUntil < time.Now().Add(47*time.Hour).UnixMilli() {
		t.Fatalf("the old entry is not in its grace period: %+v", cut.RetiringSegments)
	}
	if cut.EntryAddress != newEntry.Address || cut.EntryPort != before.EntryPort || !strings.Contains(h.sealedConfig(t, cut), newEntry.Address) || cut.EntryAddressUpdatedAt == 0 {
		t.Fatalf("configuration after the cutover: %s:%d", cut.EntryAddress, cut.EntryPort)
	}
	if got := cut.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{oldEntry.Address, newEntry.Address}) {
		t.Fatalf("the first hop narrowed while the old entry still serves: %v", got)
	}
	if c := h.command(t, oldEntry.ID+":"+cut.ID); c.Action != "upsert" {
		t.Fatalf("the old entry stopped during its grace: %s", c.Action)
	}

	// A renewal reaches the old entry too: it keeps billing under the new
	// period rather than serving it for free.
	oldCommand := h.command(t, oldEntry.ID+":"+cut.ID)
	if err := h.app.Store.Update(func(s *State) error { return SaveDoc(s, "entitlement_versions", h.user.ID, int64(1)) }); err != nil {
		t.Fatal(err)
	}
	h.settle(t)
	renewed := h.command(t, oldEntry.ID+":"+cut.ID)
	grace := h.rule(t, key).RetiringSegments
	if renewed.Action != "upsert" || renewed.Generation <= oldCommand.Generation || renewed.BillingPeriodID == oldCommand.BillingPeriodID || len(grace) != 1 || grace[0].Runtime.EntitlementVersion != 1 {
		t.Fatalf("the old entry missed the renewal: gen %d→%d", oldCommand.Generation, renewed.Generation)
	}

	if code := h.migrationAction(t, cut.ID, "end-grace"); code != http.StatusOK {
		t.Fatalf("end grace: %d", code)
	}
	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || len(after.RetiringSegments) != 0 || after.State != "active" {
		t.Fatalf("after the grace: %+v retiring %d", after.Migration, len(after.RetiringSegments))
	}
	if got := after.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{newEntry.Address}) {
		t.Fatalf("the first hop still admits the old entry: %v", got)
	}
	if c := h.command(t, oldEntry.ID+":"+after.ID); c.Action != "revoke" || c.AckState != "stopped" {
		t.Fatalf("old entry %s/%s", c.Action, c.AckState)
	}
}

func TestRelayTypeSwitchRedeploysEverySegment(t *testing.T) {
	h := newHopFixture(t, 2)
	if err := h.app.Store.Update(func(s *State) error {
		return SaveDoc(s, "routes", "route", Route{ID: "route", Name: "forward", Type: "port_forward", EntryAgentID: h.agents[0].ID, EntryAddress: h.agents[0].Address, Enabled: true, RateMbps: 5, Level: 1, TrafficMode: "both", TrafficMultiplierPermille: 1000})
	}); err != nil {
		t.Fatal(err)
	}
	key := h.user.ID + ":route"
	before := h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) {
		p["type"], p["exit"] = "tunnel", h.stage(1)
		p["graceHours"] = 0
	})
	planned := h.rule(t, key)
	if planned.Migration == nil || len(planned.Migration.PendingSegments) != 2 {
		t.Fatalf("type switch plan %+v", planned.Migration)
	}
	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || len(after.RetiringSegments) != 0 || after.State != "active" || !slices.Equal(h.agentsOf(after.Segments), []string{"0", "1"}) {
		t.Fatalf("after the type switch: %v", h.agentsOf(after.Segments))
	}
	for _, seg := range after.Segments {
		if seg.DeployID == "" {
			t.Fatal("a segment kept its identity across a type switch")
		}
	}
	if got := billingLayout(after); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("billing after the switch %v", got)
	}
	if after.Segments[0].Runtime.ListenPort == before.Segments[0].Runtime.ListenPort || after.EntryPort != after.Segments[0].Runtime.ListenPort || !strings.Contains(h.sealedConfig(t, after), strconv.Itoa(after.EntryPort)) {
		t.Fatal("the new entry port did not reach the configuration")
	}
	if c := h.command(t, h.agents[0].ID+":"+after.ID); c.Action != "revoke" || c.AckState != "stopped" {
		t.Fatalf("old forward %s/%s", c.Action, c.AckState)
	}
}

func (h *hopFixture) migrateRules(t *testing.T, from string, body map[string]any) relayCrossMigrationReport {
	t.Helper()
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/routes/"+from+"/migrate-rules", body)
	if w.Code != http.StatusOK {
		t.Fatalf("migrate rules: %d %s", w.Code, w.Body.String())
	}
	var report relayCrossMigrationReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestRelayCrossRouteMigrationKeepsTheSourceUntilTheMemberSwitched(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "a", 0, nil, []int{1})
	h.tunnel(t, "b", 2, nil, []int{3})
	source := h.create(t, "a")
	h.settle(t)
	body := map[string]any{"targetRouteId": "b", "migrationId": "batch-0001", "graceHours": 1}
	report := h.migrateRules(t, "a", body)
	if len(report.Accepted) != 1 || report.Accepted[0].RuleID != source.ID {
		t.Fatalf("report %+v", report)
	}
	target := h.rule(t, h.user.ID+":b")
	if target.ID != report.Accepted[0].TargetRuleID || target.MigratedFromRuleID != source.ID || target.TargetHash != source.TargetHash || !slices.Equal(target.Segments[1].Runtime.Targets, source.Segments[1].Runtime.Targets) {
		t.Fatalf("target rule %+v", target)
	}
	if config := h.sealedConfig(t, target); !strings.Contains(config, h.agents[2].Address) || !strings.Contains(config, "same-user") {
		t.Fatalf("target configuration %s", config)
	}
	if again := h.migrateRules(t, "a", body); len(again.Accepted) != 1 || len(again.Skipped) != 0 || again.Accepted[0].TargetRuleID != target.ID {
		t.Fatalf("a repeated batch was not idempotent: %+v", again)
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/a/finalize-migration", nil); w.Code != http.StatusConflict {
		t.Fatal("the old line was stopped before the new one could be downloaded")
	}

	h.settle(t)
	ready := h.rule(t, h.user.ID+":b")
	src := h.rule(t, h.user.ID+":a")
	if ready.DownloadReadyAt == 0 || src.SourceGraceUntil < time.Now().Add(59*time.Minute).UnixMilli() || src.State != "active" {
		t.Fatalf("ready %d grace until %d state %s", ready.DownloadReadyAt, src.SourceGraceUntil, src.State)
	}
	if status := h.migrateRules(t, "a", body); len(status.Ready) != 1 {
		t.Fatalf("status after readiness %+v", status)
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/a/finalize-migration", nil); w.Code != http.StatusOK {
		t.Fatalf("finalize: %d %s", w.Code, w.Body.String())
	}
	h.settle(t)
	if _, live := LoadDocView[UserRule](h.app, "user_rules", h.user.ID+":a"); live {
		t.Fatal("the old rule was not retired")
	}
	if archived, ok := h.archive(t, source.ID); !ok || archived.State != "revoked" {
		t.Fatal("the old rule was not archived")
	}
	if after := h.rule(t, h.user.ID+":b"); after.State != "active" {
		t.Fatalf("new rule %s", after.State)
	}
}

func TestRelayCrossRouteMigrationGraceAndSkips(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "a", 0, nil, []int{1})
	h.tunnel(t, "b", 2, nil, []int{3})
	h.create(t, "a")
	h.settle(t)
	key := h.user.ID + ":a"
	h.editRule(t, key, func(r *UserRule) { r.HasFront = true })
	if report := h.migrateRules(t, "a", map[string]any{"targetRouteId": "b", "migrationId": "batch-0002"}); len(report.Skipped) != 1 || report.Skipped[0].Reason != "front_not_supported_in_batch" {
		t.Fatalf("a fronted rule was not skipped: %+v", report)
	}
	h.editRule(t, key, func(r *UserRule) { r.HasFront = false })
	h.migrateRules(t, "a", map[string]any{"targetRouteId": "b", "migrationId": "batch-0003", "graceHours": 2})
	h.settle(t)
	now := time.Now().UnixMilli()
	if err := h.app.Store.Update(func(s *State) error { return relayCleanup(s, now+3600*1000) }); err != nil {
		t.Fatal(err)
	}
	if got := h.rule(t, key); got.State == "revoking" {
		t.Fatal("the old rule stopped before its grace ended")
	}
	if err := h.app.Store.Update(func(s *State) error {
		deadline := now + 3*3600*1000
		for _, a := range h.agents[2:] {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", a.ID)
			agent.LastSeen = deadline
			if err := SaveDoc(s, "relay_agents", a.ID, agent); err != nil {
				return err
			}
		}
		return relayCleanup(s, deadline)
	}); err != nil {
		t.Fatal(err)
	}
	if got := h.rule(t, key); got.State != "revoking" {
		t.Fatalf("the old rule outlived its grace: %s", got.State)
	}
}
