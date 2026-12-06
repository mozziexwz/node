package control

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// stage builds a route stage from Agent indexes.
func (h *hopFixture) stage(indexes ...int) RouteStage {
	out := RouteStage{Protocol: "tcp", Strategy: "round"}
	for _, i := range indexes {
		out.AgentIDs = append(out.AgentIDs, h.agents[i].ID)
	}
	return out
}

// routePayload is the stored route as the editor sends it, after edit.
func (f *relayV2Fixture) routePayload(id string, edit func(map[string]any)) map[string]any {
	var route Route
	_ = f.app.Store.View(func(s *State) error { route, _ = LoadDoc[Route](s, "routes", id); return nil })
	raw, _ := json.Marshal(route)
	payload := map[string]any{}
	_ = json.Unmarshal(raw, &payload)
	delete(payload, "allowAnyFrontSource")
	delete(payload, "allowAnyHopSource")
	if payload["name"] == "" {
		payload["name"] = "Test IX"
	}
	if edit != nil {
		edit(payload)
	}
	return payload
}

func (f *relayV2Fixture) previewRoute(t *testing.T, id string, edit func(map[string]any)) relayImpact {
	t.Helper()
	w := commerceTestRequest(f.mux, frontSourceAdmin, http.MethodPost, "/api/admin/routes/"+id+"/preview-save", f.routePayload(id, edit))
	if w.Code != http.StatusOK {
		t.Fatalf("preview %s: %d %s", id, w.Code, w.Body.String())
	}
	var impact relayImpact
	if err := json.Unmarshal(w.Body.Bytes(), &impact); err != nil {
		t.Fatal(err)
	}
	return impact
}

// confirmRoute previews an edit, then saves it with the preview's fingerprint.
func (f *relayV2Fixture) confirmRoute(t *testing.T, id string, edit func(map[string]any)) relayImpact {
	t.Helper()
	impact := f.previewRoute(t, id, edit)
	if len(impact.Blockers) > 0 {
		t.Fatalf("preview of %s blocked: %v", id, impact.Blockers)
	}
	w := f.putRoute(frontSourceAdmin, id, func(p map[string]any) {
		edit(p)
		p["confirmImpact"], p["previewFingerprint"] = true, impact.PreviewFingerprint
	})
	if w.Code != http.StatusOK {
		t.Fatalf("confirmed save of %s: %d %s", id, w.Code, w.Body.String())
	}
	return impact
}

// step syncs one Agent, confirming what it was last issued.
func (h *hopFixture) step(t *testing.T, i int) []relayruntime.V2Command {
	t.Helper()
	issued := h.sync(t, i, h.acks(i)...).Commands
	for _, command := range issued {
		h.last[i][command.RuleID] = command
	}
	return issued
}

func (h *hopFixture) agentsOf(segments []RelaySegment) []string {
	out := []string{}
	for _, seg := range segments {
		for i, agent := range h.agents {
			if agent.ID == seg.AgentID {
				out = append(out, strconv.Itoa(i))
			}
		}
	}
	return out
}

func (h *hopFixture) target(t *testing.T, i int, seg RelaySegment) string {
	t.Helper()
	return net.JoinHostPort(h.agents[i].Address, strconv.Itoa(seg.Runtime.ListenPort))
}

func (h *hopFixture) command(t *testing.T, key string) RelayV2Command {
	t.Helper()
	var command RelayV2Command
	_ = h.app.Store.View(func(s *State) error { command, _ = LoadDoc[RelayV2Command](s, "relay_v2_commands", key); return nil })
	return command
}

func (h *hopFixture) archive(t *testing.T, id string) (UserRule, bool) {
	t.Helper()
	var rule UserRule
	var ok bool
	_ = h.app.Store.View(func(s *State) error { rule, ok = LoadDoc[UserRule](s, "relay_rule_archive", id); return nil })
	return rule, ok
}

