package control

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

func mixedDeployRecoveryFixture(t *testing.T) (*hopFixture, []relayruntime.V2RecoverySnapshot, RelaySegment, RelaySegment) {
	t.Helper()
	h := newHopFixture(t, 3)
	h.tunnel(t, "route", 0, nil, []int{1})
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)

	// Online exit swap: entry (agent 0) keeps business rule.ID, new exit (agent 2) runs under DeployID.
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(2) })
	h.settle(t)

	after := h.rule(t, key)
	entrySeg, exitSeg := after.Segments[0], after.Segments[1]
	if exitSeg.DeployID == "" || exitSeg.DeployID == after.ID {
		t.Fatalf("expected distinct DeployID for migrated exit: %+v", exitSeg)
	}

	h.app.Config.PublicURL = "https://new-panel.example.test"
	snapshots := make([]relayruntime.V2RecoverySnapshot, 3)
	if err := h.app.Store.Update(func(s *State) error {
		s.Settings["maintenance"] = true
		r, _ := LoadDoc[Route](s, "routes", "route")
		r.Enabled = false
		if err := SaveDoc(s, "routes", "route", r); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_recovery_route_states", "route", map[string]bool{"enabled": true}); err != nil {
			return err
		}
		for idx := range h.agents {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[idx].ID)
			agent.Enabled = false
			agent.RestoreFrozen = true
			agent.ReconcileState = "recovery_required"
			if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
				return err
			}
			catalog, _ := LoadDoc[RelayV2Catalog](s, "relay_v2_catalogs", agent.ID)
			snap := relayruntime.V2RecoverySnapshot{
				ProtocolVersion:   2,
				RecoveryID:        commerceID(),
				AgentID:           agent.ID,
				ServerURL:         "https://old-panel.example.test",
				ControlEpoch:      catalog.ControlEpoch,
				Revision:          catalog.Revision,
				Records:           []relayruntime.V2RecoveryRecord{},
				Traffic:           []relayruntime.V2Traffic{},
				HistoryIncomplete: true,
				CapturedAt:        time.Now().UnixMilli(),
			}
			for _, cmd := range ListDocs[RelayV2Command](s, "relay_v2_commands") {
				if cmd.AgentID != agent.ID {
					continue
				}
				wire, err := h.app.recoveryWireCommand(cmd)
				if err != nil {
					return err
				}
				last := wire
				rec := relayruntime.V2RecoveryRecord{
					RuleID:      cmd.RuleID,
					Command:     wire,
					LastApplied: &last,
					State:       "ready",
					Running:     true,
					RuntimeHash: cmd.RuntimeHash,
				}
				if cmd.Action != "upsert" {
					rec.State = "stopped"
					rec.Running = false
				}
				snap.Records = append(snap.Records, rec)
			}
			snapshots[idx] = snap
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return h, snapshots, entrySeg, exitSeg
}

