package control

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func migrationFixture(t *testing.T, n int) (*hopFixture, string) {
	t.Helper()
	h := newHopFixture(t, n)
	h.tunnel(t, "route", 0, nil, []int{1})
	h.create(t, "route")
	h.settle(t)
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	return h, h.user.ID + ":route"
}
func (h *hopFixture) moveEntry(i int) func(map[string]any) {
	return func(p map[string]any) {
		p["entryAgentId"], p["entryAddress"], p["entryAddresses"] = h.agents[i].ID, h.agents[i].Address, []string{h.agents[i].Address}
	}
}
func (h *hopFixture) crossBatch(t *testing.T) map[string]any {
	t.Helper()
	h.tunnel(t, "b", 2, nil, []int{3})
	body := map[string]any{"targetRouteId": "b", "migrationId": "batch-review-01", "graceHours": 1}
	if got := h.migrateRules(t, "route", body); len(got.Accepted) != 1 {
		t.Fatalf("batch: %+v", got)
	}
	h.settle(t)
	return body
}
func TestRelayCrossRouteCurrentReadiness(t *testing.T) {
	for _, kind := range []string{"paused", "revoking", "offline", "disabled", "source recovery", "target recovery", "failed recheck", "batch mismatch", "stale version", "expired"} {
		t.Run(kind, func(t *testing.T) {
			h, key := migrationFixture(t, 4)
			h.crossBatch(t)
			targetKey := h.user.ID + ":b"
			src := h.rule(t, key)
			if src.SourceGraceUntil == 0 {
				t.Fatal("missing grace")
			}
			if kind == "failed recheck" {
				setDonation(t, h.relayV2Fixture, "enforce")
			}
			now := time.Now().UnixMilli()
			if err := h.app.Store.Update(func(s *State) error {
				a, _ := LoadDoc[UserRule](s, "user_rules", key)
				b, _ := LoadDoc[UserRule](s, "user_rules", targetKey)
				a.SourceGraceUntil = now - 1
				switch kind {
				case "paused", "expired":
					b.State = "paused"
				case "revoking":
					relayRevoke(&b, now, true)
				case "offline", "disabled":
					agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[2].ID)
					if kind == "offline" {
						agent.LastSeen = 0
					} else {
						agent.Enabled = false
					}
					if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
						return err
					}
				case "source recovery":
					a.ReconcileState = "recovery_required"
				case "target recovery":
					b.ReconcileState = "recovery_required"
				case "failed recheck":
					b.Verify = &RuleVerify{State: "failed", PassedAt: now - 5000}
				case "stale version":
					b.Version++
				case "batch mismatch":
					b.CrossMigrationID = "another-batch"
				}
				if kind == "expired" {
					s.Users[h.user.ID].ExpiresAt = now - 1
				}
				if err := SaveDoc(s, "user_rules", key, a); err != nil {
					return err
				}
				return SaveDoc(s, "user_rules", targetKey, b)
			}); err != nil {
				t.Fatal(err)
			}
			if kind != "expired" {
				for _, route := range []string{"route", "b"} {
					if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/"+route+"/finalize-migration", nil); w.Code != 409 {
						t.Fatalf("unexpected finalize %s: %d", route, w.Code)
					}
				}
				if err := h.app.Store.View(func(s *State) error {
					for _, r := range ListDocs[UserRule](s, "user_rules") {
						if v := relayRuleView(s, r, false, now).CrossMigration; v != nil && v.DownloadReadyAt != 0 {
							t.Fatal("stale ready button")
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.app.Store.Update(func(s *State) error { return relayCleanup(s, now) }); err != nil {
				t.Fatal(err)
			}
			after := h.rule(t, key)
			if kind == "expired" {
				if after.State != "revoking" || h.rule(t, targetKey).State != "revoking" {
					t.Fatal("expiry blocked")
				}
				return
			}
			if after.State != "active" || after.SealedConfig == "" {
				t.Fatal("live source lost")
			}
			detached := kind == "revoking" || kind == "batch mismatch"
			if detached != (after.MigratedToRuleID == "") {
				t.Fatal("incorrect detachment")
			}
			if kind == "paused" || kind == "offline" {
				if err := h.app.Store.Update(func(s *State) error {
					b, _ := LoadDoc[UserRule](s, "user_rules", targetKey)
					b.State = "active"
					if err := SaveDoc(s, "user_rules", targetKey, b); err != nil {
						return err
					}
					agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[2].ID)
					agent.LastSeen = now
					if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
						return err
					}
					return relayCleanup(s, now+1)
				}); err != nil {
					t.Fatal(err)
				}
				if h.rule(t, key).State != "revoking" {
					t.Fatal("healthy target did not allow retirement")
				}
			}
		})
	}
}