func TestRelayExitSwapMigratesBehindTheHopAndRevokesTheOldExitLast(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)
	if before.State != "active" {
		t.Fatalf("rule not active before the change: %s", before.State)
	}
	edit := func(p map[string]any) { p["exit"] = h.stage(3) }

	if w := h.putRoute(frontSourceAdmin, "route", edit); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "预览") {
		t.Fatalf("unconfirmed topology change saved: %d %s", w.Code, w.Body.String())
	}
	if w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) {
		edit(p)
		p["confirmImpact"], p["previewFingerprint"] = true, "stale"
	}); w.Code == http.StatusOK {
		t.Fatal("a save with a stale preview fingerprint was accepted")
	}
	if got := h.rule(t, key); got.Migration != nil || got.Version != before.Version {
		t.Fatal("a refused save changed the rule")
	}
	impact := h.confirmRoute(t, "route", edit)
	if impact.ImpactLevel != "migration" || impact.MigratingRuleCount != 1 || impact.AffectedRuleCount != 1 || !impact.RequiresConfirm || impact.RedownloadRuleCount != 0 {
		t.Fatalf("exit swap impact %+v", impact)
	}

	planned := h.rule(t, key)
	m := planned.Migration
	if m == nil || m.Stage != "preparing_downstream" || len(m.PendingSegments) != 1 || len(m.ACLHolds) != 0 {
		t.Fatalf("exit swap did not start a migration: %+v", m)
	}
	exit := m.PendingSegments[0]
	if exit.AgentID != h.agents[3].ID || exit.DeployID == "" || exit.DeployID == planned.ID || exit.Runtime.ID != exit.DeployID || !exit.Runtime.Billing {
		t.Fatalf("new exit identity %+v", exit)
	}
	if got := h.agentsOf(planned.Segments); !slices.Equal(got, []string{"0", "1", "2"}) {
		t.Fatalf("running topology changed before the cutover: %v", got)
	}

	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || len(after.RetiringSegments) != 0 || after.State != "active" {
		t.Fatalf("migration did not finish: state %s migration %+v retiring %d", after.State, after.Migration, len(after.RetiringSegments))
	}
	if got := h.agentsOf(after.Segments); !slices.Equal(got, []string{"0", "1", "3"}) {
		t.Fatalf("running topology after the cutover %v", got)
	}
	hop := after.Segments[1]
	if hop.DeployID != "" || hop.Runtime.ID != after.ID || hop.Runtime.ListenPort != before.Segments[1].Runtime.ListenPort {
		t.Fatal("the kept hop lost its identity or port")
	}
	if !slices.Equal(hop.Runtime.Targets, []string{h.target(t, 3, after.Segments[2])}) {
		t.Fatalf("the hop does not forward to the new exit: %v", hop.Runtime.Targets)
	}
	if hop.ConfigGeneration <= before.Segments[1].ConfigGeneration {
		t.Fatal("the hop kept its old command instead of switching")
	}
	if after.Segments[2].DeployID != exit.DeployID || !slices.Equal(after.Segments[2].Runtime.AllowedSources, []string{h.agents[1].Address}) {
		t.Fatalf("the new exit %+v", after.Segments[2])
	}
	// The entry only takes the new rule version: same runtime, no restart.
	if entry := after.Segments[0]; entry.Runtime.ListenPort != before.Segments[0].Runtime.ListenPort || entry.RuntimeHash != before.Segments[0].RuntimeHash || entry.DeployID != "" {
		t.Fatal("the entry was reconfigured by an exit swap")
	}

	old := h.command(t, h.agents[2].ID+":"+after.ID)
	if old.Action != "revoke" || old.AckState != "stopped" {
		t.Fatalf("old exit command %s/%s", old.Action, old.AckState)
	}
	archived, ok := h.archive(t, after.ID)
	if !ok || archived.State != "revoked" || len(archived.Segments) != 1 || archived.Segments[0].AgentID != h.agents[2].ID || archived.BusinessRuleID != "" {
		t.Fatalf("old exit stop proof not archived under the rule: %+v", archived)
	}
	var grant RelayBillingGrantV2
	_ = h.app.Store.View(func(s *State) error {
		for _, g := range ListDocs[RelayBillingGrantV2](s, "relay_v2_billing_grants") {
			if g.RuleID == exit.DeployID {
				grant = g
			}
		}
		return nil
	})
	if grant.ID == "" || grant.BusinessRuleID != after.ID || !grant.Billing || grant.AgentID != h.agents[3].ID {
		t.Fatalf("new exit billing grant %+v", grant)
	}
	if relayGrantBusinessRuleID(grant) != after.ID {
		t.Fatal("grant usage is not counted on the business rule")
	}
}

