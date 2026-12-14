package relayruntime

import (
	"context"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func v2ColdRestart(t *testing.T, cfg Config, recoveryRequired bool) (*runtimeState, context.Context) {
	t.Helper()
	disk, err := loadV2State(cfg, "agent-test-v2")
	if err != nil {
		t.Fatal(err)
	}
	if recoveryRequired {
		disk.RecoveryRequired = true
		if err := writeV2PrivateJSON(filepath.Join(cfg.StateDir, v2StateFile), disk); err != nil {
			t.Fatal(err)
		}
	}
	cold := &runtimeState{
		cfg:           cfg,
		processes:     map[string]*process{},
		pending:       map[string]Traffic{},
		observerToken: "test-observer",
		v2: &v2RuntimeState{
			disk:      disk,
			path:      filepath.Join(cfg.StateDir, v2StateFile),
			prepared:  map[string]v2Prepared{},
			retryAt:   map[string]time.Time{},
			cacheOnly: true,
		},
	}
	if err := cold.initV2TrafficLocked(); err != nil {
		t.Fatal(err)
	}
	observer := httptest.NewServer(httpHandler(cold))
	cold.observerURL = observer.URL + "/observer?token=test-observer"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		cold.mu.Lock()
		var procs []*process
		for id, p := range cold.processes {
			cold.stopLocked(id)
			procs = append(procs, p)
		}
		for _, prep := range cold.v2.prepared {
			prep.process.cleanup()
		}
		cold.mu.Unlock()
		for _, p := range procs {
			select {
			case <-p.done:
			case <-time.After(3 * time.Second):
				t.Error("cold restart child did not exit")
			}
		}
		observer.Close()
	})
	cold.mu.Lock()
	_ = cold.reconcileV2Locked(ctx)
	cold.mu.Unlock()
	return cold, ctx
}

func stopAllProcesses(t *testing.T, s *runtimeState) {
	t.Helper()
	s.mu.Lock()
	var procs []*process
	for id, p := range s.processes {
		s.stopLocked(id)
		procs = append(procs, p)
	}
	for id, prep := range s.v2.prepared {
		prep.process.cleanup()
		delete(s.v2.prepared, id)
	}
	s.mu.Unlock()
	for _, p := range procs {
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Fatal("child process did not exit")
		}
	}
}

func freeLocalPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