func TestRelayCrossRouteResumeWaitsForFreshACKs(t *testing.T) {
	h, key := migrationFixture(t, 4)
	h.crossBatch(t)
	old := h.rule(t, key)
	pause := func(paused bool) {
		t.Helper()
		if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/b/rules", map[string]any{"paused": paused}); w.Code != 200 {
			t.Fatalf("pause=%v: %d %s", paused, w.Code, w.Body.String())
		}
	}
	pause(true)
	h.editRule(t, key, func(r *UserRule) { r.SourceGraceUntil = time.Now().UnixMilli() - 1 })
	h.settle(t)
	for _, a := range h.agents[:2] {
		if cmd := h.command(t, a.ID+":"+old.ID); cmd.Action != "upsert" {
			t.Fatalf("source stopped while target paused: %s", cmd.Action)
		}
	}
	pause(false)
	if w := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/finalize-migration", nil); w.Code != 409 {
		t.Fatalf("finalize before fresh ACKs: %d", w.Code)
	}
	h.settle(t)
	for _, a := range h.agents[:2] {
		if cmd := h.command(t, a.ID+":"+old.ID); cmd.Action != "revoke" {
			t.Fatalf("overdue source retained after recovery: %s", cmd.Action)
		}
	}
}

func TestRelayRequireFrontAndTopologyChangeAllowsAttachFront(t *testing.T) {
	for _, order := range []string{"same edit", "front first", "entry first", "hop first"} {
		t.Run(order, func(t *testing.T) {
			h, key := migrationFixture(t, 3)
			h.stubFront(nil, nil)
			front := func(p map[string]any) { p["requireFront"] = true }
			hop := func(p map[string]any) { p["hops"] = []RouteStage{h.stage(2)} }
			entry := 0
			switch order {
			case "same edit":
				h.confirmRoute(t, "route", func(p map[string]any) { front(p); hop(p) })
			case "front first":
				h.confirmRoute(t, "route", front)
				h.settle(t)
				h.confirmRoute(t, "route", hop)
			default:
				if order == "entry first" {
					entry = 2
					h.confirmRoute(t, "route", h.moveEntry(2))
				} else {
					h.confirmRoute(t, "route", hop)
				}
				original := h.rule(t, key).Migration.ID
				if x := h.previewRoute(t, "route", front); len(x.Blockers) == 0 {
					t.Fatal("missing conflict in preview")
				}
				if w := h.putRoute(frontSourceAdmin, "route", front); w.Code != 409 {
					t.Fatal("write missed conflict")
				}
				h.confirmRoute(t, "route", func(p map[string]any) { front(p); p["cancelPendingMigration"] = true })
				if m := h.rule(t, key).Migration; m == nil || m.ID == original || m.Mode != "immediate" {
					t.Fatal("missing replacement plan")
				}
			}
			// Do not wait for the next periodic cleanup.
			if w := h.frontOp(t, "attach", frontSourceHost); w.Code != 202 {
				t.Fatalf("attach: %d %s", w.Code, w.Body.String())
			}
			after := h.awaitFrontOp(t, key)
			for _, old := range after.RetiringSegments {
				if old.GraceUntil > time.Now().UnixMilli() {
					t.Fatal("direct entry reopened during mandatory attachment")
				}
			}
			if after.State != "active" || !after.HasFront || after.Segments[0].AgentID != h.agents[entry].ID || after.FrontTargetHost != h.agents[entry].Address {
				t.Fatalf("wrong destination %s, state %s", after.FrontTargetHost, after.State)
			}
		})
	}
}