func TestRelayHopInsertWidensTheExitThenNarrowsItAfterTheEntrySwitches(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, nil, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)
	entryAddress, hopAddress := h.agents[0].Address, h.agents[1].Address
	if !slices.Equal(before.Segments[1].Runtime.AllowedSources, []string{entryAddress}) {
		t.Fatalf("exit sources before %v", before.Segments[1].Runtime.AllowedSources)
	}

	impact := h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{h.stage(1)} })
	if impact.ImpactLevel != "migration" || impact.MaxReconnects != 3 || len(impact.Warnings) == 0 {
		t.Fatalf("hop insert impact %+v", impact)
	}
	planned := h.rule(t, key)
	m := planned.Migration
	if m == nil || len(m.PendingSegments) != 1 || len(m.ACLHolds) != 1 || m.PendingSegments[0].Runtime.Billing {
		t.Fatalf("hop insert plan %+v", m)
	}
	if hold := m.ACLHolds[0]; hold.Target.AgentID != h.agents[2].ID || !slices.Equal(hold.FinalSources, []string{hopAddress}) || !slices.Equal(hold.OriginalSources, []string{entryAddress}) {
		t.Fatalf("exit hold %+v", hold)
	}
	if got := planned.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{entryAddress, hopAddress}) {
		t.Fatalf("the kept exit is not widened before the cutover: %v", got)
	}

	// Cutover once the new hop runs and the exit admits it: the entry now
	// forwards to the hop, and the exit stays widened until the entry
	// confirms it switched.
	h.step(t, 1)
	h.step(t, 2)
	if got := h.rule(t, key); got.Migration == nil || got.Migration.Stage != "preparing_downstream" {
		t.Fatal("cutover before the exit admitted the new hop")
	}
	h.step(t, 1)
	h.step(t, 2)
	cut := h.rule(t, key)
	if cut.Migration == nil || cut.Migration.Stage != "tightening_acl" {
		t.Fatalf("no cutover once the hop was ready: %+v", cut.Migration)
	}
	if got := h.agentsOf(cut.Segments); !slices.Equal(got, []string{"0", "1", "2"}) {
		t.Fatalf("running topology after the cutover %v", got)
	}
	if got := cut.Segments[2].Runtime.AllowedSources; !slices.Equal(got, []string{entryAddress, hopAddress}) {
		t.Fatalf("the exit narrowed before the entry switched: %v", got)
	}
	waits := cut.Migration.ACLHolds[0].WaitUpstreams
	if len(waits) != 1 || waits[0].AgentID != h.agents[0].ID || waits[0].RequiredGeneration <= before.Segments[0].ConfigGeneration {
		t.Fatalf("exit hold barrier %+v", waits)
	}

	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || after.State != "active" || len(after.RetiringSegments) != 0 {
		t.Fatalf("hop insert did not finish: %s %+v", after.State, after.Migration)
	}
	if got := after.Segments[2].Runtime.AllowedSources; !slices.Equal(got, []string{hopAddress}) {
		t.Fatalf("the exit did not narrow to the hop: %v", got)
	}
	if !slices.Equal(after.Segments[0].Runtime.Targets, []string{h.target(t, 1, after.Segments[1])}) || !slices.Equal(after.Segments[1].Runtime.Targets, []string{h.target(t, 2, after.Segments[2])}) {
		t.Fatal("the chain does not run entry → hop → exit")
	}
	if got := billingLayout(after); !slices.Equal(got, []bool{false, false, true}) {
		t.Fatalf("billing after the hop insert %v", got)
	}
	if after.Segments[2].Runtime.ListenPort != before.Segments[1].Runtime.ListenPort || after.Segments[2].DeployID != "" {
		t.Fatal("the kept exit was redeployed")
	}
}

func TestRelayTwoLeavingNodesWaitForTheirUpstreamChain(t *testing.T) {
	h := newHopFixture(t, 5)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)

	h.confirmRoute(t, "route", func(p map[string]any) {
		p["hops"] = []RouteStage{h.stage(3)}
		p["exit"] = h.stage(4)
	})
	// Prepare: the new exit first, then the new hop that forwards to it.
	for round := 0; round < 4; round++ {
		h.step(t, 4)
		h.step(t, 3)
	}
	cut := h.rule(t, key)
	if cut.Migration != nil || len(cut.RetiringSegments) != 2 {
		t.Fatalf("cutover %+v retiring %d", cut.Migration, len(cut.RetiringSegments))
	}
	for _, r := range cut.RetiringSegments {
		if len(r.WaitUpstreams) != 1 || r.WaitUpstreams[0].AgentID != h.agents[0].ID || r.WaitUpstreams[0].RequiredGeneration <= before.Segments[0].ConfigGeneration {
			t.Fatalf("leaving %s waits %+v, want the entry", r.AgentID, r.WaitUpstreams)
		}
	}
	// Until the entry confirms it switched, neither leaving node is revoked,
	// even the exit whose own upstream also leaves.
	for round := 0; round < 3; round++ {
		for _, i := range []int{1, 2, 3, 4} {
			for _, command := range h.step(t, i) {
				if command.Action == "revoke" {
					t.Fatalf("Agent %d revoked before the entry switched", i)
				}
			}
		}
	}
	h.settle(t)
	after := h.rule(t, key)
	if len(after.RetiringSegments) != 0 || after.State != "active" {
		t.Fatalf("leaving nodes not retired: %d %s", len(after.RetiringSegments), after.State)
	}
	if got := h.agentsOf(after.Segments); !slices.Equal(got, []string{"0", "3", "4"}) {
		t.Fatalf("running topology %v", got)
	}
	archived, _ := h.archive(t, after.ID)
	if got := h.agentsOf(archived.Segments); len(got) != 2 || !slices.Contains(got, "1") || !slices.Contains(got, "2") {
		t.Fatalf("archived stop proofs %v", got)
	}
}

