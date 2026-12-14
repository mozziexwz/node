package control

import (
	"fmt"
	"net/http"
	"testing"
)

func TestRelayDisablingActiveRouteOrAgentRequiresImpactConfirmation(t *testing.T) {
	disable := func(p map[string]any) { p["enabled"] = false }
	for _, kind := range []string{"route", "agent", "retiring entry", "pending entry"} {
		t.Run(kind, func(t *testing.T) {
			h, key := migrationFixture(t, 3)
			id := h.agents[0].ID
			if kind == "retiring entry" || kind == "pending entry" {
				h.confirmRoute(t, "route", h.moveEntry(2))
				if kind == "retiring entry" {
					h.settle(t)
				} else {
					id = h.agents[2].ID
				}
			}
			var x relayImpact
			var code int
			if kind == "route" {
				x = h.previewRoute(t, "route", disable)
				code = h.putRoute(frontSourceAdmin, "route", disable).Code
			} else {
				x = h.previewAgent(t, id, disable)
				code = h.saveAgent(id, disable).Code
			}
			if x.ImpactLevel != "pause" || x.PausedByPolicyCount != 1 || !x.RequiresConfirm || len(x.Warnings) == 0 || code != 409 {
				t.Fatalf("impact=%+v status=%d", x, code)
			}
			if kind == "route" {
				h.confirmRoute(t, "route", disable)
			} else {
				h.confirmAgent(t, id, disable)
			}
			if kind == "agent" || kind == "route" {
				h.settle(t)
				if got := h.command(t, id+":"+h.rule(t, key).ID); got.Action != "pause" {
					t.Fatalf("command=%s", got.Action)
				}
				if h.audits(t, "relay_"+kind+".enabled") != 1 {
					t.Fatal("missing audit")
				}
			}
		})
	}
	h := newHopFixture(t, 2)
	h.tunnel(t, "empty", 0, nil, []int{1})
	if h.previewRoute(t, "empty", disable).RequiresConfirm || h.putRoute(frontSourceAdmin, "empty", disable).Code != 200 {
		t.Fatal("empty route blocked")
	}
	if h.previewAgent(t, h.agents[0].ID, disable).RequiresConfirm || h.saveAgent(h.agents[0].ID, disable).Code != 200 {
		t.Fatal("empty node blocked")
	}
}

func TestRelayPreviewFingerprintBindsTargetConfigAndOptions(t *testing.T) {
	h, key := migrationFixture(t, 4)
	protocol := func(p map[string]any) { exit := h.stage(1); exit.Protocol = "tls"; p["exit"] = exit }
	for name, edits := range map[string][2]func(map[string]any){
		"grace":    {func(p map[string]any) { h.moveEntry(2)(p); p["graceHours"] = 48 }, func(p map[string]any) { h.moveEntry(2)(p); p["graceHours"] = 0 }},
		"protocol": {func(p map[string]any) { protocol(p); p["parallelProtocol"] = true }, protocol},
		"exit":     {func(p map[string]any) { p["exit"] = h.stage(2) }, func(p map[string]any) { p["exit"] = h.stage(3) }},
		"billing":  {func(p map[string]any) { p["trafficMode"] = "upload" }, func(p map[string]any) { p["trafficMode"] = "upload"; p["applyBillingToExisting"] = true }},
		"replace":  {h.moveEntry(2), func(p map[string]any) { h.moveEntry(2)(p); p["cancelPendingMigration"] = true }},
	} {
		x := h.previewRoute(t, "route", edits[0])
		if len(x.Blockers) > 0 {
			t.Fatalf("%s: %v", name, x.Blockers)
		}
		w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) {
			edits[1](p)
			p["confirmImpact"], p["previewFingerprint"] = true, x.PreviewFingerprint
		})
		if w.Code != 409 {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	id := h.agents[0].ID
	disable := func(p map[string]any) { p["enabled"] = false }
	x := h.previewAgent(t, id, disable)
	if w := h.saveAgent(id, func(p map[string]any) {
		disable(p)
		p["forceSingleStepReplace"] = true
		p["confirmImpact"], p["previewFingerprint"] = true, x.PreviewFingerprint
	}); w.Code != 409 {
		t.Fatalf("changed agent flags: %d", w.Code)
	}
	h.confirmRoute(t, "route", h.moveEntry(2))
	x = h.previewAgent(t, id, disable)
	h.editRule(t, key, func(r *UserRule) { r.Migration.Stage = "verifying_new_exit" })
	if w := h.saveAgent(id, func(p map[string]any) {
		disable(p)
		p["confirmImpact"], p["previewFingerprint"] = true, x.PreviewFingerprint
	}); w.Code != 409 {
		t.Fatal("preview survived migration stage change")
	}
}

