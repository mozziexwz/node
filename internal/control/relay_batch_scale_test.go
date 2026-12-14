package control

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Seed independent members with two-node source paths, before timing the request.
func migrationMembers(t *testing.T, n int) (*hopFixture, []string) {
	t.Helper()
	h, key := migrationFixture(t, 4)
	h.tunnel(t, "b", 2, nil, []int{3})
	orig := h.rule(t, key)
	ids := []string{h.user.ID}
	err := h.app.Store.Update(func(s *State) error {
		for _, node := range h.agents {
			a, _ := LoadDoc[RelayAgent](s, "relay_agents", node.ID)
			a.PortRanges = []PortRange{{Start: 21000, End: 26999}}
			if err := SaveDoc(s, "relay_agents", a.ID, a); err != nil {
				return err
			}
		}
		for i := 1; i < n; i++ {
			u := *s.Users[h.user.ID]
			u.ID = commerceID()
			u.Email = u.ID + "@example.com"
			s.Users[u.ID] = &u
			ids = append(ids, u.ID)
			r := orig
			r.ID = commerceID()
			r.UserID = u.ID
			r.EntryPort = 22000 + i
			for j := range r.Segments {
				r.Segments[j].Runtime.ID = r.ID
				r.Segments[j].Runtime.ListenPort = r.EntryPort
			}
			if err := SaveDoc(s, "user_rules", u.ID+":route", r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return h, ids
}

func TestRelayCrossRoutePausedMembers(t *testing.T) {
	h, ids := migrationMembers(t, 4)
	w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	h.editRule(t, ids[1]+":route", func(r *UserRule) { r.State = "paused"; r.Verify = &RuleVerify{State: "paused"} })
	w = commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPatch, "/api/admin/user-rules/"+h.rule(t, ids[2]+":route").ID, map[string]any{"paused": true})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	body := map[string]any{"targetRouteId": "b", "migrationId": "paused-members"}
	rep := h.migrateRules(t, "route", body)
	if len(rep.Accepted) != 1 || rep.Accepted[0].RuleID != h.rule(t, ids[3]+":route").ID || len(rep.Skipped) != 3 {
		t.Fatalf("unexpected batch %+v", rep)
	}
	for _, item := range rep.Skipped {
		if item.Reason != "paused" {
			t.Fatalf("unexpected skip %+v", item)
		}
	}
	if err := h.app.Store.View(func(s *State) error {
		for _, id := range ids[:3] {
			r, ok := LoadDoc[UserRule](s, "user_rules", id+":route")
			if !ok || r.State != "paused" || r.MigratedToRuleID != "" || r.SourceGraceUntil != 0 || s.Docs["user_rules"][id+":b"] != nil {
				t.Error("paused member migrated")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRelayCrossRouteInitialScale(t *testing.T) {
	for _, n := range []int{50, 100, 200} {
		h, _ := migrationMembers(t, n)
		start := time.Now()
		rep := h.migrateRules(t, "route", map[string]any{"targetRouteId": "b", "migrationId": "initial-scale"})
		elapsed := time.Since(start)
		if len(rep.Accepted) != n || len(rep.Skipped)+len(rep.Failed) != 0 {
			t.Fatalf("accepted %d/%d", len(rep.Accepted), n)
		}
		if err := h.app.Store.View(func(s *State) error {
			used := map[string]bool{}
			for _, r := range ListDocs[UserRule](s, "user_rules") {
				if r.RouteID != "b" {
					continue
				}
				for _, seg := range relayRuleAllSegments(r) {
					k := fmt.Sprintf("%s:%d", seg.AgentID, seg.Runtime.ListenPort)
					if used[k] {
						t.Errorf("duplicate port %s", k)
					}
					used[k] = true
				}
			}
			if len(used) != 2*n {
				t.Errorf("allocated %d ports", len(used))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("first batch %d: %s", n, elapsed)
	}
}

func TestRelayBuildBatchSharedReservations(t *testing.T) {
	s := newState()
	a := RelayAgent{ID: "a", Address: "192.0.2.1", Addresses: []string{"2001:db8::1"}, PortRanges: []PortRange{{Start: 25000, End: 25005}}}
	b := a
	b.ID, b.Address, b.Addresses = "b", "192.0.2.2", []string{"2001:0db8::1"}
	for _, node := range []RelayAgent{a, b} {
		if err := SaveDoc(s, "relay_agents", node.ID, node); err != nil {
			t.Fatal(err)
		}
	}
	seg := func(port int) RelaySegment {
		return RelaySegment{AgentID: "a", ProtocolVersion: 2, Runtime: relayruntime.Rule{ListenPort: port}}
	}
	live := UserRule{ID: "live", Segments: []RelaySegment{seg(25000)}, Migration: &RuleMigration{PendingSegments: []RelaySegment{seg(25001)}}, RetiringSegments: []RetiringSegment{{RelaySegment: seg(25002)}}}
	if err := SaveDoc(s, "user_rules", "user:r", live); err != nil {
		t.Fatal(err)
	}
	archived := UserRule{ID: "old", State: "revoked", Segments: []RelaySegment{seg(25003)}}
	if err := SaveDoc(s, "relay_rule_archive", "old", archived); err != nil {
		t.Fatal(err)
	}
	batch := newRelayBuildBatch()
	p, err := batch.reserve(s, b, nil)
	if err != nil || p < 25004 {
		t.Fatalf("reserved held port %d: %v", p, err)
	}
	claims := map[string]int{"b": p}
	q, err := batch.reserve(s, a, claims)
	if err != nil || q == p || q < 25004 {
		t.Fatalf("shared address conflict %d %d: %v", p, q, err)
	}
	claims["a"] = q
	batch.accept(claims)
	for _, node := range []RelayAgent{a, b} {
		if _, err := batch.reserve(s, node, nil); err == nil {
			t.Fatal("accepted claims not retained")
		}
	}
	stopped := &archived.Segments[0]
	stopped.LastCommandAction, stopped.AckState, stopped.StopConfirmed = "revoke", "stopped", true
	stopped.ConfigGeneration, stopped.AppliedGeneration = 2, 2
	if err := SaveDoc(s, "relay_rule_archive", "old", archived); err != nil {
		t.Fatal(err)
	}
	b.PortRanges = []PortRange{{Start: 25003, End: 25003}}
	if port, err := newRelayBuildBatch().reserve(s, b, nil); err != nil || port != 25003 {
		t.Fatal("confirmed archive did not release port")
	}
}

func BenchmarkRelayMigrationExitTraffic(b *testing.B) {
	for _, count := range []int{0, 128} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			h, orig := benchmarkMigrationPairs(b)
			var acks []relayruntime.V2Ack
			var traffic []relayruntime.V2Traffic
			now := time.Now().UnixMilli()
			err := h.app.Store.View(func(s *State) error {
				for i, a := range orig {
					cmd, ok := LoadDoc[RelayV2Command](s, "relay_v2_commands", h.agents[1].ID+":"+a.RuleID)
					if !ok || cmd.BillingPeriodID == "" {
						return fmt.Errorf("missing billing command for %s", a.RuleID)
					}
					acks = append(acks, relayruntime.V2Ack{RuleID: a.RuleID, CommandID: cmd.CommandID, Generation: cmd.Generation, RuntimeHash: cmd.RuntimeHash, State: "ready"})
					if i < count {
						traffic = append(traffic, relayruntime.V2Traffic{Traffic: relayruntime.Traffic{ID: a.RuleID, Version: 1, Epoch: commerceID(), Sequence: 1, InputBytes: 100, OutputBytes: 200}, BillingPeriodID: cmd.BillingPeriodID, CollectedFrom: now - 1000, CollectedUntil: now})
					}
				}
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				h.requests[1].Traffic = traffic
				out := h.sync(b, 1, acks...)
				if out.Status != "ready" || len(out.TrafficAcks) != count || len(out.Commands) > 0 {
					b.Fatal(out.Status, len(out.TrafficAcks), len(out.Commands))
				}
				for i := range traffic {
					traffic[i].Sequence++
					traffic[i].InputBytes += 100
					traffic[i].OutputBytes += 200
					traffic[i].CollectedUntil++
				}
			}
		})
	}
}