func TestRelayLeavingExitStaysWhileItsKeptUpstreamIsSilent(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)

	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	h.step(t, 3)
	h.step(t, 3)
	if cut := h.rule(t, key); cut.Migration != nil || len(cut.RetiringSegments) != 1 {
		t.Fatal("no cutover once the new exit was ready")
	}
	for round := 0; round < 4; round++ {
		for _, i := range []int{0, 2, 3} {
			for _, command := range h.step(t, i) {
				if command.Action == "revoke" {
					t.Fatal("the old exit was revoked while its upstream still sends to it")
				}
			}
		}
	}
	if hop := h.step(t, 1); len(hop) != 1 || hop[0].Action != "upsert" {
		t.Fatalf("the hop was not switched to the new exit: %+v", hop)
	}
	h.step(t, 1)
	revoked := false
	for _, command := range h.step(t, 2) {
		revoked = revoked || command.Action == "revoke"
	}
	if !revoked {
		t.Fatal("the old exit was not revoked once the hop confirmed the switch")
	}
	h.step(t, 2)
	if after := h.rule(t, key); len(after.RetiringSegments) != 0 {
		t.Fatal("the revoked exit was not archived")
	}
}

func TestRelayHopParameterChangeAppliesInPlace(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2, 3})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)

	impact := h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2, 3)
		exit.Strategy = "fifo"
		p["exit"] = exit
	})
	if impact.ImpactLevel != "reconnect" || impact.InPlaceRuleCount != 1 || impact.MigratingRuleCount != 0 {
		t.Fatalf("strategy change impact %+v", impact)
	}
	changed := h.rule(t, key)
	if changed.Migration != nil || changed.Segments[1].Runtime.Strategy != "fifo" || changed.Version != before.Version+1 {
		t.Fatalf("strategy not applied in place: %+v", changed.Segments[1].Runtime)
	}
	h.settle(t)
	if after := h.rule(t, key); after.State != "active" || len(after.RetiringSegments) != 0 || after.Segments[1].DeployID != "" {
		t.Fatal("an in-place change redeployed a segment")
	}
}

func TestRelayRouteMetadataEditNeedsNoConfirmation(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	h.create(t, "route")
	h.settle(t)
	impact := h.previewRoute(t, "route", func(p map[string]any) { p["name"] = "renamed" })
	if impact.RequiresConfirm || impact.ImpactLevel != "none" || impact.PreviewFingerprint == "" {
		t.Fatalf("rename impact %+v", impact)
	}
	if w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) { p["name"] = "renamed" }); w.Code != http.StatusOK {
		t.Fatalf("rename refused: %d %s", w.Code, w.Body.String())
	}
	if got := h.rule(t, h.user.ID+":route"); got.RouteName != "renamed" {
		t.Fatalf("rule route name %q", got.RouteName)
	}
}

func TestRelayPreviewChangesNothingAndBlocksAnOfflineNewNode(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before, route := h.rule(t, key), h.storedRoute(t, "route")
	edit := func(p map[string]any) { p["exit"] = h.stage(3) }
	if impact := h.previewRoute(t, "route", edit); impact.ImpactLevel != "migration" {
		t.Fatalf("preview %+v", impact)
	}
	if got := h.rule(t, key); got.Migration != nil || got.Version != before.Version || h.storedRoute(t, "route").Version != route.Version {
		t.Fatal("a preview changed the rule or the route")
	}
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[3].ID)
		agent.LastSeen = 0
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	}); err != nil {
		t.Fatal(err)
	}
	impact := h.previewRoute(t, "route", edit)
	if impact.ImpactLevel != "blocked" || len(impact.Blockers) != 1 || !strings.Contains(impact.Blockers[0], "在线") {
		t.Fatalf("offline new node not blocked: %+v", impact)
	}
}

func TestRelayPreviewFingerprintFollowsTheRules(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	edit := func(p map[string]any) { p["exit"] = h.stage(3) }
	first := h.previewRoute(t, "route", edit)
	if again := h.previewRoute(t, "route", edit); again.PreviewFingerprint != first.PreviewFingerprint {
		t.Fatal("the fingerprint is not stable")
	}
	if err := h.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", key)
		rule.Version++
		return SaveDoc(s, "user_rules", key, rule)
	}); err != nil {
		t.Fatal(err)
	}
	if moved := h.previewRoute(t, "route", edit); moved.PreviewFingerprint == first.PreviewFingerprint {
		t.Fatal("the fingerprint ignored a rule change")
	}
	w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) {
		edit(p)
		p["confirmImpact"], p["previewFingerprint"] = true, first.PreviewFingerprint
	})
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "重新预览") {
		t.Fatalf("a save against an outdated preview: %d %s", w.Code, w.Body.String())
	}
}

