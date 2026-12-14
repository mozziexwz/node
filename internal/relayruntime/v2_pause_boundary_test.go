package relayruntime

import (
	"context"
	"encoding/json"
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

func TestContinuousOfflineFallback(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		for _, skip := range []bool{false, true} {
			s, ctx, target := v2TestFixture(t)
			first := v2TestCommand(t, "continuous-rule-v2", target)
			req, resp := v2TestResponse(s, []V2Command{first})
			if err := s.applyV2Response(ctx, req, resp); err != nil {
				t.Fatal(err)
			}
			v2WaitState(t, s, ctx, first.RuleID, "ready")
			bin := s.cfg.GostBinary
			s.cfg.GostBinary = filepath.Join(t.TempDir(), "nonexistent")
			for n := 2; n <= 4; n++ {
				if skip && n == 3 {
					continue
				}
				cmd := v2TestCommand(t, first.RuleID, target)
				cmd.CommandID = first.RuleID + "-cmd-" + strconv.Itoa(n)
				cmd.Generation = int64(n)
				req, resp = v2TestResponse(s, []V2Command{cmd})
				if err := s.applyV2Response(ctx, req, resp); err != nil {
					t.Fatal(err)
				}
				if n == 2 {
					v2WaitState(t, s, ctx, first.RuleID, "failed")
				}
				row := s.v2.disk.Records[first.RuleID]
				if row.Command.Generation != int64(n) || row.LastApplied == nil || row.LastApplied.Generation != 1 {
					t.Fatal("intent not retained")
				}
			}
			s.cfg.GostBinary = bin
			stopAllProcesses(t, s)
			cold, _ := v2ColdRestart(t, s.cfg, recovery)
			cold.mu.Lock()
			p := cold.processes[first.RuleID]
			cold.mu.Unlock()
			if (p == nil) != skip {
				t.Fatalf("recovery=%v skipped generation=%v running=%v", recovery, skip, p != nil)
			}
			if !skip {
				if p.rule.ListenPort != first.Rule.ListenPort || p.v2BillingPeriod != first.BillingPeriodID {
					t.Fatal("wrong fallback")
				}
				c := v2Connect(t, first)
				c.Close()
			}
			stopAllProcesses(t, cold)
		}
	}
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

func TestV2LegacyPostPauseGen3IsolatedOnFrozenRestart(t *testing.T) {
	waitListening := func(t *testing.T, port int, wantUp bool) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		if !wantUp {
			time.Sleep(150 * time.Millisecond)
			if c, err := net.DialTimeout("tcp4", addr, 150*time.Millisecond); err == nil {
				c.Close()
				t.Fatalf("port %d accepted TCP connection when it should stay isolated", port)
			}
			return
		}
		for time.Now().Before(deadline) {
			if c, err := net.DialTimeout("tcp4", addr, 150*time.Millisecond); err == nil {
				c.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("port %d never started listening", port)
	}

	makeGen := func(ruleID, target string, gen int64, bp string) V2Command {
		cmd := v2TestCommand(t, ruleID, target)
		cmd.CommandID = ruleID + "-cmd-" + strconv.FormatInt(gen, 10)
		cmd.Generation = gen
		cmd.BillingPeriodID = bp
		cmd.Rule.Billing = true
		cmd.Rule.EntitlementVersion = 1
		h, err := RuntimeHash(*cmd.Rule)
		if err != nil {
			t.Fatal(err)
		}
		cmd.RuntimeHash = h
		return cmd
	}

	for _, recoveryRequired := range []bool{false, true} {
		mode := "cache_only"
		if recoveryRequired {
			mode = "recovery_required"
		}
		t.Run(mode, func(t *testing.T) {
			s, _, target := v2TestFixture(t)

			// 1. Legacy Gen1 -> (Gen2 pause not visible directly) -> Gen3 failed with LastApplied=Gen1.
			lfGen1 := makeGen("legacy-failed-rule-01", target, 1, "bp-lf-gen1")
			lfGen3 := makeGen("legacy-failed-rule-01", target, 3, "bp-lf-gen3")

			// 2. Legacy Gen1 -> (Gen2 pause) -> Gen3 persisted with LastApplied=Gen1.
			lpGen1 := makeGen("legacy-persisted-001", target, 1, "bp-lp-gen1")
			lpGen3 := makeGen("legacy-persisted-001", target, 3, "bp-lp-gen3")

			// 3. Healthy sibling Gen1 ready.
			okGen1 := makeGen("healthy-keep-rule-01", target, 1, "bp-ok-gen1")

			// 4. Continuous Gen1 -> Gen2 failed (no generation gap): must preserve keep_last on Gen1.
			contGen1 := makeGen("continuous-gen2-0001", target, 1, "bp-cont-gen1")
			contGen2 := makeGen("continuous-gen2-0001", target, 2, "bp-cont-gen2")

			disk := v2DiskState{
				Schema:           ProtocolV2,
				OfflinePolicy:    KeepLast,
				ServerURL:        s.cfg.ServerURL,
				AgentID:          "agent-test-v2",
				ControlEpoch:     "control-epoch-v2",
				Revision:         10,
				RecoveryRequired: recoveryRequired,
				Records: map[string]v2Record{
					lfGen1.RuleID:   {Command: lfGen3, State: "failed", LastApplied: &lfGen1},
					lpGen1.RuleID:   {Command: lpGen3, State: "persisted", LastApplied: &lpGen1},
					okGen1.RuleID:   {Command: okGen1, State: "ready", LastApplied: &okGen1},
					contGen1.RuleID: {Command: contGen2, State: "failed", LastApplied: &contGen1},
				},
			}
			if recoveryRequired {
				disk.ManagementToken = "recovery-mgmt-token-0123456789abcdef"
				disk.Recovery = &v2RecoveryCheckpoint{RecoveryID: "rec_legacy_0123456789"}
			}
			rawDisk, err := json.Marshal(disk)
			if err != nil {
				t.Fatal(err)
			}
			var roundTrip v2DiskState
			if err := strictV2JSON(rawDisk, &roundTrip); err != nil {
				t.Fatalf("legacy/rollback strictV2JSON schema check failed: %v", err)
			}
			if err := writeV2PrivateJSON(s.v2.path, disk); err != nil {
				t.Fatal(err)
			}

			// Seed retained traffic journal sample to verify no global billing/traffic wipe.
			pendingEpoch := "epoch-legacy-traffic-001"
			sample := V2Traffic{
				ID:                 lfGen1.RuleID,
				Version:            1,
				Epoch:              pendingEpoch,
				BillingPeriodID:    "bp-lf-gen1",
				Sequence:           1,
				InputBytes:         4096,
				OutputBytes:        8192,
				CollectedFrom:      1000,
				CollectedUntil:     2000,
				EntitlementVersion: 1,
			}
			if err := writeV2PrivateJSON(filepath.Join(s.cfg.StateDir, "traffic-v2-journal.json"), v2TrafficState{
				SchemaVersion: 2,
				Pending:       map[string]V2Traffic{pendingEpoch: sample},
			}); err != nil {
				t.Fatal(err)
			}

			cold, coldCtx := v2ColdRestart(t, s.cfg, recoveryRequired)
			// Verify healthy sibling and continuous Gen1->Gen2 keep_last still run.
			waitListening(t, okGen1.Rule.ListenPort, true)
			waitListening(t, contGen1.Rule.ListenPort, true)
			// Verify generation-gap legacy records do NOT listen on old Gen1 ports.
			waitListening(t, lfGen1.Rule.ListenPort, false)
			waitListening(t, lpGen1.Rule.ListenPort, false)

			cold.mu.Lock()
			if cold.processes[lfGen1.RuleID] != nil || cold.processes[lpGen1.RuleID] != nil {
				cold.mu.Unlock()
				t.Fatal("legacy generation-gap rule started old process during frozen restart")
			}
			if p := cold.processes[contGen1.RuleID]; p == nil || p.v2BillingPeriod != "bp-cont-gen1" {
				cold.mu.Unlock()
				t.Fatalf("continuous keep_last lost process or billing period: %+v", p)
			}
			if got := cold.v2Traffic.Pending[pendingEpoch]; got != sample {
				cold.mu.Unlock()
				t.Fatalf("pending traffic sample altered/wiped: got=%+v want=%+v", got, sample)
			}
			if cold.v2.disk.Records[lfGen1.RuleID].LastApplied == nil || cold.v2.disk.Records[lpGen1.RuleID].LastApplied == nil {
				cold.mu.Unlock()
				t.Fatal("LastApplied recovery evidence unexpectedly wiped from disk record")
			}
			cold.mu.Unlock()

			if recoveryRequired {
				// Recovery snapshot preserves ExpectedLastApplied & pending traffic.
				snap, err := cold.recoverySnapshot()
				if err != nil {
					t.Fatalf("recoverySnapshot failed: %v", err)
				}
				var foundLF bool
				for _, rec := range snap.Records {
					if rec.RuleID == lfGen1.RuleID {
						foundLF = true
						if rec.LastApplied == nil || rec.LastApplied.Generation != 1 {
							t.Fatalf("snapshot lost ExpectedLastApplied for legacy record: %+v", rec)
						}
					}
				}
				if !foundLF || len(snap.Traffic) == 0 {
					t.Fatalf("snapshot missing expected record or pending traffic: foundLF=%v traffic=%+v", foundLF, snap.Traffic)
				}

				// Recovery stop on non-ready records produces terminal stopped proof in v2Request ACKs,
				// while unchanged healthy rule okGen1 adopts cleanly.
				plan := recoveryTestPlan(cold, snap)
				for i := range plan.Decisions {
					d := &plan.Decisions[i]
					if d.RuleID != okGen1.RuleID {
						d.Action = "stop"
						stopCmd := V2Command{
							CommandID:  d.RuleID + "-stop-4",
							RuleID:     d.RuleID,
							Generation: d.ExpectedCommand.Generation + 1,
							Action:     "revoke",
						}
						d.Command = &stopCmd
					}
				}
				if _, err := cold.applyRecoveryPlan(coldCtx, plan); err != nil {
					t.Fatalf("applyRecoveryPlan failed: %v", err)
				}
				reqAfter := cold.v2Request("recovery-stop-check")
				var stoppedAck, keepTraffic bool
				for _, ack := range reqAfter.Acks {
					if ack.RuleID == lfGen1.RuleID && ack.State == "stopped" {
						stoppedAck = true
					}
				}
				for _, tr := range reqAfter.Traffic {
					if tr.Epoch == pendingEpoch && tr.BillingPeriodID == "bp-lf-gen1" && tr.Sequence == 1 {
						keepTraffic = true
					}
				}
				if !stoppedAck || !keepTraffic {
					t.Fatalf("expected stopped proof ACK and preserved billing traffic, stoppedAck=%v keepTraffic=%v req=%+v", stoppedAck, keepTraffic, reqAfter)
				}
				return
			}

			// In cache_only mode, pending traffic appears once until acknowledged and clears cleanly after ACK.
			syncBefore := cold.v2Request("test-instance-pre")
			var sawPending bool
			for _, tr := range syncBefore.Traffic {
				if tr.Epoch == pendingEpoch && tr.BillingPeriodID == "bp-lf-gen1" {
					sawPending = true
				}
			}
			if !sawPending {
				t.Fatalf("expected retained traffic sample before ACK, got %+v", syncBefore.Traffic)
			}

			// Once live sync reconnects with empty commands (clearing cacheOnly and reconciling persisted lfGen3 to ready),
			// subsequent cold restart listens ONLY on lfGen3's port with lfGen3's billing period (never Gen1).
			req := cold.v2Request("test-instance-live")
			resp := V2SyncResponse{
				ProtocolVersion:  ProtocolV2,
				AgentID:          req.AgentID,
				RequestID:        req.RequestID,
				ControlEpoch:     "control-epoch-v2",
				PreviousRevision: req.AppliedRevision,
				Revision:         req.AppliedRevision,
				Status:           "ready",
				OfflinePolicy:    KeepLast,
				TrafficAcks:      []V2TrafficAck{{RuleID: lfGen1.RuleID, Epoch: pendingEpoch, Sequence: 1}},
				Commands:         []V2Command{},
			}
			if err := cold.applyV2Response(coldCtx, req, resp); err != nil {
				t.Fatalf("applyV2Response reconcile failed: %v", err)
			}
			v2WaitState(t, cold, coldCtx, lfGen3.RuleID, "ready")
			syncAfterAck := cold.v2Request("test-instance-dedup")
			for _, tr := range syncAfterAck.Traffic {
				if tr.Epoch == pendingEpoch {
					t.Fatalf("acked traffic epoch re-sent (dedup failed): %+v", tr)
				}
			}
			cold.mu.Lock()
			_, stillPending := cold.v2Traffic.Pending[pendingEpoch]
			cold.mu.Unlock()
			if stillPending {
				t.Fatal("traffic ack did not clear acked pending epoch cleanly")
			}
			stopAllProcesses(t, cold)

			cold2, _ := v2ColdRestart(t, s.cfg, false)
			waitListening(t, lfGen3.Rule.ListenPort, true)
			waitListening(t, lfGen1.Rule.ListenPort, false)
			cold2.mu.Lock()
			p3 := cold2.processes[lfGen3.RuleID]
			cold2.mu.Unlock()
			if p3 == nil || p3.rule.ListenPort != lfGen3.Rule.ListenPort || p3.v2BillingPeriod != "bp-lf-gen3" {
				t.Fatalf("post-ready restart did not run Gen3 config/billing: %+v", p3)
			}
		})
	}
}