func TestRelayReprovisionFrontDuringEntryGrace(t *testing.T) {
	h, key := migrationFixture(t, 3)
	h.stubFront(nil, nil)
	if w := h.frontOp(t, "attach", frontSourceHost); w.Code != 202 {
		t.Fatal(w.Code)
	}
	h.awaitFrontOp(t, key)
	h.confirmRoute(t, "route", h.moveEntry(2))
	h.settle(t)
	r := h.rule(t, key)
	if r.Migration == nil || r.Migration.Stage != "tightening_acl" || !r.FrontReprovisionNeeded || len(r.RetiringSegments) != 1 {
		t.Fatal("missing graceful handoff")
	}
	if err := h.app.Store.View(func(s *State) error {
		rt, _ := LoadDoc[Route](s, "routes", "route")
		for _, delta := range []int64{-1000, 1000} {
			now := r.RetiringSegments[0].GraceUntil + delta
			for _, a := range h.agents {
				agent, _ := LoadDoc[RelayAgent](s, "relay_agents", a.ID)
				agent.LastSeen = now
				if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
					return err
				}
			}
			if err := relayFrontOpAllowed(s, r, rt, "reprovision", now); err != nil {
				return err
			}
		}
		r.Migration.ACLHolds = append(r.Migration.ACLHolds, ACLHold{Target: relaySegmentRefOf(r, r.Segments[0])})
		if !relayMigrationBlocksFront(r) {
			t.Fatal("entry hold ignored")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := h.frontOp(t, "reprovision", frontSourceHost); w.Code != 202 {
		t.Fatalf("reprovision: %d %s", w.Code, w.Body.String())
	}
	after := h.awaitFrontOp(t, key)
	if after.FrontReprovisionNeeded || after.FrontTargetHost != h.agents[2].Address {
		t.Fatal("front not moved")
	}
	if h.migrationAction(t, r.ID, "end-grace") != 200 {
		t.Fatal("end grace")
	}
	h.settle(t)
	after = h.rule(t, key)
	if after.Migration != nil || !slices.Equal(after.Segments[1].Runtime.AllowedSources, []string{h.agents[2].Address}) {
		t.Fatal("downstream not narrowed")
	}
}

func TestRelayCancelMigrationRestoresWidenedSourcesAndRetries(t *testing.T) {
	for _, anySource := range []bool{false, true} {
		h := newHopFixture(t, 4)
		h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
		key := h.user.ID + ":route"
		h.create(t, "route")
		h.settle(t)
		before := h.rule(t, key)
		h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{h.stage(1, 3)}; p["allowAnyHopSource"] = anySource })
		planned := h.rule(t, key)
		want := 1
		if anySource {
			want = 2
		}
		if len(planned.Migration.WidenedACLs) != want || len(relaySanitizedRule(planned).Migration.WidenedACLs) > 0 || relayPublicRule(planned).Migration != nil {
			t.Fatal("missing or exposed restore record")
		}
		h.step(t, 2)
		if h.migrationAction(t, before.ID, "cancel-migration") != 200 {
			t.Fatal("cancel failed")
		}
		h.settle(t)
		restored := h.rule(t, key)
		if !slices.Equal(before.Segments[1].Runtime.AllowedSources, restored.Segments[1].Runtime.AllowedSources) || !slices.Equal(before.Segments[2].Runtime.AllowedSources, restored.Segments[2].Runtime.AllowedSources) {
			t.Fatal("sources not restored")
		}
		for _, edit := range []func(map[string]any){func(p map[string]any) { p["enabled"] = false }, func(p map[string]any) { p["admissionsClosed"] = true }} {
			if x := h.previewRoute(t, "route", edit); x.MigratingRuleCount != 0 || len(x.Blockers) > 0 {
				t.Fatal("unexpected retry")
			}
		}
		x := h.confirmRoute(t, "route", func(p map[string]any) {})
		if !x.RequiresConfirm || x.MigratingRuleCount != 1 || x.ImpactLevel != "migration" {
			t.Fatalf("retry: %+v", x)
		}
		h.settle(t)
		if got := h.rule(t, key); got.Migration != nil || !slices.Equal(h.agentsOf(got.Segments), []string{"0", "1", "3", "2"}) {
			t.Fatal("retry did not finish")
		}
	}
}
func TestRelayLegacyCancellationWarns(t *testing.T) {
	h, key := migrationFixture(t, 3)
	h.confirmRoute(t, "route", h.moveEntry(2))
	h.editRule(t, key, func(r *UserRule) { r.Migration.ACLRestoreRecorded = false })
	w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+h.rule(t, key).ID+"/cancel-migration", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "核对来源") {
		t.Fatal(w.Body.String())
	}
}