func TestRelayMigrationBlocksTheBackupPause(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	codes := func() []string {
		var report BackupPauseReport
		_ = h.app.Store.View(func(s *State) error { report = backupPausePreflight(s, time.Now().UnixMilli()); return nil })
		out := []string{}
		for _, b := range report.Blockers {
			out = append(out, b.Code)
		}
		return out
	}
	if got := codes(); !slices.Contains(got, "migration_in_progress") {
		t.Fatalf("a preparing migration does not block the pause: %v", got)
	}
	// After the cutover the old exit still holds its port until revoked.
	h.step(t, 3)
	h.step(t, 3)
	if cut := h.rule(t, key); cut.Migration != nil || len(cut.RetiringSegments) != 1 {
		t.Fatal("no cutover")
	}
	if got := codes(); !slices.Contains(got, "migration_in_progress") {
		t.Fatalf("an unconfirmed leaving segment does not block the pause: %v", got)
	}
	h.settle(t)
	if got := codes(); slices.Contains(got, "migration_in_progress") {
		t.Fatalf("a finished migration still blocks the pause: %v", got)
	}
}

func TestRelayRuleDeletionDuringMigrationRevokesEveryIdentity(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	rule := h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	h.step(t, 3) // the new exit is issued but never confirmed
	deploy := h.rule(t, key).Migration.PendingSegments[0].DeployID
	if w := commerceTestRequest(h.mux, h.user, http.MethodDelete, "/api/user/routes/route/rules", nil); w.Code >= 300 {
		t.Fatalf("delete rule: %d %s", w.Code, w.Body.String())
	}
	h.settle(t)
	if _, live := LoadDocView[UserRule](h.app, "user_rules", key); live {
		t.Fatal("the deleted rule was not archived")
	}
	business, ok := h.archive(t, rule.ID)
	if !ok || len(business.Segments) != 3 {
		t.Fatalf("business archive %+v", business)
	}
	prepared, ok := h.archive(t, deploy)
	if !ok || prepared.BusinessRuleID != rule.ID || len(prepared.Segments) != 1 || prepared.Segments[0].AgentID != h.agents[3].ID || prepared.TrafficBytes != 0 {
		t.Fatalf("prepared segment archive %+v", prepared)
	}
	if c := h.command(t, h.agents[3].ID+":"+deploy); c.Action != "revoke" || c.AckState != "stopped" {
		t.Fatalf("prepared segment command %s/%s", c.Action, c.AckState)
	}
}

func TestRelayArchiveMergeKeepsEveryStopProof(t *testing.T) {
	a, _, user := commerceTestApp(t)
	rule := UserRule{ID: commerceID(), UserID: user.ID, RouteID: "r", TrafficBytes: 42}
	seg := func(agent, id string) RelaySegment {
		return RelaySegment{AgentID: agent, AckState: "stopped", StopConfirmed: true, Runtime: relayruntime.Rule{ID: id, Version: 1}}
	}
	deploy := commerceID()
	if err := a.Store.Update(func(s *State) error {
		if err := mergeRelayRuleArchive(s, rule.ID, rule, []RelaySegment{seg("a", rule.ID)}); err != nil {
			return err
		}
		if err := mergeRelayRuleArchive(s, rule.ID, rule, []RelaySegment{seg("b", rule.ID), seg("a", rule.ID)}); err != nil {
			return err
		}
		return mergeRelayRuleArchive(s, deploy, rule, []RelaySegment{seg("c", deploy)})
	}); err != nil {
		t.Fatal(err)
	}
	_ = a.Store.View(func(s *State) error {
		business, _ := LoadDoc[UserRule](s, "relay_rule_archive", rule.ID)
		if len(business.Segments) != 2 || business.TrafficBytes != 42 || business.BusinessRuleID != "" || business.State != "revoked" {
			t.Fatalf("business archive %+v", business)
		}
		other, _ := LoadDoc[UserRule](s, "relay_rule_archive", deploy)
		if other.ID != deploy || other.BusinessRuleID != rule.ID || other.TrafficBytes != 0 || len(other.Segments) != 1 {
			t.Fatalf("deploy archive %+v", other)
		}
		return nil
	})
}