func (h *hopFixture) rejectBatch(t *testing.T, source string, body map[string]any) {
	t.Helper()
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/routes/"+source+"/migrate-rules", body)
	if w.Code != 409 {
		t.Fatalf("batch unexpectedly accepted: %d %s", w.Code, w.Body.String())
	}
}
func TestRelayCrossRouteMigrationAdmissionsAndBatchIntegrity(t *testing.T) {
	h, key := migrationFixture(t, 6)
	h.tunnel(t, "b", 2, nil, []int{3})
	h.tunnel(t, "c", 4, nil, []int{5})
	closeAdmissions := func(p map[string]any) { p["admissionsClosed"] = true }
	h.confirmRoute(t, "b", closeAdmissions)
	body := map[string]any{"targetRouteId": "b", "migrationId": "closed-batch", "graceHours": 1}
	h.rejectBatch(t, "route", body)
	h.confirmRoute(t, "b", func(p map[string]any) { p["admissionsClosed"] = false })
	old := h.rule(t, key)
	body["ruleIds"] = []string{old.ID, old.ID, "missing"}
	if len(h.migrateRules(t, "route", body).Accepted) != 1 {
		t.Fatal("first migration failed")
	}
	h.settle(t)
	for field, change := range map[string]any{"targetRouteId": "c", "graceHours": 2, "ruleIds": []string{old.ID}} {
		v := body[field]
		body[field] = change
		h.rejectBatch(t, "route", body)
		body[field] = v
	}
	h.rejectBatch(t, "c", body)
	body["ruleIds"] = []string{"missing", old.ID}
	h.confirmRoute(t, "b", closeAdmissions)
	if len(h.migrateRules(t, "route", body).Ready) != 1 || h.audits(t, "relay_route.migrate_rules") != 1 {
		t.Fatal("refresh changed original batch")
	}
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	if w := commerceTestRequest(h.mux, h.user, http.MethodDelete, "/api/user/routes/b/rules", nil); w.Code != 202 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	h.create(t, "route")
	h.settle(t)
	if rep := h.migrateRules(t, "route", body); len(rep.Completed) != 1 || rep.Completed[0].RuleID != old.ID || len(rep.Accepted) > 0 {
		t.Fatalf("lost archive %+v", rep)
	}
	if got := h.rule(t, key); got.ID == old.ID || got.MigratedToRuleID != "" {
		t.Fatal("retry touched the replacement")
	}
}

func TestRelayCrossRouteBatchUsesEffectiveGrace(t *testing.T) {
	h, key := migrationFixture(t, 4)
	h.tunnel(t, "b", 2, nil, []int{3})
	body := map[string]any{"targetRouteId": "b", "migrationId": "batch-grace", "graceHours": 73}
	if len(h.migrateRules(t, "route", body).Accepted) != 1 || h.rule(t, key).SourceGraceHours != 72 {
		t.Fatal("lost existing grace limit")
	}
	body["graceHours"] = 72
	if len(h.migrateRules(t, "route", body).Accepted) != 1 {
		t.Fatal("same effective grace rejected")
	}
	body["graceHours"] = 71
	h.rejectBatch(t, "route", body)
}

