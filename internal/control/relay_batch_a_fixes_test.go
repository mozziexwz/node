package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

// A1: pausing/resuming during an entry-replacement grace period must not allow
// relayWaitsSatisfied to bypass WaitRetired before the retiring entry revokes.
func TestRelayEntryGracePauseAndResumeKeepsRetiringBarriers(t *testing.T) {
	for _, mode := range []string{"user_pause", "policy_pause", "verify_pause", "pre_paused"} {
		for _, topology := range []string{"entry_only", "entry_and_hop"} {
			t.Run(mode+"/"+topology, func(t *testing.T) {
				h := newHopFixture(t, 5)
				h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
				key := h.user.ID + ":route"
				h.create(t, "route")
				h.settle(t)

				if mode == "pre_paused" {
					if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
						t.Fatalf("pre-pause: %d %s", w.Code, w.Body.String())
					}
					h.settle(t)
				}

				oldEntry, newEntry := h.agents[0], h.agents[3]
				oldHop := h.agents[1]
				h.confirmRoute(t, "route", func(p map[string]any) {
					p["entryAgentId"] = newEntry.ID
					p["entryAddress"] = newEntry.Address
					p["entryAddresses"] = []string{newEntry.Address}
					p["graceHours"] = 48
					if topology == "entry_and_hop" {
						p["hops"] = []RouteStage{h.stage(1, 4)}
					}
				})
				// Drive cutover and settle pre-pause or active segments.
				h.settle(t)

				if mode != "pre_paused" {
					switch mode {
					case "user_pause":
						if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
							t.Fatalf("user pause: %d %s", w.Code, w.Body.String())
						}
					case "policy_pause":
						h.confirmRoute(t, "route", func(p map[string]any) { p["level"] = 2 })
					case "verify_pause":
						if err := h.app.Store.Update(func(s *State) error {
							r, _ := LoadDoc[UserRule](s, "user_rules", key)
							r.State = "paused"
							r.Verify = &RuleVerify{State: "paused", PausedAt: time.Now().UnixMilli()}
							return SaveDoc(s, "user_rules", key, r)
						}); err != nil {
							t.Fatal(err)
						}
					}
					h.settle(t)
				}

				paused := h.rule(t, key)
				if len(paused.RetiringSegments) == 0 {
					t.Fatalf("retiring entry missing after pause: %+v", paused)
				}
				var hasOldEntry bool
				for _, r := range paused.RetiringSegments {
					if r.AgentID == oldEntry.ID {
						hasOldEntry = true
						if r.LastCommandAction == "revoke" {
							t.Fatalf("old entry revoked during grace: %+v", r)
						}
					}
					if topology == "entry_and_hop" && r.AgentID == oldHop.ID && r.LastCommandAction == "revoke" {
						t.Fatalf("old hop revoked while old entry was still in grace: %+v", r)
					}
				}
				if !hasOldEntry {
					t.Fatal("retiring old entry disappeared during pause")
				}
				if paused.Migration == nil || paused.Migration.Stage != "tightening_acl" {
					t.Fatalf("ACL hold disappeared while retiring entry remained in grace: %+v", paused.Migration)
				}
				var hopSeg *RelaySegment
				for i := range paused.Segments {
					if paused.Segments[i].AgentID == oldHop.ID {
						hopSeg = &paused.Segments[i]
						break
					}
				}
				if hopSeg == nil || !slices.Contains(hopSeg.Runtime.AllowedSources, oldEntry.Address) {
					t.Fatalf("downstream hop prematurely dropped old entry IP while paused: %+v", hopSeg)
				}

				// Resume while grace is active: both old entry and new entry must resume,
				// and the downstream hop must still admit the old entry IP.
				switch mode {
				case "user_pause", "pre_paused":
					if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": false}); w.Code != http.StatusOK {
						t.Fatalf("resume: %d %s", w.Code, w.Body.String())
					}
				case "policy_pause":
					h.confirmRoute(t, "route", func(p map[string]any) { p["level"] = 1 })
				case "verify_pause":
					if err := h.app.Store.Update(func(s *State) error {
						r, _ := LoadDoc[UserRule](s, "user_rules", key)
						relayResumeRule(&r)
						r.Verify = &RuleVerify{State: "ok", PassedAt: time.Now().UnixMilli(), CheckedAt: time.Now().UnixMilli(), Code: executor.VerifyOK}
						return SaveDoc(s, "user_rules", key, r)
					}); err != nil {
						t.Fatal(err)
					}
				}
				h.settle(t)
				resumed := h.rule(t, key)
				var oldEntryRetiring *RetiringSegment
				for i := range resumed.RetiringSegments {
					if resumed.RetiringSegments[i].AgentID == oldEntry.ID {
						oldEntryRetiring = &resumed.RetiringSegments[i]
					}
				}
				if oldEntryRetiring == nil || oldEntryRetiring.LastCommandAction != "upsert" || oldEntryRetiring.AckState != "ready" {
					t.Fatalf("old entry did not resume inside grace window: %+v", oldEntryRetiring)
				}
				var hopResumed *RelaySegment
				for i := range resumed.Segments {
					if resumed.Segments[i].AgentID == oldHop.ID {
						hopResumed = &resumed.Segments[i]
					}
				}
				if hopResumed == nil || !slices.Contains(hopResumed.Runtime.AllowedSources, oldEntry.Address) || !slices.Contains(hopResumed.Runtime.AllowedSources, newEntry.Address) {
					t.Fatalf("resumed hop does not admit both entries: %+v", hopResumed)
				}

				// Expire grace period, but delay old entry revoke ACK: downstream must still wait.
				h.editRule(t, key, func(r *UserRule) {
					for i := range r.RetiringSegments {
						if r.RetiringSegments[i].AgentID == oldEntry.ID {
							r.RetiringSegments[i].GraceUntil = time.Now().UnixMilli() - 1
						}
					}
				})
				// Sync old entry once so revoke command is issued, without sending its stopped ACK yet.
				issuedOld := h.sync(t, 0, h.acks(0)...).Commands
				if len(issuedOld) != 1 || issuedOld[0].Action != "revoke" {
					t.Fatalf("expected revoke on old entry after grace expiry, got %+v", issuedOld)
				}
				// Sync downstream nodes while old entry has NOT confirmed stopped.
				for _, idx := range []int{1, 2, 3} {
					h.step(t, idx)
				}
				waiting := h.rule(t, key)
				if waiting.Migration == nil || len(waiting.RetiringSegments) == 0 {
					t.Fatalf("downstream converged before old entry confirmed revoke: %+v", waiting)
				}
				// Now record old entry's command and confirm revoke via settle: everything converges.
				h.last[0][issuedOld[0].RuleID] = issuedOld[0]
				h.settle(t)
				final := h.rule(t, key)
				if final.Migration != nil || len(final.RetiringSegments) != 0 {
					t.Fatalf("migration did not finalize after old entry confirmed revoke: %+v", final)
				}
				for _, seg := range final.Segments {
					if seg.AgentID == oldHop.ID && !slices.Equal(seg.Runtime.AllowedSources, []string{newEntry.Address}) {
						t.Fatalf("hop did not narrow to new entry after revoke confirmation: %v", seg.Runtime.AllowedSources)
					}
				}
			})
		}
	}

	// Also verify deleting a paused rule during entry grace still converges cleanly.
	t.Run("delete_while_paused_in_grace", func(t *testing.T) {
		h := newHopFixture(t, 4)
		h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
		key := h.user.ID + ":route"
		h.create(t, "route")
		h.settle(t)
		h.confirmRoute(t, "route", func(p map[string]any) {
			p["entryAgentId"] = h.agents[3].ID
			p["entryAddress"] = h.agents[3].Address
			p["entryAddresses"] = []string{h.agents[3].Address}
			p["graceHours"] = 48
		})
		h.settle(t)
		if w := commerceTestRequest(h.mux, h.user, http.MethodPatch, "/api/user/routes/route/rules", map[string]any{"paused": true}); w.Code != http.StatusOK {
			t.Fatalf("pause: %d", w.Code)
		}
		h.settle(t)
		if w := commerceTestRequest(h.mux, h.user, http.MethodDelete, "/api/user/routes/route/rules", nil); w.Code != http.StatusAccepted {
			t.Fatalf("delete: %d %s", w.Code, w.Body.String())
		}
		h.settle(t)
		if err := h.app.Store.View(func(s *State) error {
			if _, exists := s.Docs["user_rules"][key]; exists {
				t.Error("deleted rule remained live")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// A2: post-migration exit segments run under seg.DeployID, not business rule.ID.
// Member diagnosis, 24h probe, admin hop-status, and verification exit-reachability
// must target seg.effectiveRuleID(rule.ID) while retaining business rule.ID ownership.
func TestRelayPostMigrationDeployIDExitProbesAndHopStatus(t *testing.T) {
	h := newHopFixture(t, 5)
	for i := range h.requests {
		h.requests[i].Capabilities = append(h.requests[i].Capabilities, relayruntime.TargetProbeCapability)
		h.agents[i].Capabilities = append(h.agents[i].Capabilities, relayruntime.TargetProbeCapability)
	}
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	orig := h.create(t, "route")
	h.settle(t)

	// Record a pre-migration probe sample under business rule.ID.
	start := time.Now()
	h.app.relayProbeTick(context.Background(), start)
	ch0 := h.sync(t, 2)
	if len(ch0.TargetProbes) != 1 || ch0.TargetProbes[0].RuleID != orig.ID {
		t.Fatalf("pre-migration probe wrong ruleID: %+v", ch0.TargetProbes)
	}
	h.requests[2].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: ch0.TargetProbes[0].ID, RuleID: orig.ID, Status: "success", LatencyMS: 5}}
	h.sync(t, 2)
	h.requests[2].TargetProbeResults = nil
	deadline := time.Now().Add(2 * time.Second)
	for len(h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("pre-migration sample not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Replace exit online with a multi-exit pool [3, 4] so both exits use DeployID.
	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3, 4) })
	// Drive pre-cutover exit verification probes, then settle.
	for round := 0; round < 2; round++ {
		h.step(t, 3)
		h.step(t, 4)
	}
	// Before cutover finishes, diagnosing a newly added exit returns a clean failure, not a wrong probe.
	wEarly := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/diagnose?exit=1", nil)
	if wEarly.Code != http.StatusOK || !strings.Contains(wEarly.Body.String(), `"status":"failed"`) {
		t.Fatalf("mid-migration diagnose unexpected response: %d %s", wEarly.Code, wEarly.Body.String())
	}

	for _, idx := range []int{3, 4} {
		h.app.relayCheckMigrationExits(context.Background())
		out := h.sync(t, idx, h.acks(idx)...)
		if len(out.TargetProbes) != 1 {
			t.Fatalf("missing pre-cutover probe on exit %d: %+v", idx, out.TargetProbes)
		}
		h.requests[idx].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: out.TargetProbes[0].ID, RuleID: out.TargetProbes[0].RuleID, Status: "success", LatencyMS: 4}}
		h.step(t, idx)
		h.requests[idx].TargetProbeResults = nil
		h.awaitRule(t, key, func(r UserRule) bool {
			return r.Migration == nil || len(r.Migration.VerifiedExits) == idx-2
		})
	}
	h.settle(t)

	migrated := h.rule(t, key)
	var exit0, exit1 RelaySegment
	for _, seg := range migrated.Segments {
		switch seg.AgentID {
		case h.agents[3].ID:
			exit0 = seg
		case h.agents[4].ID:
			exit1 = seg
		}
	}
	if exit0.DeployID == "" || exit0.DeployID == migrated.ID || exit1.DeployID == "" || exit1.DeployID == migrated.ID {
		t.Fatalf("expected distinct DeployIDs after exit swap: exit0=%+v exit1=%+v", exit0, exit1)
	}

	// 1. Admin hop-status must match command by effectiveRuleID (DeployID).
	wHop := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodGet, "/api/admin/user-rules/"+migrated.ID+"/hop-status", nil)
	if wHop.Code != http.StatusOK {
		t.Fatalf("hop-status HTTP %d: %s", wHop.Code, wHop.Body.String())
	}
	var hopResp struct {
		Hops []struct {
			AgentID string `json:"agentId"`
			Healthy bool   `json:"healthy"`
			Summary string `json:"summary"`
		} `json:"hops"`
	}
	if err := json.Unmarshal(wHop.Body.Bytes(), &hopResp); err != nil {
		t.Fatal(err)
	}
	for _, hop := range hopResp.Hops {
		if (hop.AgentID == h.agents[3].ID || hop.AgentID == h.agents[4].ID) && !hop.Healthy {
			t.Fatalf("migrated exit hop reported unhealthy: %+v", hop)
		}
	}

	// 2. Member diagnosis (exit=1) must dispatch TargetProbeRequest with exit1.DeployID.
	diagRes := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		diagRes <- commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/diagnose?exit=1", nil)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for {
		h.app.relayDiagnostics.mu.Lock()
		nJobs := len(h.app.relayDiagnostics.jobs)
		h.app.relayDiagnostics.mu.Unlock()
		if nJobs > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("diagnose did not enqueue probe")
		}
		time.Sleep(5 * time.Millisecond)
	}
	chDiag := h.sync(t, 4)
	if len(chDiag.TargetProbes) != 1 || chDiag.TargetProbes[0].RuleID != exit1.DeployID {
		t.Fatalf("diagnose used wrong RuleID %+v, want %s", chDiag.TargetProbes, exit1.DeployID)
	}
	// A bogus report using business rule.ID must be ignored.
	h.requests[4].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chDiag.TargetProbes[0].ID, RuleID: migrated.ID, Status: "success", LatencyMS: 99}}
	ignored := h.sync(t, 4)
	if len(ignored.TargetProbeAcks) != 0 {
		t.Fatalf("broker acknowledged mismatched business rule.ID: %+v", ignored.TargetProbeAcks)
	}
	// Real reply with DeployID succeeds.
	h.requests[4].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chDiag.TargetProbes[0].ID, RuleID: exit1.DeployID, Status: "success", LatencyMS: 11}}
	h.sync(t, 4)
	h.requests[4].TargetProbeResults = nil
	select {
	case wDiag := <-diagRes:
		if wDiag.Code != http.StatusOK || !strings.Contains(wDiag.Body.String(), `"status":"success"`) || !strings.Contains(wDiag.Body.String(), `"latencyMs":11`) {
			t.Fatalf("diagnose failed: %d %s", wDiag.Code, wDiag.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("diagnose timed out")
	}

	// 3. 24h probe scheduler must use exit0.DeployID and append to business orig.ID history.
	h.tickAt(t, start.Add(3*time.Minute))
	chProbe := h.sync(t, 3)
	if len(chProbe.TargetProbes) != 1 || chProbe.TargetProbes[0].RuleID != exit0.DeployID {
		t.Fatalf("scheduled probe used wrong RuleID %+v, want %s", chProbe.TargetProbes, exit0.DeployID)
	}
	h.requests[3].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chProbe.TargetProbes[0].ID, RuleID: exit0.DeployID, Status: "success", LatencyMS: 17}}
	h.sync(t, 3)
	h.requests[3].TargetProbeResults = nil
	deadline = time.Now().Add(2 * time.Second)
	for len(h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("post-migration probe sample not appended to business rule series: %v", h.app.relayProbe.series(orig.ID, time.Now().UnixMilli()))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 4. Verification under enforce: relayExitReachesTarget must probe exit0.DeployID so a stopped target
	// reclassifies VerifyTunnelFailed -> VerifyTargetDown instead of incrementing retries/failing an active rule.
	setDonation(t, h.relayV2Fixture, "enforce")
	h.editRule(t, key, func(r *UserRule) {
		r.Verify = &RuleVerify{State: "ok", PassedAt: time.Now().UnixMilli() - 10000, NextAt: time.Now().UnixMilli() - 1}
	})
	verifyDone := make(chan struct{})
	go func() {
		defer close(verifyDone)
		h.app.verifyRule(context.Background(), key, func(_ context.Context, _ string, _ []byte, _ executor.VerifyOptions) (executor.VerifyReport, error) {
			return executor.VerifyReport{Code: executor.VerifyTunnelFailed}, nil
		})
	}()
	deadline = time.Now().Add(2 * time.Second)
	for {
		h.app.relayDiagnostics.mu.Lock()
		nJobs := len(h.app.relayDiagnostics.jobs)
		h.app.relayDiagnostics.mu.Unlock()
		if nJobs > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("verifyRule did not start exit probe")
		}
		time.Sleep(5 * time.Millisecond)
	}
	chVer := h.sync(t, 3)
	if len(chVer.TargetProbes) != 1 || chVer.TargetProbes[0].RuleID != exit0.DeployID {
		t.Fatalf("verify exit probe used wrong RuleID %+v, want %s", chVer.TargetProbes, exit0.DeployID)
	}
	h.requests[3].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chVer.TargetProbes[0].ID, RuleID: exit0.DeployID, Status: "failed"}}
	h.sync(t, 3)
	h.requests[3].TargetProbeResults = nil
	<-verifyDone
	afterVer := h.rule(t, key)
	if afterVer.Verify.Code != executor.VerifyTargetDown || afterVer.Verify.Retries != 0 || afterVer.Verify.FailedSince != 0 || afterVer.Verify.State != "ok" {
		t.Fatalf("verify did not forgive unreachable target after exit probe: %+v", afterVer.Verify)
	}

	// 5. Unavailable probe reply must not append a sample, and offline exit returns failure cleanly.
	h.tickAt(t, start.Add(6*time.Minute))
	chUnavail := h.sync(t, 3)
	if len(chUnavail.TargetProbes) != 1 || chUnavail.TargetProbes[0].RuleID != exit0.DeployID {
		t.Fatalf("expected scheduled probe on exit0 DeployID, got %+v", chUnavail.TargetProbes)
	}
	h.requests[3].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chUnavail.TargetProbes[0].ID, RuleID: exit0.DeployID, Status: "unavailable"}}
	h.sync(t, 3)
	h.requests[3].TargetProbeResults = nil
	deadline = time.Now().Add(2 * time.Second)
	for probeJobs(h.app) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("unavailable probe did not settle")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())); got != 2 {
		t.Fatalf("unavailable probe created bogus sample: len=%d", got)
	}
	h.editRule(t, key, func(r *UserRule) { r.Verify = &RuleVerify{State: "ok", PassedAt: time.Now().UnixMilli()} })
	if err := h.app.Store.Update(func(s *State) error {
		a, _ := LoadDoc[RelayAgent](s, "relay_agents", h.agents[4].ID)
		a.LastSeen = 1
		return SaveDoc(s, "relay_agents", a.ID, a)
	}); err != nil {
		t.Fatal(err)
	}
	wOff := commerceTestRequest(h.mux, h.user, http.MethodPost, "/api/user/routes/route/diagnose?exit=1", nil)
	if wOff.Code != http.StatusOK || !strings.Contains(wOff.Body.String(), `"status":"failed"`) {
		t.Fatalf("offline exit diagnose: %d %s", wOff.Code, wOff.Body.String())
	}

	// 6. port_forward entry swap also gets a DeployID and probes cleanly via entry/exit node.
	h2 := newHopFixture(t, 3)
	t.Cleanup(func() { h2.app.relayWorkCancel(); h2.app.relayWorkWG.Wait() })
	for i := range h2.requests {
		h2.requests[i].Capabilities = append(h2.requests[i].Capabilities, relayruntime.TargetProbeCapability)
		h2.agents[i].Capabilities = append(h2.agents[i].Capabilities, relayruntime.TargetProbeCapability)
	}
	if err := h2.app.Store.Update(func(s *State) error {
		return SaveDoc(s, "routes", "pf", Route{ID: "pf", Name: "PF", Type: "port_forward", EntryAgentID: h2.agents[0].ID, EntryAddress: h2.agents[0].Address, Enabled: true, RateMbps: 5, Level: 1})
	}); err != nil {
		t.Fatal(err)
	}
	pfOrig := h2.create(t, "pf")
	h2.settle(t)
	h2.confirmRoute(t, "pf", func(p map[string]any) {
		p["entryAgentId"] = h2.agents[2].ID
		p["entryAddress"] = h2.agents[2].Address
		p["entryAddresses"] = []string{h2.agents[2].Address}
		p["graceHours"] = 0
	})
	for round := 0; round < 2; round++ {
		h2.step(t, 2)
	}
	h2.app.relayCheckMigrationExits(context.Background())
	outPF := h2.sync(t, 2, h2.acks(2)...)
	if len(outPF.TargetProbes) != 1 {
		t.Fatalf("missing pre-cutover probe on port_forward new entry: %+v", outPF.TargetProbes)
	}
	h2.requests[2].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: outPF.TargetProbes[0].ID, RuleID: outPF.TargetProbes[0].RuleID, Status: "success", LatencyMS: 3}}
	h2.step(t, 2)
	h2.requests[2].TargetProbeResults = nil
	h2.awaitRule(t, h2.user.ID+":pf", func(r UserRule) bool {
		return r.Migration == nil || len(r.Migration.VerifiedExits) == 1
	})
	h2.settle(t)
	pfAfter := h2.rule(t, h2.user.ID+":pf")
	if pfAfter.Segments[0].DeployID == "" || pfAfter.Segments[0].DeployID == pfOrig.ID {
		t.Fatalf("port_forward entry swap missing DeployID: %+v", pfAfter.Segments[0])
	}
	pfDiagRes := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		pfDiagRes <- commerceTestRequest(h2.mux, h2.user, http.MethodPost, "/api/user/routes/pf/diagnose", nil)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for {
		h2.app.relayDiagnostics.mu.Lock()
		n := len(h2.app.relayDiagnostics.jobs)
		h2.app.relayDiagnostics.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("port_forward diagnose did not enqueue probe")
		}
		time.Sleep(5 * time.Millisecond)
	}
	chPF := h2.sync(t, 2)
	if len(chPF.TargetProbes) != 1 || chPF.TargetProbes[0].RuleID != pfAfter.Segments[0].DeployID {
		t.Fatalf("port_forward diagnose used wrong RuleID: %+v", chPF.TargetProbes)
	}
	h2.requests[2].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chPF.TargetProbes[0].ID, RuleID: pfAfter.Segments[0].DeployID, Status: "success", LatencyMS: 9}}
	h2.sync(t, 2)
	h2.requests[2].TargetProbeResults = nil
	if wPF := <-pfDiagRes; wPF.Code != http.StatusOK || !strings.Contains(wPF.Body.String(), `"status":"success"`) {
		t.Fatalf("port_forward diagnose failed: %d %s", wPF.Code, wPF.Body.String())
	}
}