// LoadDocView reads one document outside a transaction.
func LoadDocView[T any](a *App, collection, key string) (T, bool) {
	var out T
	var ok bool
	_ = a.Store.View(func(s *State) error { out, ok = LoadDoc[T](s, collection, key); return nil })
	return out, ok
}

func TestRelayBillingChangeReachesExistingRulesOnlyWhenAsked(t *testing.T) {
	h := newHopFixture(t, 2)
	h.tunnel(t, "route", 0, nil, []int{1})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	before := h.rule(t, key)
	beforeExit := h.command(t, h.agents[1].ID+":"+before.ID)
	billing := func(p map[string]any) { p["trafficMode"], p["trafficMultiplierPermille"] = "upload", 2000 }

	impact := h.previewRoute(t, "route", billing)
	if impact.RequiresConfirm || impact.BillingRuleCount != 0 || !strings.Contains(strings.Join(impact.Warnings, ""), "之后新建") {
		t.Fatalf("billing change for new rules only: %+v", impact)
	}
	if w := h.putRoute(frontSourceAdmin, "route", billing); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if got := h.rule(t, key); got.TrafficMode != "both" || got.TrafficMultiplierPermille != 1000 || got.Version != before.Version {
		t.Fatal("an existing rule lost its billing snapshot")
	}

	sync := func(p map[string]any) {
		p["trafficMode"], p["trafficMultiplierPermille"] = "download", 1500
		p["applyBillingToExisting"] = true
	}
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[1].ID)
		agent.AccountingDegraded = true
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	}); err != nil {
		t.Fatal(err)
	}
	if blocked := h.previewRoute(t, "route", sync); blocked.ImpactLevel != "blocked" || !strings.Contains(strings.Join(blocked.Blockers, ""), "计量已降级") {
		t.Fatalf("billing sync through a degraded node: %+v", blocked)
	}
	if err := h.app.Store.Update(func(s *State) error {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[1].ID)
		agent.AccountingDegraded = false
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	}); err != nil {
		t.Fatal(err)
	}
	impact = h.confirmRoute(t, "route", sync)
	if impact.ImpactLevel != "metadata" || impact.BillingRuleCount != 1 || !impact.RequiresConfirm {
		t.Fatalf("billing sync impact %+v", impact)
	}
	changed := h.rule(t, key)
	if changed.TrafficMode != "download" || changed.TrafficMultiplierPermille != 1500 || changed.Version != before.Version+1 {
		t.Fatalf("billing not synced: %s %d v%d", changed.TrafficMode, changed.TrafficMultiplierPermille, changed.Version)
	}
	h.settle(t)
	after := h.rule(t, key)
	exit := h.command(t, h.agents[1].ID+":"+after.ID)
	if after.State != "active" || exit.RuntimeHash != beforeExit.RuntimeHash || exit.BillingPeriodID == beforeExit.BillingPeriodID || exit.Generation <= beforeExit.Generation {
		t.Fatalf("billing sync was not a metadata update: state %s hash same %v period same %v", after.State, exit.RuntimeHash == beforeExit.RuntimeHash, exit.BillingPeriodID == beforeExit.BillingPeriodID)
	}
}

func TestRelayLevelTighteningNeedsConfirmationAndPausesRules(t *testing.T) {
	h := newHopFixture(t, 2)
	h.tunnel(t, "route", 0, nil, []int{1})
	key := h.user.ID + ":route"
	rule := h.create(t, "route")
	h.settle(t)
	raise := func(p map[string]any) { p["level"] = 3 }
	if w := h.putRoute(frontSourceAdmin, "route", raise); w.Code == http.StatusOK {
		t.Fatal("a level change pausing rules saved without confirmation")
	}
	impact := h.confirmRoute(t, "route", raise)
	if impact.ImpactLevel != "pause" || impact.PausedByPolicyCount != 1 || impact.AffectedRuleCount != 0 {
		t.Fatalf("level impact %+v", impact)
	}
	if n := h.audits(t, "relay_route.level"); n != 1 {
		t.Fatalf("level change audited %d times", n)
	}
	h.settle(t)
	if c := h.command(t, h.agents[0].ID+":"+rule.ID); c.Action != "pause" || c.Reason != "entitlement_level" {
		t.Fatalf("entry after the level change: %s %s", c.Action, c.Reason)
	}
	if got := h.rule(t, key); got.State == "revoking" || got.Migration != nil {
		t.Fatal("a level change did more than pause")
	}
}

func (h *hopFixture) migrationAction(t *testing.T, ruleID, action string) int {
	t.Helper()
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+ruleID+"/"+action, nil)
	return w.Code
}

