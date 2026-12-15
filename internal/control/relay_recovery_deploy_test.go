package control

import (
	"bytes"
	"encoding/json"
	"fmt"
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
		confirmTestOrigin(t, h.app, plan)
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
		rep, _, err := f.app.evaluateReconnectReport(s, f.agents[0], snaps[0], time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if len(rep.Differences) != 1 || rep.Differences[0].CanAdopt || rep.Differences[0].Difference != "ambiguous_rule_owner" {
			t.Fatalf("evaluateReconnectReport did not report ambiguous_rule_owner: %+v", rep.Differences)
		}
		return nil
	}); err != nil {
		t.Fatalf("unexpected error evaluating ambiguous report: %v", err)
	}
	if _, err := f.app.prepareRelayRecovery(recoveryInput(snaps[0], "adopt"), time.Now().UnixMilli()); err == nil {
		t.Fatal("prepareRelayRecovery accepted ambiguous rule ownership")
	}
	if recoveryState(t, f.app) != before {
		t.Fatal("failed ambiguous recovery mutated state")
	}
}

func TestRelayRecoveryRejectsUnownedAndAmbiguousAdopt(t *testing.T) {
	// 1. Unowned running command (user_rule deleted while relay_v2_commands + node snapshot keep upsert)
	// must be refused across inspect, wizard, and prepare without mutating recovery state.
	t.Run("unowned_running_upsert", func(t *testing.T) {
		f, snaps := recoveryFixture(t)
		snap := snaps[0]
		if err := f.app.Store.Update(func(s *State) error {
			DeleteDoc(s, "user_rules", f.user.ID+":route")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := recoveryState(t, f.app)

		// Direct relayRecoveryReport + local inspect template + reconnect wizard
		if err := f.app.Store.View(func(s *State) error {
			rep, err := f.app.relayRecoveryReport(s, snap)
			if err != nil {
				return err
			}
			if len(rep.Differences) != 1 || rep.Differences[0].CanAdopt || rep.Differences[0].Difference != "missing_rule_owner" {
				t.Fatalf("relayRecoveryReport should reject unowned running rule: %+v", rep.Differences)
			}
			tmpl, err := f.app.relayRecoveryInspectTemplate(s, snap)
			if err != nil {
				return err
			}
			if tmpl.Review == nil || len(tmpl.Review.Differences) != 1 || tmpl.Review.Differences[0].CanAdopt || tmpl.Review.Differences[0].Difference != "missing_rule_owner" || len(tmpl.Decisions) != 1 || tmpl.Decisions[0].Action != "hold" {
				t.Fatalf("unexpected local inspect template for unowned rule: %+v", tmpl)
			}
			wiz, _, err := f.app.evaluateReconnectReport(s, f.agents[0], snap, time.Now().UnixMilli())
			if err != nil {
				return err
			}
			if len(wiz.Differences) != 1 || wiz.Differences[0].CanAdopt || wiz.Differences[0].Difference != "missing_rule_owner" {
				t.Fatalf("evaluateReconnectReport should reject unowned running rule: %+v", wiz.Differences)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_ = bytes.NewReader(nil)

		// prepareRelayRecovery("adopt") must fail AND leave state byte-for-byte untouched.
		if _, err := f.app.prepareRelayRecovery(recoveryInput(snap, "adopt"), time.Now().UnixMilli()); err == nil {
			t.Fatal("prepareRelayRecovery allowed adopting an unowned running rule")
		}
		if after := recoveryState(t, f.app); after != before {
			t.Fatalf("failed prepareRelayRecovery mutated recovery state")
		}

		// Explicit "stop" on unowned running rule remains permitted and leaves no orphaned adopts.
		plan, err := f.app.prepareRelayRecovery(recoveryInput(snap, "stop"), time.Now().UnixMilli())
		if err != nil {
			t.Fatalf("explicit stop of unowned running rule failed: %v", err)
		}
		if len(plan.Decisions) != 1 || plan.Decisions[0].Action != "stop" || plan.Decisions[0].Command == nil || plan.Decisions[0].Command.Action != "revoke" {
			t.Fatalf("unexpected stop plan for unowned rule: %+v", plan.Decisions)
		}
	})

	// 2. Duplicate/ambiguous owners: report, inspect, wizard, and prepare all report/reject cleanly without mutating state.
	t.Run("ambiguous_running_upsert", func(t *testing.T) {
		f, snaps := recoveryFixture(t)
		snap := snaps[0]
		if err := f.app.Store.Update(func(s *State) error {
			rule, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
			dup := rule
			dup.UserID = "other-dup-user"
			dup.RouteID = "route-dup"
			return SaveDoc(s, "user_rules", "other-dup-user:route-dup", dup)
		}); err != nil {
			t.Fatal(err)
		}
		before := recoveryState(t, f.app)
		if err := f.app.Store.View(func(s *State) error {
			rep, err := f.app.relayRecoveryReport(s, snap)
			if err != nil {
				return err
			}
			if len(rep.Differences) != 1 || rep.Differences[0].CanAdopt || rep.Differences[0].Difference != "ambiguous_rule_owner" {
				t.Fatalf("relayRecoveryReport should flag ambiguous_rule_owner: %+v", rep.Differences)
			}
			tmpl, err := f.app.relayRecoveryInspectTemplate(s, snap)
			if err != nil {
				return err
			}
			if len(tmpl.Decisions) != 1 || tmpl.Decisions[0].Action != "hold" || tmpl.Review == nil || tmpl.Review.Differences[0].CanAdopt {
				t.Fatalf("unexpected inspect template for ambiguous rule: %+v", tmpl)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.app.prepareRelayRecovery(recoveryInput(snap, "adopt"), time.Now().UnixMilli()); err == nil {
			t.Fatal("prepareRelayRecovery allowed adopting ambiguous rule")
		}
		if recoveryState(t, f.app) != before {
			t.Fatal("failed ambiguous prepare mutated recovery state")
		}
	})

	// 3. Historical stopped tombstone (no active UserRule, matching revoke+stopped) does NOT require an online rule.
	t.Run("historical_stopped_tombstone_without_user_rule", func(t *testing.T) {
		f, snaps := recoveryFixture(t)
		tombRuleID := commerceID()
		revCmd := RelayV2Command{
			AgentID:    f.agents[0].ID,
			CommandID:  commerceID(),
			RuleID:     tombRuleID,
			Generation: 2,
			Revision:   1,
			Action:     "revoke",
			AckState:   "stopped",
			AppliedAt:  time.Now().UnixMilli(),
		}
		if err := f.app.Store.Update(func(s *State) error {
			revHist := revCmd
			if err := SaveDoc(s, "relay_v2_commands", f.agents[0].ID+":"+tombRuleID, revCmd); err != nil {
				return err
			}
			return SaveDoc(s, "relay_v2_command_history", revCmd.CommandID, revHist)
		}); err != nil {
			t.Fatal(err)
		}
		wire, err := f.app.recoveryWireCommand(revCmd)
		if err != nil {
			t.Fatal(err)
		}
		snaps[0].Records = append(snaps[0].Records, relayruntime.V2RecoveryRecord{
			RuleID:  tombRuleID,
			Command: wire,
			State:   "stopped",
			Running: false,
		})
		if err := f.app.Store.View(func(s *State) error {
			rep, err := f.app.relayRecoveryReport(s, snaps[0])
			if err != nil {
				return err
			}
			var foundTomb bool
			for _, d := range rep.Differences {
				if d.RuleID == tombRuleID {
					foundTomb = true
					if !d.CanAdopt || d.Difference != "same_stopped_tombstone" {
						t.Fatalf("historical stopped tombstone rejected: %+v", d)
					}
				}
			}
			if !foundTomb {
				t.Fatal("tombstone missing from report")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var epoch string
		for i, s := range snaps {
			plan, err := f.app.prepareRelayRecovery(recoveryInput(s, "adopt"), time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("prepare failed on node %d with historical tombstone: %v", i, err)
			}
			recoveryObserve(t, f, i, plan)
			epoch = plan.ControlEpoch
		}
		if err := f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+epoch, time.Now().UnixMilli()); err != nil {
			t.Fatalf("finalize with historical stopped tombstone failed: %v", err)
		}
	})

	// 4. Same node owning BOTH active segment (rule.ID) and retiring segment (distinct DeployID)
	// on the same UserRule doc updates BOTH segments cleanly without clobbering either.
	t.Run("same_node_active_and_retiring_updates_both_segments", func(t *testing.T) {
		f, snaps := recoveryFixture(t)
		retireDeploy := commerceID()
		var ruleID string
		if err := f.app.Store.Update(func(s *State) error {
			rule, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
			ruleID = rule.ID
			retSeg := RelaySegment{
				AgentID:           f.agents[0].ID,
				DeployID:          retireDeploy,
				ProtocolVersion:   2,
				LastCommandAction: "upsert",
				AckState:          "ready",
				Runtime: relayruntime.Rule{
					ID:                 retireDeploy,
					Version:            1,
					ListenPort:         20050,
					Protocol:           "tcp",
					Strategy:           "round",
					RateMbps:           5,
					Targets:            []string{"8.8.4.4:20001"},
					EntitlementVersion: 1,
				},
			}
			hash, err := relayruntime.RuntimeHash(retSeg.Runtime)
			if err != nil {
				return err
			}
			cmdID := commerceID()
			retSeg.RuntimeHash, retSeg.ConfigGeneration, retSeg.AppliedGeneration, retSeg.LastCommandID = hash, 1, 1, cmdID
			rule.RetiringSegments = append(rule.RetiringSegments, RetiringSegment{RelaySegment: retSeg, RetiredAt: time.Now().UnixMilli(), Reason: "entry_grace"})
			if err := SaveDoc(s, "user_rules", f.user.ID+":route", rule); err != nil {
				return err
			}
			wireRule := retSeg.Runtime
			rawRule, _ := json.Marshal(wireRule)
			sealed, err := f.app.Seal(rawRule)
			if err != nil {
				return err
			}
			cmd := RelayV2Command{
				AgentID:     f.agents[0].ID,
				CommandID:   cmdID,
				RuleID:      retireDeploy,
				Generation:  1,
				Revision:    1,
				Action:      "upsert",
				RuntimeHash: hash,
				SealedRule:  sealed,
				AckState:    "ready",
				AppliedAt:   time.Now().UnixMilli(),
			}
			if err := SaveDoc(s, "relay_v2_commands", f.agents[0].ID+":"+retireDeploy, cmd); err != nil {
				return err
			}
			cmdHist := cmd
			cmdHist.SealedRule = ""
			return SaveDoc(s, "relay_v2_command_history", cmdID, cmdHist)
		}); err != nil {
			t.Fatal(err)
		}
		var wireRet relayruntime.V2Command
		if err := f.app.Store.View(func(s *State) error {
			cmd, _ := LoadDoc[RelayV2Command](s, "relay_v2_commands", f.agents[0].ID+":"+retireDeploy)
			var err error
			wireRet, err = f.app.recoveryWireCommand(cmd)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		snaps[0].Records = append(snaps[0].Records, relayruntime.V2RecoveryRecord{
			RuleID:      retireDeploy,
			Command:     wireRet,
			State:       "persisted",
			Running:     false,
			RuntimeHash: wireRet.RuntimeHash,
		})
		// Adopt active segment (ruleID) AND explicitly stop retiring segment (retireDeploy).
		req0 := RelayRecoveryRequest{
			Snapshot:     snaps[0],
			Fingerprint:  recoveryDigest(snaps[0]),
			Confirmation: "OLD_CONTROL_ISOLATED " + snaps[0].RecoveryID,
		}
		for _, r := range snaps[0].Records {
			act := "adopt"
			if r.RuleID == retireDeploy {
				act = "stop"
			}
			req0.Decisions = append(req0.Decisions, RelayRecoverySelection{RuleID: r.RuleID, Action: act})
		}
		plan0, err := f.app.prepareRelayRecovery(req0, time.Now().UnixMilli())
		if err != nil {
			t.Fatalf("prepare on node 0 with active+retiring failed: %v", err)
		}
		retry0, err := f.app.prepareRelayRecovery(req0, time.Now().UnixMilli())
		if err != nil || recoveryDigest(plan0) != recoveryDigest(retry0) {
			t.Fatal("prepare retry did not return identical plan/token")
		}
		plan1, err := f.app.prepareRelayRecovery(recoveryInput(snaps[1], "adopt"), time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		// Verify BOTH segments on UserRule got updated (neither overwritten).
		if err := f.app.Store.View(func(s *State) error {
			rule, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
			if rule.Segments[0].effectiveRuleID(ruleID) != ruleID || rule.Segments[0].AckState != "pending" {
				t.Fatalf("active segment not bound: %+v", rule.Segments[0])
			}
			if len(rule.RetiringSegments) != 1 || rule.RetiringSegments[0].LastCommandAction != "revoke" || rule.RetiringSegments[0].AckState != "pending" {
				t.Fatalf("retiring segment clobbered or not bound: %+v", rule.RetiringSegments)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if out0 := recoveryObserve(t, f, 0, plan0); out0.Status != "ready" {
			t.Fatalf("node 0 recoveryObserve status=%q planRev=%d acks=%d", out0.Status, plan0.Revision, len(plan0.Decisions))
		}
		if out1 := recoveryObserve(t, f, 1, plan1); out1.Status != "ready" {
			t.Fatalf("node 1 recoveryObserve status=%q planRev=%d acks=%d", out1.Status, plan1.Revision, len(plan1.Decisions))
		}
		if err := f.app.Store.View(func(s *State) error {
			return f.app.validateRelayRecoveryFinalization(s)
		}); err != nil {
			t.Fatalf("validateRelayRecoveryFinalization failed before finalize: %v", err)
		}
		if err := f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+plan0.ControlEpoch, time.Now().UnixMilli()); err != nil {
			t.Fatalf("finalize with same-node active+retiring failed: %v", err)
		}
	})
}

func TestRelayRecoveryOwnerIndexAndScale(t *testing.T) {
	for _, pairs := range []int{50, 100, 200} {
		t.Run(fmt.Sprintf("%dpairs", pairs), func(t *testing.T) {
			f, baseSnaps := recoveryFixture(t)
			now := time.Now().UnixMilli()
			var baseRule UserRule
			var baseCmd0, baseCmd1 RelayV2Command
			if err := f.app.Store.Update(func(s *State) error {
				baseRule, _ = LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
				baseCmd0, _ = LoadDoc[RelayV2Command](s, "relay_v2_commands", f.agents[0].ID+":"+baseRule.ID)
				baseCmd1, _ = LoadDoc[RelayV2Command](s, "relay_v2_commands", f.agents[1].ID+":"+baseRule.ID)
				baseRoute, _ := LoadDoc[Route](s, "routes", "route")
				route2 := baseRoute
				route2.ID = "route-2"
				if err := SaveDoc(s, "routes", "route-2", route2); err != nil {
					return err
				}
				for idx := range f.agents {
					ag, _ := LoadDoc[RelayAgent](s, "relay_agents", f.agents[idx].ID)
					ag.PortRanges = []PortRange{{Start: 20000, End: 25000}}
					if err := SaveDoc(s, "relay_agents", ag.ID, ag); err != nil {
						return err
					}
				}
				// Delete seed user_rule/commands so total user_rules is exact 2*pairs.
				DeleteDoc(s, "user_rules", f.user.ID+":route")
				DeleteDoc(s, "relay_v2_commands", f.agents[0].ID+":"+baseRule.ID)
				DeleteDoc(s, "relay_v2_commands", f.agents[1].ID+":"+baseRule.ID)
				DeleteDoc(s, "relay_v2_command_history", baseCmd0.CommandID)
				DeleteDoc(s, "relay_v2_command_history", baseCmd1.CommandID)

				var rev0, rev1 int64 = 10, 10
				for i := 0; i < pairs; i++ {
					uid := fmt.Sprintf("scale-user-%03d", i)
					u := *s.Users[f.user.ID]
					u.ID = uid
					u.Email = fmt.Sprintf("scale%03d@example.com", i)
					s.Users[uid] = &u
					for rIdx, routeID := range []string{"route", "route-2"} {
						rule := baseRule
						rule.ID = commerceID()
						rule.UserID = uid
						rule.RouteID = routeID
						rule.Segments = append([]RelaySegment(nil), baseRule.Segments...)

						port0 := 21000 + i*2 + rIdx
						port1 := 22000 + i*2 + rIdx
						rule.EntryPort = port0
						rule.Segments[0].Runtime.ID = rule.ID
						rule.Segments[0].Runtime.ListenPort = port0
						rule.Segments[0].Runtime.Targets = []string{fmt.Sprintf("8.8.4.4:%d", port1)}
						rule.Segments[1].Runtime.ID = rule.ID
						rule.Segments[1].Runtime.ListenPort = port1

						h0, _ := relayruntime.RuntimeHash(rule.Segments[0].Runtime)
						h1, _ := relayruntime.RuntimeHash(rule.Segments[1].Runtime)
						cID0, cID1 := commerceID(), commerceID()
						rev0++
						rev1++
						rule.Segments[0].RuntimeHash, rule.Segments[0].LastCommandID, rule.Segments[0].ConfigGeneration, rule.Segments[0].AppliedGeneration = h0, cID0, 1, 1
						rule.Segments[1].RuntimeHash, rule.Segments[1].LastCommandID, rule.Segments[1].ConfigGeneration, rule.Segments[1].AppliedGeneration = h1, cID1, 1, 1
						if err := SaveDoc(s, "user_rules", uid+":"+routeID, rule); err != nil {
							return err
						}

						savePair := func(agentID string, seg RelaySegment, cmdID, hash string, rev int64, baseCmd RelayV2Command) error {
							rawRule, _ := json.Marshal(seg.Runtime)
							sealed, err := f.app.Seal(rawRule)
							if err != nil {
								return err
							}
							cmd := baseCmd
							cmd.AgentID = agentID
							cmd.CommandID = cmdID
							cmd.RuleID = rule.ID
							cmd.Revision = rev
							cmd.RuntimeHash = hash
							cmd.SealedRule = sealed
							cmd.AckState = "ready"
							if err := SaveDoc(s, "relay_v2_commands", agentID+":"+rule.ID, cmd); err != nil {
								return err
							}
							hist := cmd
							hist.SealedRule = ""
							return SaveDoc(s, "relay_v2_command_history", cmdID, hist)
						}
						if err := savePair(f.agents[0].ID, rule.Segments[0], cID0, h0, rev0, baseCmd0); err != nil {
							return err
						}
						if err := savePair(f.agents[1].ID, rule.Segments[1], cID1, h1, rev1, baseCmd1); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			snaps := make([]relayruntime.V2RecoverySnapshot, 2)
			var probeRuleIDs []string
			if err := f.app.Store.View(func(s *State) error {
				for idx := 0; idx < 2; idx++ {
					snap := baseSnaps[idx]
					snap.RecoveryID = commerceID()
					snap.Records = nil
					for _, cmd := range ListDocs[RelayV2Command](s, "relay_v2_commands") {
						if cmd.AgentID != snap.AgentID {
							continue
						}
						wire, err := f.app.recoveryWireCommand(cmd)
						if err != nil {
							return err
						}
						last := wire
						snap.Records = append(snap.Records, relayruntime.V2RecoveryRecord{
							RuleID:       cmd.RuleID,
							Command:      wire,
							LastApplied:  &last,
							State:        "ready",
							Running:      true,
							RuntimeHash:  cmd.RuntimeHash,
							ProcessEpoch: commerceID(),
						})
						if idx == 0 && len(probeRuleIDs) < pairs {
							probeRuleIDs = append(probeRuleIDs, cmd.RuleID)
						}
					}
					snaps[idx] = snap
				}

				// 1. Measure single-round index build + pairs O(1) lookups (assert 1 decode per doc).
				t0 := time.Now()
				ownerIdx, err := buildRelayRecoveryOwnerIndex(s)
				if err != nil {
					return err
				}
				if ownerIdx.decodedDocs != 2*pairs || len(s.Docs["user_rules"]) != 2*pairs {
					return fmt.Errorf("decodedDocs=%d docs=%d want=%d", ownerIdx.decodedDocs, len(s.Docs["user_rules"]), 2*pairs)
				}
				for _, rid := range probeRuleIDs {
					if _, found, ambiguous := ownerIdx.find(f.agents[0].ID, rid); !found || ambiguous {
						return fmt.Errorf("owner missing or ambiguous for %s", rid)
					}
				}
				lookupDur := time.Since(t0)
				t.Logf("scale=%d pairs (%d user_rules): index+lookup(%d)=%v (decodedDocs=%d)", pairs, 2*pairs, len(probeRuleIDs), lookupDur, ownerIdx.decodedDocs)
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			// 2. Measure full prepareRelayRecovery across both nodes.
			tPrep := time.Now()
			plans := make([]relayruntime.V2RecoveryPlan, 2)
			for i, snap := range snaps {
				p, err := f.app.prepareRelayRecovery(recoveryInput(snap, "adopt"), now)
				if err != nil {
					t.Fatalf("prepare node %d failed: %v", i, err)
				}
				plans[i] = p
			}
			prepDur := time.Since(tPrep)

			for i, p := range plans {
				recoveryObserve(t, f, i, p)
			}

			// 3. Measure full finalizeRelayRecovery.
			tFin := time.Now()
			if err := f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+plans[0].ControlEpoch, time.Now().UnixMilli()); err != nil {
				t.Fatalf("finalize failed: %v", err)
			}
			finDur := time.Since(tFin)
			t.Logf("scale=%d pairs (%d user_rules): prepare=%v finalize=%v", pairs, 2*pairs, prepDur, finDur)
		})
	}
}