// A3: TLS rotation on a migrated segment (DeployID) must mint and verify the
// same ServerName as relayLayoutTopology; legacy wrong-SAN certs stay compatible,
// rogue SANs are rejected, and TLSExpiresAt updates after protocol/segment changes.
func TestRelayTLSRotationAndCompatWithDeployID(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, nil, []int{1})
	if err := h.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[Route](s, "routes", "route")
		r.Exit.Protocol = "tls"
		return SaveDoc(s, "routes", "route", r)
	}); err != nil {
		t.Fatal(err)
	}
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)

	// Replace exit online so exit 2 runs under DeployID with TLS.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	h.settle(t)
	migrated := h.rule(t, key)
	if migrated.Segments[1].DeployID == "" {
		t.Fatal("missing DeployID after exit swap")
	}

	// Rotate TLS via maintenance path.
	if err := h.app.Store.Update(func(s *State) error { s.Settings["maintenance"] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	var report RelayTLSMaintenanceReport
	if err := h.app.Store.View(func(s *State) error {
		var err error
		report, err = h.app.relayTLSMaintenanceReport(s, migrated.ID)
		return err
	}); err != nil {
		t.Fatalf("report failed: %v", err)
	}
	if _, err := h.app.rotateRelayTLS(RelayTLSMaintenanceRequest{
		RuleID:       migrated.ID,
		Fingerprint:  report.Fingerprint,
		Confirmation: "ROTATE_TLS_INTERRUPTS_RULE " + migrated.ID,
	}, time.Now().UnixMilli()); err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	h.settle(t)

	rotated := h.rule(t, key)
	pin := rotated.Segments[0].Runtime.TargetTLS[0]
	exitSeg := rotated.Segments[1]
	wantName := relayTLSServerName(exitSeg.AgentID, exitSeg.DeployID)
	if pin.ServerName != wantName {
		t.Fatalf("rotated TargetTLS ServerName=%q, want %q", pin.ServerName, wantName)
	}
	// Real TLS handshake + hostname verification against rotated certificate.
	verifyRealTLS := func(seg RelaySegment, clientPin relayruntime.TLSClient) {
		t.Helper()
		priv, err := h.app.Open(seg.SealedTLSKey)
		if err != nil {
			t.Fatal(err)
		}
		certPair, err := tls.X509KeyPair([]byte(seg.Runtime.TLSCertificate), priv)
		clear(priv)
		if err != nil {
			t.Fatalf("invalid rotated X509 keypair: %v", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(clientPin.CA)) {
			t.Fatal("failed to parse pinned CA")
		}
		block, _ := pem.Decode([]byte(seg.Runtime.TLSCertificate))
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := leaf.VerifyHostname(clientPin.ServerName); err != nil {
			t.Fatalf("leaf cert does not verify pinned ServerName %q: %v", clientPin.ServerName, err)
		}
		c1, c2 := net.Pipe()
		srvErr := make(chan error, 1)
		go func() {
			sc := tls.Server(c1, &tls.Config{Certificates: []tls.Certificate{certPair}})
			defer sc.Close()
			srvErr <- sc.Handshake()
		}()
		cc := tls.Client(c2, &tls.Config{RootCAs: pool, ServerName: clientPin.ServerName})
		defer cc.Close()
		if err := cc.Handshake(); err != nil {
			t.Fatalf("client TLS handshake failed: %v", err)
		}
		if err := <-srvErr; err != nil {
			t.Fatalf("server TLS handshake failed: %v", err)
		}
	}
	verifyRealTLS(exitSeg, pin)

	// Subsequent route/agent IP edit recomputes TargetTLS via relayLayoutTopology; handshake must still succeed!
	if err := h.app.Store.Update(func(s *State) error { s.Settings["maintenance"] = false; return nil }); err != nil {
		t.Fatal(err)
	}
	h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{h.stage(3)} })
	h.settle(t)
	edited := h.rule(t, key)
	verifyRealTLS(edited.Segments[2], edited.Segments[1].Runtime.TargetTLS[0])

	// Legacy wrong-SAN cert compatibility: cert signed with business rule.ID must stay usable on subsequent edits.
	legacyName := relayTLSServerName(edited.Segments[2].AgentID, edited.ID)
	legacyCert, legacyKey, err := relayruntime.NewTLSIdentity(legacyName, time.Now().Add(365*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	legacySealed, err := h.app.Seal([]byte(legacyKey))
	if err != nil {
		t.Fatal(err)
	}
	h.editRule(t, key, func(r *UserRule) {
		r.Segments[2].Runtime.TLSCertificate = legacyCert
		r.Segments[2].SealedTLSKey = legacySealed
	})
	h.confirmRoute(t, "route", func(p map[string]any) { p["hops"] = []RouteStage{} })
	h.settle(t)
	afterLegacy := h.rule(t, key)
	if afterLegacy.Segments[0].Runtime.TargetTLS[0].ServerName != legacyName {
		t.Fatalf("legacy cert not bound to legacy ServerName %q: got %q", legacyName, afterLegacy.Segments[0].Runtime.TargetTLS[0].ServerName)
	}
	verifyRealTLS(afterLegacy.Segments[1], afterLegacy.Segments[0].Runtime.TargetTLS[0])

	// Rogue SAN must be rejected by preview/save rather than trusted.
	rogueCert, rogueKey, err := relayruntime.NewTLSIdentity("rogue.invalid", time.Now().Add(365*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rogueSealed, err := h.app.Seal([]byte(rogueKey))
	if err != nil {
		t.Fatal(err)
	}
	h.editRule(t, key, func(r *UserRule) {
		r.Segments[1].Runtime.TLSCertificate = rogueCert
		r.Segments[1].SealedTLSKey = rogueSealed
	})
	previewRogue := h.previewRoute(t, "route", func(p map[string]any) {
		p["hops"] = []RouteStage{h.stage(3)}
	})
	if previewRogue.ImpactLevel != "blocked" || len(previewRogue.Blockers) == 0 {
		t.Fatalf("rogue TLS certificate SAN was not blocked in preview: %+v", previewRogue)
	}
	if w := h.putRoute(frontSourceAdmin, "route", func(p map[string]any) {
		p["hops"] = []RouteStage{h.stage(3)}
		p["confirmImpact"], p["previewFingerprint"] = true, previewRogue.PreviewFingerprint
	}); w.Code == http.StatusOK {
		t.Fatalf("rogue TLS certificate SAN save succeeded: %d %s", w.Code, w.Body.String())
	}

	// Diverged topology must be rejected cleanly by both report and rotateRelayTLS.
	h.editRule(t, key, func(r *UserRule) {
		r.Segments[1].Runtime.Protocol = "tcp"
	})
	if err := h.app.Store.Update(func(s *State) error { s.Settings["maintenance"] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Store.View(func(s *State) error {
		_, err := h.app.relayTLSMaintenanceReport(s, afterLegacy.ID)
		if err == nil {
			t.Error("expected relayTLSMaintenanceReport to reject diverged rule")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRelayTLSExpiresAtRecomputedOnProtocolAndSegmentChanges(t *testing.T) {
	h := newHopFixture(t, 4)
	h.tunnel(t, "route", 0, nil, []int{1})
	if err := h.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[Route](s, "routes", "route")
		r.Exit.Protocol = "tls"
		return SaveDoc(s, "routes", "route", r)
	}); err != nil {
		t.Fatal(err)
	}
	key := h.user.ID + ":route"
	h.create(t, "route")
	h.settle(t)
	if h.rule(t, key).TLSExpiresAt == 0 {
		t.Fatal("expected non-zero TLSExpiresAt on TLS rule")
	}

	// Simulate an older soon-to-expire cert, then replace exit with a new 365d TLS exit:
	// TLSExpiresAt must update to the new segment's expiry after cutover (not remain pinned to old expiry).
	soonExpiry := time.Now().Add(48 * time.Hour)
	soonCert, _, err := relayruntime.NewTLSIdentity(relayTLSServerName(h.agents[1].ID, h.rule(t, key).ID), soonExpiry)
	if err != nil {
		t.Fatal(err)
	}
	h.editRule(t, key, func(r *UserRule) {
		r.Segments[1].Runtime.TLSCertificate = soonCert
		r.TLSExpiresAt = soonExpiry.UnixMilli()
	})
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	// Before cutover finishes, TLSExpiresAt stays at soonExpiry.
	if got := h.rule(t, key).TLSExpiresAt; got != soonExpiry.UnixMilli() {
		t.Fatalf("TLSExpiresAt changed before cutover: %d", got)
	}
	h.settle(t)
	// Assert exact NotAfter expiry after migration settles.
	migratedSeg2 := h.rule(t, key).Segments[1]
	seg2Expiry := relayTestCertExpiry(t, migratedSeg2.Runtime.TLSCertificate)
	if got := h.rule(t, key).TLSExpiresAt; got != seg2Expiry || got <= soonExpiry.Add(300*24*time.Hour).UnixMilli() {
		t.Fatalf("TLSExpiresAt=%d want exact seg2 NotAfter=%d", got, seg2Expiry)
	}

	// Superseded migration (TLS -> TLS) must keep active segment expiry intact.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(3)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if got := h.rule(t, key).TLSExpiresAt; got != seg2Expiry {
		t.Fatalf("TLSExpiresAt changed during TLS->TLS preparation: got=%d want=%d", got, seg2Expiry)
	}
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["exit"] = exit
		p["cancelPendingMigration"] = true
	})
	h.settle(t)
	if got := h.rule(t, key).TLSExpiresAt; got != seg2Expiry {
		t.Fatalf("TLSExpiresAt after superseded TLS migration = %d, want %d", got, seg2Expiry)
	}

	// Switching from TLS to TCP in-place must reset TLSExpiresAt to 0.
	h.confirmRoute(t, "route", func(p map[string]any) {
		p["exit"] = h.stage(2)
	})
	h.settle(t)
	if got := h.rule(t, key).TLSExpiresAt; got != 0 {
		t.Fatalf("TLSExpiresAt not cleared after switching to TCP: %d", got)
	}

	// A3 follow-up: pure TCP -> pending TLS migration -> admin cancel-migration
	// must never write pending cert expiry onto the active rule and must leave 0.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(3)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if r := h.rule(t, key); r.Migration == nil || r.TLSExpiresAt != 0 {
		t.Fatalf("pure TCP rule leaked TLSExpiresAt during pending TLS migration: migration=%v tlsExpiresAt=%d", r.Migration != nil, r.TLSExpiresAt)
	}
	if w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+h.rule(t, key).ID+"/cancel-migration", nil); w.Code != http.StatusOK {
		t.Fatalf("admin cancel-migration failed: %d %s", w.Code, w.Body.String())
	}
	if got := h.rule(t, key).TLSExpiresAt; got != 0 {
		t.Fatalf("TLSExpiresAt non-zero immediately after cancel-migration on pure TCP: %d", got)
	}
	h.settle(t)
	if r := h.rule(t, key); len(r.RetiringSegments) != 0 || r.TLSExpiresAt != 0 || r.Segments[1].AgentID != h.agents[2].ID || r.Segments[1].Runtime.Protocol != "tcp" {
		t.Fatalf("pure TCP rule invalid after cancel-migration settle: tlsExpiresAt=%d retiring=%d seg=%+v", r.TLSExpiresAt, len(r.RetiringSegments), r.Segments[1])
	}

	// Pure TCP -> pending TLS migration -> supersede back to TCP (cancelPendingMigration=true) must leave 0.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(3)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if got := h.rule(t, key).TLSExpiresAt; got != 0 {
		t.Fatalf("pure TCP rule leaked TLSExpiresAt before supersede: %d", got)
	}
	h.confirmRoute(t, "route", func(p map[string]any) {
		p["exit"] = h.stage(2)
		p["cancelPendingMigration"] = true
	})
	h.settle(t)
	if r := h.rule(t, key); r.TLSExpiresAt != 0 || r.Segments[1].AgentID != h.agents[2].ID || r.Segments[1].Runtime.Protocol != "tcp" {
		t.Fatalf("pure TCP rule non-zero TLSExpiresAt after supersede back to TCP: %+v", r)
	}

	// Mixed active TLS chain (hop + exit with T1 < T2): pending exit replacement, admin cancel,
	// and supersede must all keep/recompute exact earliest active cert NotAfter == T1.
	h.confirmRoute(t, "route", func(p map[string]any) {
		hop := h.stage(1)
		hop.Protocol = "tls"
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["hops"] = []RouteStage{hop}
		p["exit"] = exit
	})
	h.settle(t)
	rMixed := h.rule(t, key)
	t1 := time.Now().Add(400 * 24 * time.Hour).Truncate(time.Second)
	t2 := time.Now().Add(450 * 24 * time.Hour).Truncate(time.Second)
	cert1, _, err := relayruntime.NewTLSIdentity(relayTLSServerName(rMixed.Segments[1].AgentID, rMixed.Segments[1].effectiveRuleID(rMixed.ID)), t1)
	if err != nil {
		t.Fatal(err)
	}
	cert2, _, err := relayruntime.NewTLSIdentity(relayTLSServerName(rMixed.Segments[2].AgentID, rMixed.Segments[2].effectiveRuleID(rMixed.ID)), t2)
	if err != nil {
		t.Fatal(err)
	}
	h.editRule(t, key, func(r *UserRule) {
		r.Segments[1].Runtime.TLSCertificate = cert1
		r.Segments[2].Runtime.TLSCertificate = cert2
		r.TLSExpiresAt = relayRecomputeTLSExpiresAt(r.Segments)
	})
	wantT1 := t1.UnixMilli()
	if got := h.rule(t, key).TLSExpiresAt; got != wantT1 {
		t.Fatalf("setup mixed TLS chain got TLSExpiresAt=%d want=%d", got, wantT1)
	}
	// Pending exit 3 mints ~365d (< 400d), so prep must NOT lower TLSExpiresAt to ~365d.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(3)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if got := h.rule(t, key).TLSExpiresAt; got != wantT1 {
		t.Fatalf("mixed TLS chain TLSExpiresAt overwritten during pending prep: got=%d want=%d", got, wantT1)
	}
	if w := commerceTestRequest(h.mux, frontSourceAdmin, http.MethodPost, "/api/admin/user-rules/"+h.rule(t, key).ID+"/cancel-migration", nil); w.Code != http.StatusOK {
		t.Fatalf("mixed chain cancel-migration failed: %d %s", w.Code, w.Body.String())
	}
	h.settle(t)
	if got := h.rule(t, key).TLSExpiresAt; got != wantT1 {
		t.Fatalf("mixed TLS chain TLSExpiresAt after cancel-migration: got=%d want=%d", got, wantT1)
	}
	// Repeat with supersede back to active exit 2.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(3)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	if got := h.rule(t, key).TLSExpiresAt; got != wantT1 {
		t.Fatalf("mixed TLS chain overwritten before supersede: got=%d want=%d", got, wantT1)
	}
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["exit"] = exit
		p["cancelPendingMigration"] = true
	})
	h.settle(t)
	if got := h.rule(t, key).TLSExpiresAt; got != wantT1 {
		t.Fatalf("mixed TLS chain TLSExpiresAt after supersede: got=%d want=%d", got, wantT1)
	}

	// Switching back to TLS, then tunnel -> port_forward must also reset TLSExpiresAt to 0.
	h.confirmRoute(t, "route", func(p map[string]any) {
		exit := h.stage(2)
		exit.Protocol = "tls"
		p["exit"] = exit
	})
	h.settle(t)
	if h.rule(t, key).TLSExpiresAt == 0 {
		t.Fatal("expected non-zero TLSExpiresAt after switching back to TLS")
	}
	h.confirmRoute(t, "route", func(p map[string]any) {
		p["type"] = "port_forward"
		p["hops"] = []RouteStage{}
		p["exit"] = RouteStage{}
	})
	h.settle(t)
	if got := h.rule(t, key).TLSExpiresAt; got != 0 {
		t.Fatalf("TLSExpiresAt not cleared after tunnel -> port_forward: %d", got)
	}
}