// awaitRule polls until cond holds for the stored rule.
func (h *hopFixture) awaitRule(t *testing.T, key string, cond func(UserRule) bool) UserRule {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rule := h.rule(t, key); cond(rule) {
			return rule
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("rule did not reach the expected state")
	return UserRule{}
}

func TestRelayNewExitIsCheckedBeforeTrafficMovesToIt(t *testing.T) {
	h := newHopFixture(t, 4)
	h.requests[3].Capabilities = append(h.requests[3].Capabilities, relayruntime.TargetProbeCapability)
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	h.step(t, 3)
	h.step(t, 3)
	verifying := h.rule(t, key)
	if verifying.Migration == nil || verifying.Migration.Stage != "verifying_new_exit" {
		t.Fatalf("no exit check before the cutover: %+v", verifying.Migration)
	}
	deploy := verifying.Migration.PendingSegments[0].DeployID

	answer := func(status string) {
		t.Helper()
		h.app.relayCheckMigrationExits(context.Background())
		out := h.sync(t, 3, h.acks(3)...)
		if len(out.TargetProbes) != 1 || out.TargetProbes[0].RuleID != deploy || out.TargetProbes[0].Target != "1.1.1.1:12345" {
			t.Fatalf("the new exit was not asked to check the target under its own identity: %+v", out.TargetProbes)
		}
		h.requests[3].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: out.TargetProbes[0].ID, RuleID: deploy, Status: status, LatencyMS: 5}}
		h.step(t, 3)
		h.requests[3].TargetProbeResults = nil
	}
	answer("failed")
	failed := h.awaitRule(t, key, func(r UserRule) bool { return r.Migration != nil && r.Migration.ProbeFailures == 1 })
	if failed.Migration.Stage != "verifying_new_exit" || failed.Migration.ProbeMessage == "" || h.agentsOf(failed.Segments)[2] != "2" {
		t.Fatal("traffic moved to an exit that failed its check")
	}
	answer("success")
	h.awaitRule(t, key, func(r UserRule) bool { return r.Migration == nil || len(r.Migration.VerifiedExits) == 1 })
	h.settle(t)
	if after := h.rule(t, key); after.Migration != nil || !slices.Equal(h.agentsOf(after.Segments), []string{"0", "1", "3"}) || len(after.RetiringSegments) != 0 {
		t.Fatalf("no cutover after a passing check: %v", h.agentsOf(after.Segments))
	}
}

func TestRelayAdministratorCancelsAMigrationBeforeItsCutover(t *testing.T) {
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, nil, []int{2})
	key := h.user.ID + ":route"
	rule := h.create(t, "route")
	h.settle(t)
	entryAddress := h.agents[0].Address
	h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{h.stage(1)} })
	h.step(t, 1) // the hop is issued, never confirmed
	if code := h.migrationAction(t, rule.ID, "cancel-migration"); code != http.StatusOK {
		t.Fatalf("cancel: %d", code)
	}
	cancelled := h.rule(t, key)
	if cancelled.Migration != nil || len(cancelled.RetiringSegments) != 1 || !cancelled.RetiringSegments[0].ForceRevoke {
		t.Fatalf("cancelled migration %+v retiring %d", cancelled.Migration, len(cancelled.RetiringSegments))
	}
	if got := cancelled.Segments[1].Runtime.AllowedSources; !slices.Equal(got, []string{entryAddress}) {
		t.Fatalf("the widened exit was not restored: %v", got)
	}
	if code := h.migrationAction(t, rule.ID, "cancel-migration"); code != http.StatusConflict {
		t.Fatal("cancelled a migration that no longer exists")
	}
	h.settle(t)
	after := h.rule(t, key)
	if after.State != "active" || len(after.RetiringSegments) != 0 || !slices.Equal(h.agentsOf(after.Segments), []string{"0", "2"}) {
		t.Fatalf("rule after the cancel: %s %v", after.State, h.agentsOf(after.Segments))
	}
	if c := h.command(t, h.agents[1].ID+":"+cancelled.RetiringSegments[0].DeployID); c.Action != "revoke" || c.AckState != "stopped" {
		t.Fatalf("prepared hop command %s/%s", c.Action, c.AckState)
	}
	if n := h.audits(t, "relay_rule.migration.cancel-migration"); n != 1 {
		t.Fatalf("cancel audited %d times", n)
	}
}

func TestRelayAdministratorForcesALeavingExitOutPastASilentUpstream(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	rule := h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	h.step(t, 3)
	h.step(t, 3)
	if code := h.migrationAction(t, rule.ID, "force-retire"); code != http.StatusOK {
		t.Fatalf("force retire: %d", code)
	}
	revoked := false
	for _, command := range h.step(t, 2) {
		revoked = revoked || command.Action == "revoke"
	}
	if !revoked {
		t.Fatal("a forced retirement still waited for the silent hop")
	}
	h.step(t, 2)
	if after := h.rule(t, key); len(after.RetiringSegments) != 0 {
		t.Fatal("the forced exit was not archived")
	}
	if code := h.migrationAction(t, rule.ID, "end-grace"); code != http.StatusConflict {
		t.Fatal("ended a grace period that does not exist")
	}
}

