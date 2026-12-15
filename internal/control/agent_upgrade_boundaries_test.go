package control

import (
	"fmt"
	"testing"
	"time"
)

func TestBatchResumeChecksPolicyAndRetriesFailedTail(t *testing.T) {
	for _, mode := range []string{"off", "maintenance", "version", "parallel", "retry"} {
		t.Run(mode, func(t *testing.T) {
			a, _, mux, admin, id, _, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
			b := AgentUpgradeBatch{ID: "batch-test", Role: "executor", TargetVersion: "v2.20.1", Status: "paused", FailedAgentID: id, CurrentAgentID: id}
			if e := a.Store.Update(func(s *State) error {
				s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: mode != "off"}
				s.Settings["maintenance"] = mode == "maintenance"
				if mode == "version" {
					b.TargetVersion = "v2.21.0"
				}
				if mode == "parallel" {
					other := b
					other.ID = "other"
					other.Status = "running"
					if e := SaveDoc(s, agentUpgradeBatchCollection, other.ID, other); e != nil {
						return e
					}
				}
				if e := SaveDoc(s, agentUpgradeCollection, agentUpgradeKey(b.Role, id), AgentUpgradeRecord{AgentID: id, Role: b.Role, State: "failed", BatchID: b.ID}); e != nil {
					return e
				}
				return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
			}); e != nil {
				t.Fatal(e)
			}
			w := authedJSON(t, mux, a, admin, "POST", "/api/admin/agent-upgrades/batches/"+b.ID+"/resume", "{}")
			if (w.Code == 200) != (mode == "retry") {
				t.Fatalf("%s response %d", mode, w.Code)
			}
			if e := a.Store.View(func(s *State) error {
				out, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, b.ID)
				u, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey(b.Role, id))
				if out.Status == "completed" || mode == "retry" && (out.Status != "running" || u.State != "queued" || u.RequestID == "") {
					t.Fatal(out.Status, u.State)
				}
				return nil
			}); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestBatchAutoAdvanceAndRemovalGuards(t *testing.T) {
	a, _, _, _, id, _, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
	now := time.Now().UnixMilli()
	if err := a.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true}
		b := AgentUpgradeBatch{ID: "one", CurrentAgentID: "done", Role: "executor", Queue: []string{id}, Status: "running", TargetVersion: "v2.20.1"}
		if e := SaveDoc(s, agentUpgradeBatchCollection, b.ID, b); e != nil {
			return e
		}
		if !upgradePreventsRemoval(s, b.Role, id, now) {
			t.Fatal("queued batch member may be deleted")
		}
		result := AgentUpgradeRecord{Role: b.Role, AgentID: "done", BatchID: b.ID, State: "succeeded"}
		for i := 0; i < 2; i++ {
			if e := a.advanceAgentUpgradeBatchForAppLocked(s, result, now); e != nil {
				return e
			}
		}
		got, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, b.ID)
		if got.Status != "paused" || len(got.Queue) != 1 || len(got.Completed) != 1 || got.Queue[0] != id {
			t.Fatal(got)
		}
		if _, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey(b.Role, id)); ok {
			t.Fatal("batch disabled but task issued")
		}
		if e := SaveDoc(s, agentUpgradeCollection, agentUpgradeKey("relay", "busy"), AgentUpgradeRecord{Role: "relay", AgentID: "busy", State: "timeout_unknown"}); e != nil {
			return e
		}
		if !upgradePreventsRemoval(s, "relay", "busy", now) {
			t.Fatal("unresolved relay may retire")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func TestUpgradeRestoreIsolation(t *testing.T) {
	s := newState()
	s.Settings["maintenance"] = true
	for _, state := range []string{"queued", "draining", "installing", "downloading", "timeout_unknown"} {
		if err := SaveDoc(s, agentUpgradeCollection, agentUpgradeKey("executor", state), AgentUpgradeRecord{AgentID: state, Role: "executor", State: state, RequestID: "request-" + state}); err != nil {
			t.Fatal(err)
		}
	}
	if err := SaveDoc(s, agentUpgradeBatchCollection, "b", AgentUpgradeBatch{ID: "b", Role: "executor", Status: "running", Queue: []string{"other"}}); err != nil {
		t.Fatal(err)
	}
	if validateRestoreIdle(s) == nil {
		t.Fatal("upgrade allowed restore")
	}
	if err := isolateRestoredState(s, true); err != nil {
		t.Fatal(err)
	}
	for _, rec := range ListDocs[AgentUpgradeRecord](s, agentUpgradeCollection) {
		r, err := (&App{}).processAgentUpgradeSyncLocked(s, rec.Role, rec.AgentID, AgentUpgradeSyncRequest{RequestID: rec.RequestID, ClaimInstall: true}, 0, time.Now().UnixMilli())
		if err != nil || r.Command != nil || r.InstallApproved || rec.State != "cancelled" && rec.State != "timeout_unknown" {
			t.Fatal(rec.State, err)
		}
	}
	b, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, "b")
	if b.Status != "cancelled" {
		t.Fatal("batch resumed")
	}
}