func relayTestCertExpiry(t *testing.T, certPEM string) int64 {
	t.Helper()
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil {
		t.Fatal("missing certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert.NotAfter.UnixMilli()
}

func probeBusy(a *App, ruleID string) bool {
	a.relayProbe.mu.Lock()
	defer a.relayProbe.mu.Unlock()
	return a.relayProbe.busy[ruleID]
}

// A2 follow-up: late results from an old exit node after cutover must not
// pollute the new exit probe series, while still freeing job and busy slots.
func TestRelayProbeDropsLateOldExitResultsAfterCutover(t *testing.T) {
	h := newHopFixture(t, 5)
	for i := range h.requests {
		h.requests[i].Capabilities = append(h.requests[i].Capabilities, relayruntime.TargetProbeCapability)
		h.agents[i].Capabilities = append(h.agents[i].Capabilities, relayruntime.TargetProbeCapability)
	}
	t.Cleanup(func() { h.app.relayWorkCancel(); h.app.relayWorkWG.Wait() })
	h.tunnel(t, "route", 0, [][]int{{1}}, []int{2})
	key := h.user.ID + ":route"
	orig := h.create(t, "route")
	h.settle(t)

	// Record one pre-cutover probe sample under business rule.ID.
	start := time.Now()
	h.app.relayProbeTick(context.Background(), start)
	ch0 := h.sync(t, 2)
	if len(ch0.TargetProbes) != 1 || ch0.TargetProbes[0].RuleID != orig.ID {
		t.Fatalf("pre-cutover probe wrong RuleID: %+v", ch0.TargetProbes)
	}
	h.requests[2].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: ch0.TargetProbes[0].ID, RuleID: orig.ID, Status: "success", LatencyMS: 7}}
	h.sync(t, 2)
	h.requests[2].TargetProbeResults = nil
	deadline := time.Now().Add(2 * time.Second)
	for len(h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("pre-cutover probe sample not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	completeExitCutover := func(newIdx int) {
		for round := 0; round < 2; round++ {
			h.step(t, newIdx)
		}
		h.app.relayCheckMigrationExits(context.Background())
		out := h.sync(t, newIdx, h.acks(newIdx)...)
		if len(out.TargetProbes) != 1 {
			t.Fatalf("missing pre-cutover probe on exit %d: %+v", newIdx, out.TargetProbes)
		}
		h.requests[newIdx].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: out.TargetProbes[0].ID, RuleID: out.TargetProbes[0].RuleID, Status: "success", LatencyMS: 5}}
		h.step(t, newIdx)
		h.requests[newIdx].TargetProbeResults = nil
		h.awaitRule(t, key, func(r UserRule) bool {
			return r.Migration == nil || len(r.Migration.VerifiedExits) == 1
		})
		h.settle(t)
		if got := h.rule(t, key); got.Migration != nil {
			t.Fatalf("migration did not finish cutover to exit %d: %+v", newIdx, got.Migration)
		}
	}

	// Phase 1: start periodic probe on old exit 2, cut over to exit 3, then inject late "failed".
	t1 := start.Add(6 * time.Minute)
	h.tickAt(t, t1)
	chOldFail := h.sync(t, 2)
	if len(chOldFail.TargetProbes) != 1 {
		t.Fatalf("missing scheduled probe on old exit 2: %+v", chOldFail.TargetProbes)
	}
	oldFail := chOldFail.TargetProbes[0]

	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(3) })
	completeExitCutover(3)

	h.requests[2].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: oldFail.ID, RuleID: oldFail.RuleID, Status: "failed"}}
	h.sync(t, 2)
	h.requests[2].TargetProbeResults = nil
	deadline = time.Now().Add(2 * time.Second)
	for probeJobs(h.app) != 0 || probeBusy(h.app, orig.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("late failed probe did not release job/busy: jobs=%d busy=%v", probeJobs(h.app), probeBusy(h.app, orig.ID))
		}
		time.Sleep(5 * time.Millisecond)
	}
	series := h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())
	if len(series) != 1 || series[0][1] != 7 {
		t.Fatalf("late failed result from old exit polluted series: %v", series)
	}

	// Phase 2: start periodic probe on exit 3, cut over to exit 4, then inject late "success".
	t2 := t1.Add(6 * time.Minute)
	h.tickAt(t, t2)
	chOldSucc := h.sync(t, 3)
	if len(chOldSucc.TargetProbes) != 1 {
		t.Fatalf("missing scheduled probe on exit 3: %+v", chOldSucc.TargetProbes)
	}
	oldSucc := chOldSucc.TargetProbes[0]

	h.confirmRoute(t, "route", func(p map[string]any) { p["exit"] = h.stage(4) })
	completeExitCutover(4)

	h.requests[3].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: oldSucc.ID, RuleID: oldSucc.RuleID, Status: "success", LatencyMS: 99}}
	h.sync(t, 3)
	h.requests[3].TargetProbeResults = nil
	deadline = time.Now().Add(2 * time.Second)
	for probeJobs(h.app) != 0 || probeBusy(h.app, orig.ID) {
		if time.Now().After(deadline) {
			t.Fatalf("late success probe did not release job/busy: jobs=%d busy=%v", probeJobs(h.app), probeBusy(h.app, orig.ID))
		}
		time.Sleep(5 * time.Millisecond)
	}
	series = h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())
	if len(series) != 1 || series[0][1] != 7 {
		t.Fatalf("late success result from old exit polluted series: %v", series)
	}

	// Next periodic probe runs on active exit 4 and appends into the same business rule series.
	migrated := h.rule(t, key)
	var exit4DeployID string
	for _, seg := range migrated.Segments {
		if seg.AgentID == h.agents[4].ID {
			exit4DeployID = seg.effectiveRuleID(orig.ID)
		}
	}
	if exit4DeployID == "" {
		t.Fatalf("missing exit 4 segment: %+v", migrated.Segments)
	}
	t3 := t2.Add(6 * time.Minute)
	h.tickAt(t, t3)
	chNew := h.sync(t, 4)
	if len(chNew.TargetProbes) != 1 || chNew.TargetProbes[0].RuleID != exit4DeployID {
		t.Fatalf("expected active probe on exit 4 DeployID %s, got %+v", exit4DeployID, chNew.TargetProbes)
	}
	h.requests[4].TargetProbeResults = []relayruntime.TargetProbeResult{{ID: chNew.TargetProbes[0].ID, RuleID: exit4DeployID, Status: "success", LatencyMS: 13}}
	h.sync(t, 4)
	h.requests[4].TargetProbeResults = nil
	deadline = time.Now().Add(2 * time.Second)
	for len(h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("new exit probe not recorded: %v", h.app.relayProbe.series(orig.ID, time.Now().UnixMilli()))
		}
		time.Sleep(5 * time.Millisecond)
	}
	series = h.app.relayProbe.series(orig.ID, time.Now().UnixMilli())
	if series[0][1] != 7 || series[1][1] != 13 {
		t.Fatalf("unexpected final probe series: %v", series)
	}
}