// A5: a persisted pause or revoke must clear LastApplied so a subsequent
// unready upsert cannot resurrect pre-pause port/ACL/targets/billing period on
// offline cacheOnly or recovery_required restart.
func TestV2PauseBoundaryPreventsPrePauseResurrection(t *testing.T) {
	for _, mode := range []string{"cache_only_after_stopped", "recovery_required_after_stopped", "crash_during_stopping"} {
		t.Run(mode, func(t *testing.T) {
			s, ctx, target := v2TestFixture(t)
			gen1 := v2TestCommand(t, "pause-boundary-rule-001", target)
			gen1.BillingPeriodID = "billing-period-gen1-001"
			gen1.Rule.Billing = true
			gen1.Rule.EntitlementVersion = 1
			var hashErr error
			gen1.RuntimeHash, hashErr = RuntimeHash(*gen1.Rule)
			if hashErr != nil {
				t.Fatal(hashErr)
			}

			req, resp := v2TestResponse(s, []V2Command{gen1})
			if err := s.applyV2Response(ctx, req, resp); err != nil {
				t.Fatal(err)
			}
			v2WaitState(t, s, ctx, gen1.RuleID, "ready")

			// Gen2: pause.
			gen2 := V2Command{CommandID: gen1.RuleID + "-cmd-2", RuleID: gen1.RuleID, Generation: 2, Action: "pause"}
			req = s.v2Request("test-instance")
			resp = V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen2}}
			if mode == "crash_during_stopping" {
				// Simulate pause persisted directly before stopping finished, then immediate cold restart.
				s.mu.Lock()
				stopAll := func() {
					// Write pause command state directly to disk as if process crashed mid-stop.
					next := s.v2.disk
					next.Records = map[string]v2Record{gen1.RuleID: {Command: gen2, State: "stopping", LastApplied: next.Records[gen1.RuleID].LastApplied}}
					if err := writeV2PrivateJSON(s.v2.path, next); err != nil {
						t.Fatal(err)
					}
					s.v2.disk = next
				}
				stopAll()
				s.mu.Unlock()
				stopAllProcesses(t, s)
				cold, _ := v2ColdRestart(t, s.cfg, false)
				cold.mu.Lock()
				p := cold.processes[gen1.RuleID]
				rec := cold.v2.disk.Records[gen1.RuleID]
				cold.mu.Unlock()
				if p != nil || rec.State != "stopped" || rec.LastApplied != nil {
					t.Fatalf("pause stop did not stay stopped and clear LastApplied: proc=%v rec=%+v", p, rec)
				}
				return
			}

			if err := s.applyV2Response(ctx, req, resp); err != nil {
				t.Fatal(err)
			}
			v2WaitState(t, s, ctx, gen1.RuleID, "stopped")

			// Gen3: resume with updated port/ACL/billing period, but fail to start (bad/unreachable binary path for Gen3
			// or persisted directly before Gen3 reaches ready).
			gen3 := v2TestCommand(t, gen1.RuleID, target)
			gen3.CommandID = gen1.RuleID + "-cmd-3"
			gen3.Generation = 3
			gen3.Rule.Version = 2
			gen3.Rule.ListenPort = freeLocalPort(t)
			gen3.Rule.AllowedSources = []string{"203.0.113.10"}
			gen3.BillingPeriodID = "billing-period-gen3-001"
			gen3.Rule.Billing = true
			gen3.Rule.EntitlementVersion = 2
			gen3.RuntimeHash, hashErr = RuntimeHash(*gen3.Rule)
			if hashErr != nil {
				t.Fatal(hashErr)
			}

			// Apply Gen3 while blocking process startup by temporarily setting invalid GostBinary on s,
			// so Gen3 stays persisted/failed and never reaches ready before restart.
			origBin := s.cfg.GostBinary
			s.cfg.GostBinary = filepath.Join(t.TempDir(), "nonexistent-gost")
			req = s.v2Request("test-instance")
			resp = V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen3}}
			_ = s.applyV2Response(ctx, req, resp)
			s.cfg.GostBinary = origBin
			if got := s.v2.disk.Records[gen1.RuleID].Command.CommandID; got != gen3.CommandID {
				t.Fatalf("Gen3 was not persisted to disk: got %s", got)
			}
			stopAllProcesses(t, s)

			// Cold restart (either cacheOnly or RecoveryRequired): old Gen1 must NOT resurrect!
			cold, _ := v2ColdRestart(t, s.cfg, mode == "recovery_required_after_stopped")
			cold.mu.Lock()
			proc := cold.processes[gen1.RuleID]
			rec := cold.v2.disk.Records[gen1.RuleID]
			cold.mu.Unlock()
			if proc != nil {
				t.Fatalf("pre-pause Gen1 resurrected after pause boundary: running=%+v", proc.rule)
			}
			if rec.LastApplied != nil {
				t.Fatalf("LastApplied leaked across pause boundary: %+v", rec.LastApplied)
			}
			if c, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(gen1.Rule.ListenPort)), 150*time.Millisecond); err == nil {
				c.Close()
				t.Fatalf("pre-pause port %d is still accepting connections", gen1.Rule.ListenPort)
			}
		})
	}
}