func TestPausedBatchOwnsRoleAndManualRepair(t *testing.T) {
	a, _, mux, admin, id, _, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
	b := AgentUpgradeBatch{ID: "previous", Role: "executor", TargetVersion: "v2.20.1", Status: "paused", FailedAgentID: id, CurrentAgentID: id}
	set := func(state, version string) {
		if e := a.Store.Update(func(s *State) error {
			s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: true}
			rec, _ := LoadDoc[ExecutorRecord](s, "executors", id)
			rec.Version = version
			if e := SaveDoc(s, "executors", id, rec); e != nil {
				return e
			}
			if e := SaveDoc(s, agentUpgradeCollection, agentUpgradeKey(b.Role, id), AgentUpgradeRecord{AgentID: id, Role: b.Role, State: state, BatchID: b.ID}); e != nil {
				return e
			}
			return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
		}); e != nil {
			t.Fatal(e)
		}
	}
	set("failed", "v2.20.0")
	if w := authedJSON(t, mux, a, admin, "POST", "/api/admin/agent-upgrades/batch", fmt.Sprintf(`{"role":"executor","agentIds":[%q]}`, id)); w.Code != 409 {
		t.Fatalf("started competing batch: %d", w.Code)
	}
	resume := func(confirm string, want int) {
		t.Helper()
		w := authedJSON(t, mux, a, admin, "POST", "/api/admin/agent-upgrades/batches/previous/resume", fmt.Sprintf(`{"confirmCompletedAgentId":%q}`, confirm))
		if w.Code != want {
			t.Fatalf("resume %d %s", w.Code, w.Body)
		}
	}
	resume(id, 409)
	set("timeout_unknown", "v2.20.1")
	resume(id, 409)
	set("failed", "v2.20.1")
	resume("", 409)
	resume("unrelated", 409)
	if err := a.Store.Update(func(s *State) error {
		other := b
		other.ID = "other"
		return SaveDoc(s, agentUpgradeBatchCollection, other.ID, other)
	}); err != nil {
		t.Fatal(err)
	}
	resume(id, 409)
	_ = a.Store.View(func(s *State) error {
		if len(a.agentUpgradeListMetaLocked(s, b.Role)["activeBatches"].([]AgentUpgradeBatch)) != 2 {
			t.Fatal("hidden batch")
		}
		return nil
	})
	if w := authedJSON(t, mux, a, admin, "POST", "/api/admin/agent-upgrades/batches/other/cancel", "{}"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	resume(id, 200)
	resume(id, 409)
	_ = a.Store.View(func(s *State) error {
		out, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, b.ID)
		rec, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey(b.Role, id))
		if out.Status != "completed" || len(out.Completed) != 1 || out.Completed[0] != id || out.FailedAgentID != "" || rec.State != "failed" || upgradePreventsRemoval(s, b.Role, id, time.Now().UnixMilli()) {
			t.Fatal(out, rec.State)
		}
		return nil
	})
}