func TestRelayCrossRouteAllRulesReplayExcludesNewRules(t *testing.T) {
	h, key := migrationFixture(t, 4)
	body := h.crossBatch(t)
	old := h.rule(t, key)
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	if w := commerceTestRequest(h.mux, h.user, http.MethodDelete, "/api/user/routes/b/rules", nil); w.Code != 202 {
		t.Fatal(w.Code)
	}
	h.settle(t)
	h.create(t, "route")
	h.settle(t)
	rep := h.migrateRules(t, "route", body)
	if len(rep.Completed) != 1 || rep.Completed[0].RuleID != old.ID || len(rep.Accepted)+len(rep.Skipped)+len(rep.Failed) != 0 || h.rule(t, key).MigratedToRuleID != "" {
		t.Fatalf("unfiltered replay changed scope: %+v", rep)
	}
}

func TestRelayCrossRouteChainOnlyBlockedUntilArchive(t *testing.T) {
	h, key := migrationFixture(t, 6)
	first := h.crossBatch(t)
	h.tunnel(t, "c", 4, nil, []int{5})
	next := map[string]any{"targetRouteId": "c", "migrationId": "batch-second"}
	skipped := func() {
		rep := h.migrateRules(t, "b", next)
		if len(rep.Skipped) != 1 || rep.Skipped[0].Reason != "upstream_migrating" {
			t.Fatalf("expected blocked chain %+v", rep)
		}
	}
	skipped()
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if h.rule(t, key).State != "revoking" {
		t.Fatal("source not retiring")
	}
	next["migrationId"] = "batch-third"
	skipped()
	h.settle(t)
	skipped() // even an all-skipped batch retains its original scope
	next["migrationId"] = "batch-fourth"
	if len(h.migrateRules(t, "b", next).Accepted) != 1 {
		t.Fatal("archived upstream blocked a fresh batch")
	}
	b := h.rule(t, h.user.ID+":b")
	if b.DownloadReadyAt != 0 || b.MigratedFromRuleID != "" || b.SourceGraceUntil != 0 {
		t.Fatal("stale first batch state")
	}
	h.settle(t)
	if len(h.migrateRules(t, "route", first).Completed) != 1 || len(h.migrateRules(t, "b", next).Ready) != 1 {
		t.Fatal("consecutive reports mixed")
	}
}

func TestRelayCrossRouteLegacyAndPruning(t *testing.T) {
	h, key := migrationFixture(t, 4)
	body := h.crossBatch(t)
	id := body["migrationId"].(string)
	if err := h.app.Store.Update(func(s *State) error { DeleteDoc(s, relayBatchCollection, id); return nil }); err != nil {
		t.Fatal(err)
	}
	body["targetRouteId"] = "other"
	h.rejectBatch(t, "route", body)
	body["targetRouteId"] = "b"
	if rep := h.migrateRules(t, "route", body); len(rep.Ready) != 1 {
		t.Fatal("cannot recover old pair")
	}
	if err := h.app.Store.Update(func(s *State) error {
		current, _ := LoadDoc[RelayCrossMigrationBatch](s, relayBatchCollection, id)
		current.CreatedAt = 0
		if err := SaveDoc(s, relayBatchCollection, id, current); err != nil {
			return err
		}
		idx := newRelayRuleIndex(s)
		for i := 1; i <= relayBatchLimit; i++ {
			batch := RelayCrossMigrationBatch{ID: fmt.Sprintf("empty-%04d", i), CreatedAt: int64(i)}
			if err := batch.save(s, idx); err != nil {
				return err
			}
		}
		if len(s.Docs[relayBatchCollection]) != relayBatchLimit {
			t.Fatal("history not trimmed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if rep := h.migrateRules(t, "route", body); len(rep.Ready) != 1 || rep.Ready[0].RuleID != h.rule(t, key).ID {
		t.Fatal("in-flight batch pruned")
	}
	body["migrationId"] = "empty-0001"
	h.rejectBatch(t, "route", body)
}