func TestRelayHopProtocolSwitchInPlaceOrInParallel(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(map[bool]string{false: "in_place", true: "parallel"}[parallel], func(t *testing.T) {
			h := newHopFixture(t, 2)
			h.tunnel(t, "route", 0, nil, []int{1})
			key := h.user.ID + ":route"
			before := h.create(t, "route")
			h.settle(t)
			impact := h.confirmRoute(t, "route", func(p map[string]any) {
				exit := h.stage(1)
				exit.Protocol = "tls"
				p["exit"] = exit
				if parallel {
					p["parallelProtocol"] = true
				}
			})
			window := strings.Contains(strings.Join(impact.Warnings, ""), "短时中断窗口")
			if parallel && (impact.MigratingRuleCount != 1 || window) || !parallel && (impact.InPlaceRuleCount != 1 || !window) {
				t.Fatalf("protocol switch impact %+v", impact)
			}
			h.settle(t)
			after := h.rule(t, key)
			exit := after.Segments[1]
			if after.State != "active" || after.Migration != nil || len(after.RetiringSegments) != 0 || exit.Runtime.Protocol != "tls" || exit.Runtime.TLSCertificate == "" || exit.SealedTLSKey == "" || after.TLSExpiresAt == 0 {
				t.Fatalf("exit after the switch: %s %+v", after.State, exit.Runtime)
			}
			if parallel == (exit.DeployID == "") || !parallel && exit.Runtime.ListenPort != before.Segments[1].Runtime.ListenPort {
				t.Fatalf("parallel %v: exit identity %q port %d", parallel, exit.DeployID, exit.Runtime.ListenPort)
			}
			pins := after.Segments[0].Runtime.TargetTLS
			if len(pins) != 1 || pins[0].CA != exit.Runtime.TLSCertificate || pins[0].ServerName != relayTLSServerName(exit.AgentID, exit.effectiveRuleID(after.ID)) {
				t.Fatalf("entry does not pin the exit identity: %+v", pins)
			}
		})
	}
}

func TestRelayRouteEditSupersedesAMigrationNotYetCutOver(t *testing.T) {
	h := newHopFixture(t, 5)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	first := h.rule(t, key).Migration.PendingSegments[0]
	again := func(p map[string]any) { p["exit"] = h.stage(4) }
	if impact := h.previewRoute(t, "route", again); !strings.Contains(strings.Join(impact.Blockers, ""), "取消未切流的切换") {
		t.Fatalf("an edit over a pending migration: %+v", impact)
	}
	h.confirmRoute(t, "route", func(p map[string]any) {
		again(p)
		p["cancelPendingMigration"] = true
	})
	superseded := h.rule(t, key)
	if superseded.Migration == nil || superseded.Migration.PendingSegments[0].AgentID != h.agents[4].ID || len(superseded.RetiringSegments) != 1 || superseded.RetiringSegments[0].DeployID != first.DeployID {
		t.Fatalf("superseded migration %+v", superseded.Migration)
	}
	h.settle(t)
	after := h.rule(t, key)
	if after.Migration != nil || len(after.RetiringSegments) != 0 || !slices.Equal(h.agentsOf(after.Segments), []string{"0", "1", "4"}) {
		t.Fatalf("rule after the superseding edit: %v", h.agentsOf(after.Segments))
	}
}

func TestRelayMemberSeesAChangeWithoutItsNodes(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	rule := h.create(t, "route")
	h.settle(t)
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	w := commerceTestRequest(h.mux, h.user, http.MethodGet, "/api/user/rules", nil)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, `"migrating":true`) || !strings.Contains(body, `"migrationStage":"preparing_downstream"`) {
		t.Fatalf("member rule list during a change: %d %s", w.Code, body)
	}
	for _, secret := range []string{"pendingSegments", "deployId", h.agents[3].ID, h.agents[3].Address, "migrationMessage", "retiringPending"} {
		if strings.Contains(body, secret) {
			t.Fatalf("member rule list leaks %q", secret)
		}
	}
	admin := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodGet, "/api/admin/user-rules/"+rule.ID, nil)
	if admin.Code != http.StatusOK || !strings.Contains(admin.Body.String(), `"migrationStage":"preparing_downstream"`) || strings.Contains(admin.Body.String(), "sealedConfig\":\"") {
		t.Fatalf("administrator rule view: %d %s", admin.Code, admin.Body.String())
	}
}