// Continuous running updates (upsert -> upsert without pause) MUST preserve keep_last,
// while Gen3 reaching ready restarts Gen3 cleanly on cold restart, and legacy disk state
// with pause+LastApplied is cleared on subsequent upsert.
func TestV2ContinuousKeepLastAndGen3ReadyAndLegacyDiskState(t *testing.T) {
	// 1. Continuous upsert -> unready upsert keeps Gen1 on offline cold restart.
	t.Run("continuous_upsert_keeps_last_applied", func(t *testing.T) {
		s, ctx, target := v2TestFixture(t)
		gen1 := v2TestCommand(t, "keep-last-live-rule", target)
		req, resp := v2TestResponse(s, []V2Command{gen1})
		if err := s.applyV2Response(ctx, req, resp); err != nil {
			t.Fatal(err)
		}
		v2WaitState(t, s, ctx, gen1.RuleID, "ready")

		gen2 := v2TestCommand(t, gen1.RuleID, target)
		gen2.CommandID = gen1.RuleID + "-cmd-2"
		gen2.Generation = 2
		gen2.Rule.ListenPort = freeLocalPort(t)
		var hashErr error
		gen2.RuntimeHash, hashErr = RuntimeHash(*gen2.Rule)
		if hashErr != nil {
			t.Fatal(hashErr)
		}
		origBin := s.cfg.GostBinary
		s.cfg.GostBinary = filepath.Join(t.TempDir(), "nonexistent-gost")
		req = s.v2Request("test-instance")
		resp = V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen2}}
		_ = s.applyV2Response(ctx, req, resp)
		s.cfg.GostBinary = origBin
		stopAllProcesses(t, s)

		cold, _ := v2ColdRestart(t, s.cfg, false)
		cold.mu.Lock()
		p := cold.processes[gen1.RuleID]
		cold.mu.Unlock()
		if p == nil || p.rule.ListenPort != gen1.Rule.ListenPort {
			t.Fatalf("continuous update lost keep_last fallback to Gen1: proc=%v", p)
		}
	})

	// 2. Gen1 -> Gen2(pause) -> Gen3(upsert, ready) restarts Gen3 (not Gen1) on offline restart.
	t.Run("gen3_ready_restarts_gen3", func(t *testing.T) {
		s, ctx, target := v2TestFixture(t)
		gen1 := v2TestCommand(t, "gen3-ready-rule-0001", target)
		req, resp := v2TestResponse(s, []V2Command{gen1})
		if err := s.applyV2Response(ctx, req, resp); err != nil {
			t.Fatal(err)
		}
		v2WaitState(t, s, ctx, gen1.RuleID, "ready")

		gen2 := V2Command{CommandID: gen1.RuleID + "-cmd-2", RuleID: gen1.RuleID, Generation: 2, Action: "pause"}
		req = s.v2Request("test-instance")
		resp = V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen2}}
		if err := s.applyV2Response(ctx, req, resp); err != nil {
			t.Fatal(err)
		}
		v2WaitState(t, s, ctx, gen1.RuleID, "stopped")

		gen3 := v2TestCommand(t, gen1.RuleID, target)
		gen3.CommandID = gen1.RuleID + "-cmd-3"
		gen3.Generation = 3
		gen3.BillingPeriodID = "billing-period-gen3-001"
		req = s.v2Request("test-instance")
		resp = V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen3}}
		if err := s.applyV2Response(ctx, req, resp); err != nil {
			t.Fatal(err)
		}
		v2WaitState(t, s, ctx, gen1.RuleID, "ready")
		stopAllProcesses(t, s)

		cold, _ := v2ColdRestart(t, s.cfg, false)
		cold.mu.Lock()
		p := cold.processes[gen1.RuleID]
		cold.mu.Unlock()
		if p == nil || p.rule.ListenPort != gen3.Rule.ListenPort || p.v2BillingPeriod != "billing-period-gen3-001" {
			t.Fatalf("Gen3 did not restart with Gen3 config/billing: proc=%+v", p)
		}
	})

	// 3. Legacy disk state with stopped pause + stale LastApplied clears LastApplied when Gen3 arrives.
	t.Run("legacy_disk_pause_clears_on_gen3", func(t *testing.T) {
		s, ctx, target := v2TestFixture(t)
		gen1 := v2TestCommand(t, "legacy-pause-rule", target)
		gen2 := V2Command{CommandID: gen1.RuleID + "-cmd-2", RuleID: gen1.RuleID, Generation: 2, Action: "pause"}
		s.mu.Lock()
		legacy := s.v2.disk
		s.mu.Unlock()
		legacy.ControlEpoch = "control-epoch-v2"
		legacy.Revision = 2
		legacy.OfflinePolicy = KeepLast
		legacy.Records = map[string]v2Record{
			gen1.RuleID: {Command: gen2, State: "stopped", LastApplied: &gen1},
		}
		if err := writeV2PrivateJSON(s.v2.path, legacy); err != nil {
			t.Fatal(err)
		}
		loaded, err := loadV2State(s.cfg, "agent-test-v2")
		if err != nil {
			t.Fatalf("legacy disk pause state failed load: %v", err)
		}
		s.mu.Lock()
		s.v2.disk = loaded
		s.mu.Unlock()

		// Snapshot must still capture pre-recovery ExpectedLastApplied without error.
		snap, err := s.recoverySnapshot()
		if err != nil || len(snap.Records) != 1 || snap.Records[0].LastApplied == nil {
			t.Fatalf("snapshot did not preserve legacy ExpectedLastApplied ref: %+v err=%v", snap.Records, err)
		}

		// Recovery stop clears LastApplied cleanly.
		plan := recoveryTestPlan(s, snap)
		plan.Decisions[0].Command.Generation = 3
		plan.Decisions[0].Command.CommandID = gen1.RuleID + "-cmd-3"
		if _, err := s.applyRecoveryPlan(ctx, plan); err != nil {
			t.Fatalf("applyRecoveryPlan stop failed: %v", err)
		}
		s.mu.Lock()
		if got := s.v2.disk.Records[gen1.RuleID].LastApplied; got != nil {
			s.mu.Unlock()
			t.Fatalf("recovery stop did not clear LastApplied: %+v", got)
		}
		s.mu.Unlock()

		// And unblocking + receiving Gen3 upsert directly over legacy disk state also clears LastApplied.
		s2, ctx2, target2 := v2TestFixture(t)
		gen1b := v2TestCommand(t, "legacy-pause-rule-2", target2)
		gen2b := V2Command{CommandID: gen1b.RuleID + "-cmd-2", RuleID: gen1b.RuleID, Generation: 2, Action: "pause"}
		s2.mu.Lock()
		legacy2 := s2.v2.disk
		s2.mu.Unlock()
		legacy2.ControlEpoch = "control-epoch-v2"
		legacy2.Revision = 2
		legacy2.OfflinePolicy = KeepLast
		legacy2.Records = map[string]v2Record{
			gen1b.RuleID: {Command: gen2b, State: "stopped", LastApplied: &gen1b},
		}
		if err := writeV2PrivateJSON(s2.v2.path, legacy2); err != nil {
			t.Fatal(err)
		}
		s2.mu.Lock()
		s2.v2.disk = legacy2
		s2.mu.Unlock()
		gen3b := v2TestCommand(t, gen1b.RuleID, target2)
		gen3b.CommandID = gen1b.RuleID + "-cmd-3"
		gen3b.Generation = 3
		gen3b.Rule.ListenPort = freeLocalPort(t)
		var hashErr error
		gen3b.RuntimeHash, hashErr = RuntimeHash(*gen3b.Rule)
		if hashErr != nil {
			t.Fatal(hashErr)
		}
		origBin := s2.cfg.GostBinary
		s2.cfg.GostBinary = filepath.Join(t.TempDir(), "nonexistent-gost")
		req := s2.v2Request("test-instance")
		resp := V2SyncResponse{ProtocolVersion: ProtocolV2, AgentID: req.AgentID, RequestID: req.RequestID, ControlEpoch: "control-epoch-v2", PreviousRevision: req.AppliedRevision, Revision: req.AppliedRevision + 1, Status: "ready", OfflinePolicy: KeepLast, Commands: []V2Command{gen3b}}
		if err := s2.applyV2Response(ctx2, req, resp); err != nil {
			s2.cfg.GostBinary = origBin
			t.Fatalf("unexpected applyV2Response result for gen3b: %v", err)
		}
		s2.cfg.GostBinary = origBin
		s2.mu.Lock()
		if got := s2.v2.disk.Records[gen1b.RuleID].LastApplied; got != nil {
			s2.mu.Unlock()
			t.Fatalf("legacy disk pause leaked LastApplied onto Gen3: %+v", got)
		}
		s2.mu.Unlock()
	})
}
