package control

import (
	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
	"testing"
	"time"
)

func TestRelayRouteGuardReorderAndFamily(t *testing.T) {
	for _, anySource := range []bool{false, true} {
		h := newHopFixture(t, 5)
		h.tunnel(t, "route", 0, [][]int{{1}, {2}, {3}}, []int{4})
		if anySource {
			h.confirmRoute(t, "route", func(p map[string]any) { p["allowAnyHopSource"] = true })
		}
		h.create(t, "route")
		h.settle(t)
		for _, order := range [][]int{{2, 1, 3}, {2, 3, 1}} {
			edit := func(p map[string]any) {
				p["hops"] = []RouteStage{h.stage(order[0]), h.stage(order[1]), h.stage(order[2])}
				p["allowAnyHopSource"] = anySource
			}
			before := recoveryState(t, h.app)
			if imp := h.previewRoute(t, "route", edit); imp.ImpactLevel != "blocked" {
				t.Errorf("unsafe hop reorder allowed %v", order)
			}
			if w := h.putRoute(frontSourceAdmin, "route", edit); w.Code == 200 {
				t.Fatal("unsafe save")
			}
			if before != recoveryState(t, h.app) {
				t.Fatal("blocked operation mutated state")
			}
		}
	}
	h, key := migrationFixture(t, 3)
	h.editRule(t, key, func(r *UserRule) {
		r.HasFront = true
		r.FrontHost = "2606:4700:4700::1111"
		r.FrontTargetHost = "2606:4700:4700::1001"
	})
	if imp := h.previewRoute(t, "route", h.moveEntry(2)); imp.ImpactLevel != "blocked" {
		t.Error("v6 front incompatible with v4 entry")
	}
}

func TestHistoricalFrontNoticeOnlyOnEntryChanges(t *testing.T) {
	h, key := autoEntryTunnel(t)
	if e := h.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[UserRule](s, "user_rules", key)
		r.HasFront = true
		r.EntryAddress = ""
		r.FrontTargetHost = ""
		r.FrontHost = ""
		r.Segments[0].Runtime.AllowedSources = nil
		route, _ := LoadDoc[Route](s, "routes", "route")
		route.AllowAnyFrontSource = true
		if e := SaveDoc(s, "routes", "route", route); e != nil {
			return e
		}
		if e := SaveDoc(s, "user_rules", key, r); e != nil {
			return e
		}
		updated := route
		updated.EntryAddresses = append(append([]string{}, route.EntryAddresses...), replacementIP)
		c, e := h.app.relayPlanRuleChange(s, r, updated, relayPlanOptions{OldRoute: &route, Now: time.Now().UnixMilli()})
		if e != nil || !c.FrontRedeploy || !c.Rule.FrontReprovisionNeeded {
			t.Fatalf("missed secondary entry: %v", e)
		}
		updated.AllowAnyFrontSource = false
		if _, e = h.app.relayPlanRuleChange(s, r, updated, relayPlanOptions{OldRoute: &route, Now: time.Now().UnixMilli()}); e == nil {
			t.Fatal("unavailable front must not bypass source restriction")
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	h.confirmAgent(t, h.agents[1].ID, func(p map[string]any) { p["address"], p["addresses"] = replacementIP, []string{replacementIP} })
	if h.rule(t, key).FrontReprovisionNeeded {
		t.Fatal("exit-only edit requested front reinstall")
	}
	h.settle(t)
	if err := h.app.Store.Update(func(s *State) error {
		route, _ := LoadDoc[Route](s, "routes", "route")
		route.EntryAuto = false
		route.EntryAddress = h.agents[0].Address
		route.EntryAddresses = []string{route.EntryAddress}
		return SaveDoc(s, "routes", "route", route)
	}); err != nil {
		t.Fatal(err)
	}
	h.confirmAgent(t, h.agents[0].ID, func(p map[string]any) {
		p["addresses"] = []string{h.agents[0].Address, "9.9.9.9"}
	})
	if h.rule(t, key).FrontReprovisionNeeded {
		t.Fatal("an unused node address changed an explicitly pinned front")
	}
}
func TestRelayVerifyOnlyAcceleratesLivePair(t *testing.T) {
	h, _ := migrationFixture(t, 4)
	setDonation(t, h.relayV2Fixture, "off")
	h.crossBatch(t)
	setDonation(t, h.relayV2Fixture, "enforce")
	r := h.rule(t, h.user.ID+":b")
	now := time.Now().UnixMilli()
	if err := h.app.Store.View(func(s *State) error {
		policy := relayVerifySettings(s)
		relayVerifyMaintain(s, &r, policy, now)
		if r.Verify.NextAt != now {
			t.Error("no immediate check on enabling enforcement")
		}
		for _, state := range []string{"revoking", "archived"} {
			src, _ := LoadDoc[UserRule](s, "user_rules", h.user.ID+":route")
			src.State = state
			if state == "archived" {
				DeleteDoc(s, "user_rules", h.user.ID+":route")
			} else if e := saveCrossRule(s, &src); e != nil {
				return e
			}
			r.Verify = &RuleVerify{State: "ok", Code: executor.VerifyOK, NextAt: now + 50000}
			if changed, _ := relayVerifyMaintain(s, &r, policy, now); changed || r.Verify.NextAt != now+50000 {
				t.Error("accelerated historical marker", state)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func TestRelayExemptMigrationNeedsNewUDPProof(t *testing.T) {
	h, key := migrationFixture(t, 4)
	setDonation(t, h.relayV2Fixture, "enforce")
	for i := range h.agents {
		h.requests[i].Capabilities = append(h.requests[i].Capabilities, relayruntime.UDPForwardCapability)
		h.step(t, i)
	}
	h.editRule(t, key, func(r *UserRule) {
		r.Verify = &RuleVerify{State: "exempt", ExemptReason: "test", PassedAt: 1}
		r.UDP = "on"
	})
	h.crossBatch(t)
	dst := h.user.ID + ":b"
	r := h.rule(t, dst)
	if r.Verify.State != "exempt" || r.UDP != "pending" || r.Verify.PassedAt != 0 {
		t.Fatal("reused source proof")
	}
	h.verifyAction(t, dst, "unexempt")
	h.verifyMigration(t, dst, executor.VerifyOK, nil)
	if h.rule(t, dst).UDP != "on" {
		t.Fatal("verified target did not open UDP")
	}
}