// A4: disaster reconnect and cross-node consistency must map DeployID segments
// back to their business rule and reject half-chain adopt/stop decisions.
func TestRelayRecoveryMapsDeployIDSegmentsAndPreventsHalfChains(t *testing.T) {
	h, snapshots, entrySeg, exitSeg := mixedDeployRecoveryFixture(t)

	// 1. reconnect evaluation must recognize exit DeployID as adoptable and record RouteID.
	if err := h.app.Store.View(func(s *State) error {
		report, routes, err := h.app.evaluateReconnectReport(s, h.agents[2], snapshots[2], time.Now().UnixMilli())
		if err != nil {
			t.Fatalf("evaluateReconnectReport failed: %v", err)
		}
		if len(report.Differences) != 1 || report.Differences[0].RuleID != exitSeg.DeployID || !report.Differences[0].CanAdopt {
			t.Fatalf("migrated exit segment not adoptable: %+v", report.Differences)
		}
		if len(routes) != 1 || routes[0] != "route" {
			t.Fatalf("missing route restoration for DeployID segment: %v", routes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. prepareRelayRecovery must reject conflicting adopt(entry) vs stop(exit DeployID).
	if err := h.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[Route](s, "routes", "route")
		r.Enabled = true
		return SaveDoc(s, "routes", "route", r)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.app.prepareRelayRecovery(recoveryInput(snapshots[0], "adopt"), time.Now().UnixMilli()); err != nil {
		t.Fatalf("prepare entry adopt failed: %v", err)
	}
	if _, err := h.app.prepareRelayRecovery(recoveryInput(snapshots[2], "stop"), time.Now().UnixMilli()); err == nil {
		t.Fatal("prepare allowed half-chain: entry(rule.ID)=adopt while exit(DeployID)=stop")
	}

	// 3. Preparing exit with matching "adopt" succeeds and finalizes cleanly.
	plan0, err := h.app.prepareRelayRecovery(recoveryInput(snapshots[0], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("retry entry adopt failed: %v", err)
	}
	plan1, err := h.app.prepareRelayRecovery(recoveryInput(snapshots[1], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("prepare retired agent1 tombstone adopt failed: %v", err)
	}
	plan2, err := h.app.prepareRelayRecovery(recoveryInput(snapshots[2], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("prepare matching exit adopt failed: %v", err)
	}
	for idx, plan := range map[int]relayruntime.V2RecoveryPlan{0: plan0, 1: plan1, 2: plan2} {
		in := h.requests[idx]
		in.Sequence += 100
		in.ControlEpoch, in.AppliedRevision = plan.ControlEpoch, plan.Revision
		in.Acks = nil
		for _, d := range plan.Decisions {
			if d.Command != nil {
				if d.Command.Action == "upsert" {
					in.Acks = append(in.Acks, v2Ready(*d.Command))
				} else {
					in.Acks = append(in.Acks, v2Stopped(*d.Command))
				}
			}
		}
		h.tokens[idx] = plan.Token
		h.requests[idx] = in
		if out := h.send(t, idx, in, 200); out.Status != "ready" {
			t.Fatalf("agent %d observe failed: %+v", idx, out)
		}
	}
	if err := h.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+plan0.ControlEpoch, time.Now().UnixMilli()); err != nil {
		t.Fatalf("finalize mixed-ID recovery failed: %v", err)
	}
	_ = entrySeg
}

// Active segments running alongside a retiring segment of the same business rule
// must allow adopting the active segment while stopping the retiring segment.
// Also validateRelayRecoveryFinalization must reject an unguarded half-chain.
func TestRelayRecoveryActiveWithRetiringAndHalfChainGuard(t *testing.T) {
	f, snaps := recoveryFixture(t)
	// Add a retiring segment on agent 1 with a distinct DeployID that was stopped.
	retireDeploy := commerceID()
	if err := f.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
		ret := rule.Segments[1]
		ret.DeployID = retireDeploy
		ret.Runtime.ID = retireDeploy
		ret.Runtime.ListenPort = 20019
		rawRule, err := json.Marshal(ret.Runtime)
		if err != nil {
			return err
		}
		sealedRule, err := f.app.Seal(rawRule)
		if err != nil {
			return err
		}
		hash, err := relayruntime.RuntimeHash(ret.Runtime)
		if err != nil {
			return err
		}
		ret.RuntimeHash = hash
		rule.RetiringSegments = []RetiringSegment{{RelaySegment: ret, RetiredAt: time.Now().UnixMilli(), Reason: "topology_changed", GraceUntil: 0}}
		if err := SaveDoc(s, "user_rules", f.user.ID+":route", rule); err != nil {
			return err
		}
		cmd := RelayV2Command{AgentID: f.agents[1].ID, CommandID: commerceID(), RuleID: retireDeploy, Generation: 1, Revision: 1, Action: "upsert", RuntimeHash: hash, SealedRule: sealedRule}
		if err := SaveDoc(s, "relay_v2_commands", f.agents[1].ID+":"+retireDeploy, cmd); err != nil {
			return err
		}
		return SaveDoc(s, "relay_v2_command_history", cmd.CommandID, cmd)
	}); err != nil {
		t.Fatal(err)
	}
	// Snapshot on agent 1 has active rule.ID (adopt) AND retiring retireDeploy (node difference -> stop).
	retWire := relayruntime.V2Command{CommandID: commerceID(), RuleID: retireDeploy, Generation: 1, Action: "upsert", RuntimeHash: snaps[1].Records[0].RuntimeHash}
	snaps[1].Records = append(snaps[1].Records, relayruntime.V2RecoveryRecord{RuleID: retireDeploy, Command: retWire, State: "ready", Running: true, RuntimeHash: retWire.RuntimeHash})

	plan0, err := f.app.prepareRelayRecovery(recoveryInput(snaps[0], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	in1 := recoveryInput(snaps[1], "adopt")
	in1.Decisions[1].Action = "stop"
	plan1, err := f.app.prepareRelayRecovery(in1, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("active adopt + retiring stop rejected: %v", err)
	}
	recoveryObserve(t, f, 0, plan0)
	recoveryObserve(t, f, 1, plan1)
	if err := f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+plan0.ControlEpoch, time.Now().UnixMilli()); err != nil {
		t.Fatalf("active adopt + retiring stop finalize failed: %v", err)
	}

	// Half-chain finalization guard: force active segment 0 to upsert and active segment 1 to revoke.
	f2, snaps2 := recoveryFixture(t)
	p0, err := f2.app.prepareRelayRecovery(recoveryInput(snaps2[0], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	// Bypass prepare check directly in state to verify validateRelayRecoveryFinalization rejects half-chains.
	p1, err := f2.app.prepareRelayRecovery(recoveryInput(snaps2[1], "adopt"), time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	recoveryObserve(t, f2, 0, p0)
	recoveryObserve(t, f2, 1, p1)
	if err := f2.app.Store.Update(func(s *State) error {
		k := f2.agents[1].ID + ":" + f2.ruleID
		cmd, _ := LoadDoc[RelayV2Command](s, "relay_v2_commands", k)
		cmd.Action, cmd.AckState = "revoke", "stopped"
		if err := SaveDoc(s, "relay_v2_commands", k, cmd); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_v2_command_history", cmd.CommandID, cmd); err != nil {
			return err
		}
		rule, _ := LoadDoc[UserRule](s, "user_rules", f2.user.ID+":route")
		rule.Segments[1].LastCommandAction = "revoke"
		rule.Segments[1].AckState = "stopped"
		rule.Segments[1].StopConfirmed = true
		if err := SaveDoc(s, "user_rules", f2.user.ID+":route", rule); err != nil {
			return err
		}
		prep, _ := LoadDoc[relayRecoveryPrepared](s, "relay_v2_recovery_prepared", f2.agents[1].ID)
		prep.Expected[0].State = "stopped"
		if err := SaveDoc(s, "relay_v2_recovery_prepared", f2.agents[1].ID, prep); err != nil {
			return err
		}
		raw, _ := f2.app.Open(prep.SealedPlan)
		var plan relayruntime.V2RecoveryPlan
		_ = backupPauseDecode(raw, &plan)
		plan.Decisions[0].Command.Action = "revoke"
		rawPlan, _ := json.Marshal(plan)
		sealed, _ := f2.app.Seal(rawPlan)
		prep.SealedPlan = sealed
		return SaveDoc(s, "relay_v2_recovery_prepared", f2.agents[1].ID, prep)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f2.app.Store.View(func(s *State) error {
		if err := f2.app.validateRelayRecoveryFinalization(s); err == nil {
			return nil
		}
		return errRelayRecovery
	}); err == nil {
		t.Fatal("validateRelayRecoveryFinalization accepted a half-chain (active upsert + active revoke)")
	}
}

// A4: preserved segmentless paused rule (backup.go:936) must survive finalizeRelayRecovery
// and subsequent relayCleanup without being marked revoking and deleted.
func TestRelayRecoveryPreservesSegmentlessPausedRules(t *testing.T) {
	f, snaps := recoveryFixture(t)
	seglessKey := "other-user:route"
	if err := f.app.Store.Update(func(s *State) error {
		s.Users["other-user"] = &User{ID: "other-user", Email: "other@example.com", Status: "active", ExpiresAt: time.Now().Add(10 * 24 * time.Hour).UnixMilli(), TrafficTotal: commerceGB}
		return SaveDoc(s, "user_rules", seglessKey, UserRule{
			ID:           commerceID(),
			UserID:       "other-user",
			RouteID:      "route",
			State:        "paused",
			SealedConfig: "preserved-config",
			CreatedAt:    time.Now().UnixMilli(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	var epoch string
	for i, snap := range snaps {
		plan, err := f.app.prepareRelayRecovery(recoveryInput(snap, "adopt"), time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		recoveryObserve(t, f, i, plan)
		epoch = plan.ControlEpoch
	}
	if err := f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+epoch, time.Now().UnixMilli()); err != nil {
		t.Fatalf("finalize failed: %v", err)
	}
	if err := f.app.Store.Update(func(s *State) error {
		return relayCleanup(s, time.Now().Add(24*time.Hour).UnixMilli())
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.View(func(s *State) error {
		got, ok := LoadDoc[UserRule](s, "user_rules", seglessKey)
		if !ok || got.State != "paused" || got.SealedConfig != "preserved-config" {
			t.Fatalf("segmentless preserved rule lost or altered: ok=%v rule=%+v", ok, got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRelayRecoveryRejectsAmbiguousOwnership(t *testing.T) {
	f, snaps := recoveryFixture(t)
	if err := f.app.Store.Update(func(s *State) error {
		rule, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
		dup := rule
		dup.UserID = "other-user"
		dup.RouteID = "route2"
		return SaveDoc(s, "user_rules", "other-user:route2", dup)
	}); err != nil {
		t.Fatal(err)
	}
	before := recoveryState(t, f.app)
	if err := f.app.Store.View(func(s *State) error {
		_, _, err := f.app.evaluateReconnectReport(s, f.agents[0], snaps[0], time.Now().UnixMilli())
		return err
	}); err == nil {
		t.Fatal("evaluateReconnectReport accepted ambiguous rule ownership")
	}
	if _, err := f.app.prepareRelayRecovery(recoveryInput(snaps[0], "adopt"), time.Now().UnixMilli()); err == nil {
		t.Fatal("prepareRelayRecovery accepted ambiguous rule ownership")
	}
	if recoveryState(t, f.app) != before {
		t.Fatal("failed ambiguous recovery mutated state")
	}
}
