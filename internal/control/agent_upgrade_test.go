package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

func setupAgentUpgradeTest(t *testing.T, panelVersion string) (*App, *TaskService, *http.ServeMux, *User, string, string, string, string) {
	t.Helper()
	app, err := New(Config{
		Version:       panelVersion,
		DataDir:       t.TempDir(),
		PublicURL:     "https://panel.example.test",
		AdminEmail:    "10000001@qq.com",
		AdminPassword: "TestPassword!#99",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	mux := http.NewServeMux()
	app.RegisterIdentity(mux)
	app.RegisterCommerce(mux)
	app.RegisterRelay(mux)
	tasks := NewTaskService(app)
	tasks.Register(mux)
	app.RegisterAgentUpgrades(mux, tasks)

	var admin *User
	execToken := "exec_tok_0123456789abcdef0123456789abcdef"
	relayToken := "relay_tok_0123456789abcdef0123456789abcd"
	execID := "exec-upg-1"
	relayID := "relay-upg-00000001"
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		for _, u := range s.Users {
			if u.Role == "admin" {
				admin = u
			}
		}
		if err := SaveDoc(s, "executors", execID, ExecutorRecord{
			ID:           execID,
			Name:         "执行机 1",
			Status:       "active",
			TokenHash:    tokenHash(execToken),
			CreatedAt:    now,
			LastSeenAt:   now,
			Version:      "v2.20.0",
			Capabilities: []string{executor.FreeRelayGuardCapability, executor.AgentUpgradeCapability},
			Slots:        2,
		}); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_agents", relayID, RelayAgent{
			ID:                relayID,
			Name:              "中转节点 1",
			Address:           "198.51.100.10",
			Capability:        "relay",
			Enabled:           true,
			TokenHash:         commerceHash(relayToken),
			LastSeen:          now,
			Version:           "v2.20.0",
			ProtocolVersion:   relayruntime.ProtocolV2,
			OfflinePolicy:     relayruntime.KeepLast,
			KeepLastConfirmed: true,
			Capabilities:      append(append([]string(nil), relayruntime.V2Capabilities...), relayruntime.AgentUpgradeCapability),
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app, tasks, mux, admin, execID, execToken, relayID, relayToken
}

func authedJSON(t *testing.T, mux *http.ServeMux, app *App, user *User, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	token := "tok-" + user.ID + "-" + ID()
	if err := app.Store.Update(func(s *State) error {
		s.Sessions[tokenHash(token)] = &Session{UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "msboost_session", Value: token})
	rec := httptest.NewRecorder()
	app.Authenticate(mux).ServeHTTP(rec, req)
	return rec
}

func TestAgentUpgradeGateAtomicCancelTimeoutUnknownAndBackupPreflight(t *testing.T) {
	app, _, mux, admin, execID, execToken, relayID, relayToken := setupAgentUpgradeTest(t, "v2.20.1")

	// 1. Default disabled: starting upgrade fails with 403.
	if rec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/executors/"+execID+"/upgrade", `{}`); rec.Code != 403 {
		t.Fatalf("expected 403 when agentUpgrade disabled, got %d %s", rec.Code, rec.Body.String())
	}

	// Enable single-agent upgrades in settings.
	if err := app.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: false}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Relay upgrade requires acknowledgeRestart: true.
	if rec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/relay-agents/"+relayID+"/upgrade", `{"acknowledgeRestart":false}`); rec.Code != 400 {
		t.Fatalf("expected 400 without acknowledgeRestart, got %d", rec.Code)
	}

	// 3. Start executor upgrade -> queued, /api/executor/next returns 204, backupPausePreflight blocks!
	rec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/executors/"+execID+"/upgrade", `{}`)
	if rec.Code != 200 {
		t.Fatalf("start executor upgrade failed: %d %s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)
	reqID := startResp.Upgrade.RequestID
	if startResp.Upgrade.State != "queued" || reqID == "" {
		t.Fatalf("unexpected start resp: %+v", startResp)
	}

	nextReq := httptest.NewRequest(http.MethodGet, "/api/executor/next", nil)
	nextReq.Header.Set("Authorization", "Bearer "+execToken)
	nextRec := httptest.NewRecorder()
	mux.ServeHTTP(nextRec, nextReq)
	if nextRec.Code != 204 || nextRec.Header().Get(agentUpgradeHeader) != "1" {
		t.Fatalf("expected 204 + upgrade header while queued, got %d hdr=%q", nextRec.Code, nextRec.Header().Get(agentUpgradeHeader))
	}

	_ = app.Store.View(func(s *State) error {
		rep := backupPausePreflight(s, time.Now().UnixMilli())
		found := false
		for _, b := range rep.Blockers {
			if b.Code == "agent_upgrade_in_progress" {
				found = true
			}
		}
		if !found {
			t.Fatalf("backupPausePreflight did not block during queued upgrade: %+v", rep.Blockers)
		}
		return nil
	})

	// 4. Atomic mutual exclusion: claimInstall succeeds -> subsequent cancel MUST fail with 409.
	claimBody, _ := json.Marshal(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0", RequestID: reqID, ClaimInstall: true})
	syncReq := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(claimBody))
	syncReq.Header.Set("Content-Type", "application/json")
	syncReq.Header.Set("Authorization", "Bearer "+execToken)
	syncReq.Header.Set(executor.AgentUpgradeHeader, "1")
	syncRec := httptest.NewRecorder()
	mux.ServeHTTP(syncRec, syncReq)
	if syncRec.Code != 200 {
		t.Fatalf("claimInstall status=%d body=%s", syncRec.Code, syncRec.Body.String())
	}
	var claimResp AgentUpgradeSyncResponse
	_ = json.Unmarshal(syncRec.Body.Bytes(), &claimResp)
	if !claimResp.InstallApproved || claimResp.State != "installing" {
		t.Fatalf("expected installApproved=true, got %+v", claimResp)
	}
	if cancelRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/executor/"+execID+"/cancel", `{}`); cancelRec.Code != 409 {
		t.Fatalf("expected 409 cancelling after claimInstall, got %d %s", cancelRec.Code, cancelRec.Body.String())
	}

	// 5. Timeout (>10m in installing) transitions to timeout_unknown, which MUST
	// KEEP blocking /next (204), duplicate upgrades (409), and backupPausePreflight!
	if err := app.Store.Update(func(s *State) error {
		u, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID))
		u.InstallingAt = time.Now().Add(-15 * time.Minute).UnixMilli()
		return SaveDoc(s, agentUpgradeCollection, agentUpgradeKey("executor", execID), u)
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate upgrade rejected while timeout_unknown.
	if dupRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/executors/"+execID+"/upgrade", `{}`); dupRec.Code != 409 {
		t.Fatalf("expected 409 for duplicate upgrade while timeout_unknown, got %d", dupRec.Code)
	}
	// /next still returns 204 while timeout_unknown.
	nextRec2 := httptest.NewRecorder()
	mux.ServeHTTP(nextRec2, nextReq)
	if nextRec2.Code != 204 {
		t.Fatalf("expected 204 during timeout_unknown, got %d", nextRec2.Code)
	}
	// backupPausePreflight still blocks during timeout_unknown.
	_ = app.Store.View(func(s *State) error {
		rep := backupPausePreflight(s, time.Now().UnixMilli())
		found := false
		for _, b := range rep.Blockers {
			if b.Code == "agent_upgrade_in_progress" {
				found = true
			}
		}
		if !found {
			t.Fatalf("backupPausePreflight did not block during timeout_unknown: %+v", rep.Blockers)
		}
		return nil
	})

	// Admin resolves timeout_unknown explicitly -> unblocks backupPausePreflight!
	resolveRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/executor/"+execID+"/resolve", `{"confirm":"RESOLVE_AGENT_UPGRADE_UNKNOWN","note":"SSH confirmed rolled back"}`)
	if resolveRec.Code != 200 {
		t.Fatalf("resolve failed: %d %s", resolveRec.Code, resolveRec.Body.String())
	}
	_ = app.Store.View(func(s *State) error {
		rep := backupPausePreflight(s, time.Now().UnixMilli())
		for _, b := range rep.Blockers {
			if b.Code == "agent_upgrade_in_progress" {
				t.Fatalf("backupPausePreflight stayed blocked after resolve: %+v", rep.Blockers)
			}
		}
		return nil
	})

	// 6. Reverse atomic race on relay: cancel FIRST -> relay claimInstall MUST get installApproved=false!
	rStart := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/relay-agents/"+relayID+"/upgrade", `{"acknowledgeRestart":true}`)
	if rStart.Code != 200 {
		t.Fatalf("start relay upgrade failed: %d %s", rStart.Code, rStart.Body.String())
	}
	var rResp struct {
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(rStart.Body.Bytes(), &rResp)
	if cancelRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/relay/"+relayID+"/cancel", `{}`); cancelRec.Code != 200 {
		t.Fatalf("cancel queued relay upgrade failed: %d %s", cancelRec.Code, cancelRec.Body.String())
	}
	rClaimBody, _ := json.Marshal(AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.0", RequestID: rResp.Upgrade.RequestID, ClaimInstall: true})
	rSyncReq := httptest.NewRequest(http.MethodPost, "/api/relay-agent/v2/upgrade-sync", bytes.NewReader(rClaimBody))
	rSyncReq.Header.Set("Content-Type", "application/json")
	rSyncReq.Header.Set("Authorization", "Bearer "+relayToken)
	rSyncRec := httptest.NewRecorder()
	mux.ServeHTTP(rSyncRec, rSyncReq)
	if rSyncRec.Code != 200 {
		t.Fatalf("relay upgrade-sync failed: %d %s", rSyncRec.Code, rSyncRec.Body.String())
	}
	var rClaimResp AgentUpgradeSyncResponse
	_ = json.Unmarshal(rSyncRec.Body.Bytes(), &rClaimResp)
	if rClaimResp.InstallApproved || rClaimResp.State != "cancelled" {
		t.Fatalf("expected cancelled/unapproved after admin cancel, got %+v", rClaimResp)
	}
}

func TestSequentialBatchUpgradeAdvancesAndPausesOnFailure(t *testing.T) {
	app, _, mux, admin, execID1, execToken1, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
	execID2 := "exec-upg-2"
	execToken2 := "exec_tok_2_0123456789abcdef0123456789abc"
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: true}
		return SaveDoc(s, "executors", execID2, ExecutorRecord{
			ID:           execID2,
			Name:         "执行机 2",
			Status:       "active",
			TokenHash:    tokenHash(execToken2),
			CreatedAt:    now,
			LastSeenAt:   now,
			Version:      "v2.20.0",
			Capabilities: []string{executor.FreeRelayGuardCapability, executor.AgentUpgradeCapability},
			Slots:        2,
		})
	}); err != nil {
		t.Fatal(err)
	}

	batchRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/batch", `{"role":"executor","agentIds":["`+execID1+`","`+execID2+`"]}`)
	if batchRec.Code != 200 {
		t.Fatalf("start batch failed: %d %s", batchRec.Code, batchRec.Body.String())
	}
	var bResp struct {
		Batch   AgentUpgradeBatch  `json:"batch"`
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(batchRec.Body.Bytes(), &bResp)
	if bResp.Batch.CurrentAgentID != execID1 || len(bResp.Batch.Queue) != 1 || bResp.Batch.Queue[0] != execID2 {
		t.Fatalf("unexpected batch state: %+v", bResp.Batch)
	}

	// Complete exec1 -> batch automatically starts exec2!
	sync1Body, _ := json.Marshal(AgentUpgradeSyncRequest{
		RunningVersion: "v2.20.1",
		LocalStatus: &agentupdater.Status{
			RequestID:     bResp.Upgrade.RequestID,
			Role:          "executor",
			TargetVersion: "v2.20.1",
			State:         agentupdater.StateInstalled,
		},
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(sync1Body))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Authorization", "Bearer "+execToken1)
	req1.Header.Set(executor.AgentUpgradeHeader, "1")
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("exec1 complete sync failed: %d %s", rec1.Code, rec1.Body.String())
	}

	// Verify exec2 now has a queued upgrade in the batch.
	var exec2ReqID string
	_ = app.Store.View(func(s *State) error {
		u2, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID2))
		if !ok || u2.State != "queued" || u2.BatchID != bResp.Batch.ID {
			t.Fatalf("expected exec2 queued by batch, got ok=%v %+v", ok, u2)
		}
		exec2ReqID = u2.RequestID
		return nil
	})

	// Simulate exec2 failure -> batch automatically pauses!
	sync2Body, _ := json.Marshal(AgentUpgradeSyncRequest{
		RunningVersion: "v2.20.0",
		LocalStatus: &agentupdater.Status{
			RequestID:     exec2ReqID,
			Role:          "executor",
			TargetVersion: "v2.20.1",
			State:         agentupdater.StateFailed,
			RolledBack:    true,
			ErrorCode:     "install_failed",
			Message:       "验收失败已回滚",
		},
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(sync2Body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+execToken2)
	req2.Header.Set(executor.AgentUpgradeHeader, "1")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("exec2 fail sync failed: %d %s", rec2.Code, rec2.Body.String())
	}
	_ = app.Store.View(func(s *State) error {
		b, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, bResp.Batch.ID)
		if b.Status != "paused" || b.FailedAgentID != execID2 {
			t.Fatalf("expected paused batch on failure, got %+v", b)
		}
		return nil
	})
}

func TestControlDoesNotDeclareSuccessBeforeUpdaterInstalledAndAcceptsRollbackFailure(t *testing.T) {
	app, _, mux, admin, execID1, execToken1, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
	execID2 := "exec-upg-2"
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: true}
		return SaveDoc(s, "executors", execID2, ExecutorRecord{
			ID:           execID2,
			Name:         "执行机 2",
			Status:       "active",
			TokenHash:    tokenHash("exec_tok_2_0123456789abcdef0123456789abc"),
			CreatedAt:    now,
			LastSeenAt:   now,
			Version:      "v2.20.0",
			Capabilities: []string{executor.FreeRelayGuardCapability, executor.AgentUpgradeCapability},
			Slots:        2,
		})
	}); err != nil {
		t.Fatal(err)
	}

	batchRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/batch", `{"role":"executor","agentIds":["`+execID1+`","`+execID2+`"]}`)
	if batchRec.Code != 200 {
		t.Fatalf("start batch failed: %d %s", batchRec.Code, batchRec.Body.String())
	}
	var bResp struct {
		Batch   AgentUpgradeBatch  `json:"batch"`
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(batchRec.Body.Bytes(), &bResp)
	reqID := bResp.Upgrade.RequestID

	sendSync := func(payload AgentUpgradeSyncRequest) AgentUpgradeSyncResponse {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+execToken1)
		req.Header.Set(executor.AgentUpgradeHeader, "1")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("upgrade-sync failed: %d %s", rec.Code, rec.Body.String())
		}
		var out AgentUpgradeSyncResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// Claim install -> installing.
	if out := sendSync(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0", RequestID: reqID, ClaimInstall: true}); !out.InstallApproved {
		t.Fatalf("expected installApproved, got %+v", out)
	}

	// New binary starts up and syncs while installer is still running health
	// verification (LocalStatus is still StateInstalling, or nil): control plane
	// MUST NOT declare success or advance batch yet!
	outEarly := sendSync(AgentUpgradeSyncRequest{
		RunningVersion: "v2.20.1",
		LocalStatus: &agentupdater.Status{
			RequestID:     reqID,
			Role:          "executor",
			TargetVersion: "v2.20.1",
			State:         agentupdater.StateInstalling,
		},
	})
	if outEarly.State != "installing" {
		t.Fatalf("control declared premature state %q before StateInstalled", outEarly.State)
	}
	_ = app.Store.View(func(s *State) error {
		if _, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID2)); ok {
			t.Fatal("batch advanced to exec2 before exec1 updater reported StateInstalled")
		}
		return nil
	})

	// Health verification fails and installer rolls back to v2.20.0: control plane
	// MUST record failed + rolledBack and pause batch!
	outRollback := sendSync(AgentUpgradeSyncRequest{
		RunningVersion: "v2.20.0",
		LocalStatus: &agentupdater.Status{
			RequestID:     reqID,
			Role:          "executor",
			TargetVersion: "v2.20.1",
			State:         agentupdater.StateFailed,
			RolledBack:    true,
			ErrorCode:     "install_failed",
			Message:       "健康验收失败已回滚",
		},
	})
	if outRollback.State != "failed" {
		t.Fatalf("expected failed after rollback, got %+v", outRollback)
	}
	_ = app.Store.View(func(s *State) error {
		u1, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID1))
		if u1.State != "failed" || !u1.RolledBack {
			t.Fatalf("expected failed+rolledBack record, got %+v", u1)
		}
		b, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, bResp.Batch.ID)
		if b.Status != "paused" || b.FailedAgentID != execID1 {
			t.Fatalf("expected batch paused on rolled-back exec1, got %+v", b)
		}
		return nil
	})
}

func TestBatchPausesOnTimeoutUnknownDuringSyncAndResolveUpdatesBatch(t *testing.T) {
	app, _, mux, admin, execID1, execToken1, _, _ := setupAgentUpgradeTest(t, "v2.20.1")
	execID2 := "exec-upg-2"
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true, BatchEnabled: true}
		return SaveDoc(s, "executors", execID2, ExecutorRecord{
			ID:           execID2,
			Name:         "执行机 2",
			Status:       "active",
			TokenHash:    tokenHash("exec_tok_2_0123456789abcdef0123456789abc"),
			CreatedAt:    now,
			LastSeenAt:   now,
			Version:      "v2.20.0",
			Capabilities: []string{executor.FreeRelayGuardCapability, executor.AgentUpgradeCapability},
			Slots:        2,
		})
	}); err != nil {
		t.Fatal(err)
	}

	batchRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/batch", `{"role":"executor","agentIds":["`+execID1+`","`+execID2+`"]}`)
	var bResp struct {
		Batch   AgentUpgradeBatch  `json:"batch"`
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(batchRec.Body.Bytes(), &bResp)

	// Force exec1 into expired installing state (15m ago) without sweep running first.
	if err := app.Store.Update(func(s *State) error {
		u, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID1))
		u.State = "installing"
		u.InstallingAt = time.Now().Add(-15 * time.Minute).UnixMilli()
		return SaveDoc(s, agentUpgradeCollection, agentUpgradeKey("executor", execID1), u)
	}); err != nil {
		t.Fatal(err)
	}

	// Node sync detects timeout_unknown -> MUST immediately pause batch!
	syncBody, _ := json.Marshal(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0", RequestID: bResp.Upgrade.RequestID})
	req := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(syncBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+execToken1)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("sync failed: %d %s", rec.Code, rec.Body.String())
	}
	_ = app.Store.View(func(s *State) error {
		b, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, bResp.Batch.ID)
		if b.Status != "paused" || b.FailedAgentID != execID1 {
			t.Fatalf("batch stayed %q instead of pausing on sync timeout_unknown: %+v", b.Status, b)
		}
		return nil
	})

	// Simulate exec1 actually running v2.20.1 when admin resolves -> batch records completion and can resume cleanly.
	_ = app.Store.Update(func(s *State) error {
		ex, _ := LoadDoc[ExecutorRecord](s, "executors", execID1)
		ex.Version = "v2.20.1"
		return SaveDoc(s, "executors", execID1, ex)
	})
	resRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/executor/"+execID1+"/resolve", `{"confirm":"RESOLVE_AGENT_UPGRADE_UNKNOWN"}`)
	if resRec.Code != 200 {
		t.Fatalf("resolve failed: %d %s", resRec.Code, resRec.Body.String())
	}
	_ = app.Store.View(func(s *State) error {
		b, _ := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, bResp.Batch.ID)
		if b.Status != "paused" || len(b.Completed) != 1 || b.Completed[0] != execID1 || b.FailedAgentID != "" {
			t.Fatalf("batch not updated cleanly on resolve: %+v", b)
		}
		return nil
	})
	resumeRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/agent-upgrades/batches/"+bResp.Batch.ID+"/resume", `{}`)
	if resumeRec.Code != 200 {
		t.Fatalf("resume failed after resolve: %d %s", resumeRec.Code, resumeRec.Body.String())
	}
}

func TestExecutorClaimInstallBlockedWhileServerHasClaimedEnvelopeAndIdleFastPath(t *testing.T) {
	app, tasks, mux, admin, execID, execToken, relayID, relayToken := setupAgentUpgradeTest(t, "v2.20.1")

	// 1. Idle fast path: executor upgrade-sync does NOT rewrite LastSeenAt and
	// heartbeat does NOT emit X-MSBOOST-Agent-Upgrade-Pending when idle.
	var initialSeen int64
	_ = app.Store.Update(func(s *State) error {
		s.Settings["agentUpgrade"] = AgentUpgradeSettings{Enabled: true}
		ex, _ := LoadDoc[ExecutorRecord](s, "executors", execID)
		ex.LastSeenAt = time.Now().Add(-30 * time.Second).UnixMilli()
		initialSeen = ex.LastSeenAt
		return SaveDoc(s, "executors", execID, ex)
	})
	idleBody, _ := json.Marshal(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0"})
	idleReq := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(idleBody))
	idleReq.Header.Set("Content-Type", "application/json")
	idleReq.Header.Set("Authorization", "Bearer "+execToken)
	idleRec := httptest.NewRecorder()
	mux.ServeHTTP(idleRec, idleReq)
	if idleRec.Code != 200 || idleRec.Header().Get(agentUpgradePendingHeader) != "" {
		t.Fatalf("unexpected idle sync resp: code=%d pending=%q", idleRec.Code, idleRec.Header().Get(agentUpgradePendingHeader))
	}
	_ = app.Store.View(func(s *State) error {
		ex, _ := LoadDoc[ExecutorRecord](s, "executors", execID)
		if ex.LastSeenAt != initialSeen {
			t.Fatalf("idle upgrade-sync mutated LastSeenAt (%d -> %d)", initialSeen, ex.LastSeenAt)
		}
		return nil
	})

	// 2. Start upgrade -> heartbeat signals X-MSBOOST-Agent-Upgrade-Pending: 1.
	startRec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/executors/"+execID+"/upgrade", `{}`)
	var startResp struct {
		Upgrade AgentUpgradeRecord `json:"upgrade"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startResp)

	hbReq := httptest.NewRequest(http.MethodPost, "/api/executor/heartbeat", nil)
	hbReq.Header.Set("Authorization", "Bearer "+execToken)
	hbReq.Header.Set(executor.AgentUpgradeHeader, "1")
	hbRec := httptest.NewRecorder()
	mux.ServeHTTP(hbRec, hbReq)
	if hbRec.Code != 200 || hbRec.Header().Get(agentUpgradePendingHeader) != "1" {
		t.Fatalf("expected heartbeat pending header=1, got code=%d hdr=%q", hbRec.Code, hbRec.Header().Get(agentUpgradePendingHeader))
	}

	// 2b. Draining steady-state sync with unchanged activeTasks skips DB write!
	drainBody, _ := json.Marshal(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0", RequestID: startResp.Upgrade.RequestID, DrainState: "draining", ActiveTasks: 1})
	drainReq1 := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(drainBody))
	drainReq1.Header.Set("Content-Type", "application/json")
	drainReq1.Header.Set("Authorization", "Bearer "+execToken)
	drainRec1 := httptest.NewRecorder()
	mux.ServeHTTP(drainRec1, drainReq1)
	if drainRec1.Code != 200 {
		t.Fatalf("drain sync 1 failed: %d", drainRec1.Code)
	}
	var drainUpdatedAt int64
	_ = app.Store.Update(func(s *State) error {
		u, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID))
		u.UpdatedAt -= 10000
		drainUpdatedAt = u.UpdatedAt
		return SaveDoc(s, agentUpgradeCollection, agentUpgradeKey("executor", execID), u)
	})
	drainReq2 := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(drainBody))
	drainReq2.Header.Set("Content-Type", "application/json")
	drainReq2.Header.Set("Authorization", "Bearer "+execToken)
	drainRec2 := httptest.NewRecorder()
	mux.ServeHTTP(drainRec2, drainReq2)
	var drainOut2 AgentUpgradeSyncResponse
	_ = json.Unmarshal(drainRec2.Body.Bytes(), &drainOut2)
	if drainRec2.Code != 200 || drainOut2.Command == nil || drainOut2.Command.State != "draining" {
		t.Fatalf("unexpected steady-state drain resp: code=%d %+v", drainRec2.Code, drainOut2)
	}
	_ = app.Store.View(func(s *State) error {
		u, _ := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", execID))
		if u.UpdatedAt != drainUpdatedAt {
			t.Fatalf("steady-state drain sync rewrote UpdatedAt (%d -> %d)", drainUpdatedAt, u.UpdatedAt)
		}
		return nil
	})

	// 3. Put a claimed envelope on the server for execID -> claimInstall MUST be
	// refused with state=draining until the envelope clears!
	tasks.mu.Lock()
	tasks.envelopes["inflight-task-1"] = &taskEnvelope{
		AgentID:   execID,
		ClaimedAt: time.Now(),
		Job:       executor.Job{ID: "inflight-task-1", Request: executor.Request{Kind: "deploy"}},
	}
	tasks.mu.Unlock()

	claimBody, _ := json.Marshal(AgentUpgradeSyncRequest{RunningVersion: "v2.20.0", RequestID: startResp.Upgrade.RequestID, ClaimInstall: true})
	claimReq := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(claimBody))
	claimReq.Header.Set("Content-Type", "application/json")
	claimReq.Header.Set("Authorization", "Bearer "+execToken)
	claimRec := httptest.NewRecorder()
	mux.ServeHTTP(claimRec, claimReq)
	var claimOut AgentUpgradeSyncResponse
	_ = json.Unmarshal(claimRec.Body.Bytes(), &claimOut)
	if claimOut.InstallApproved || claimOut.State != "draining" {
		t.Fatalf("expected claimInstall refused while server has claimed envelope, got %+v", claimOut)
	}

	// Clear envelope -> claimInstall succeeds!
	tasks.mu.Lock()
	delete(tasks.envelopes, "inflight-task-1")
	tasks.mu.Unlock()
	claimReq2 := httptest.NewRequest(http.MethodPost, "/api/executor/upgrade-sync", bytes.NewReader(claimBody))
	claimReq2.Header.Set("Content-Type", "application/json")
	claimReq2.Header.Set("Authorization", "Bearer "+execToken)
	claimRec2 := httptest.NewRecorder()
	mux.ServeHTTP(claimRec2, claimReq2)
	var claimOut2 AgentUpgradeSyncResponse
	_ = json.Unmarshal(claimRec2.Body.Bytes(), &claimOut2)
	if !claimOut2.InstallApproved || claimOut2.State != "installing" {
		t.Fatalf("expected claimInstall approved once envelope cleared, got %+v", claimOut2)
	}

	// 4. Relay upgrade-sync under backup pause returns 503, not 401!
	if rec := authedJSON(t, mux, app, admin, http.MethodPost, "/api/admin/relay-agents/"+relayID+"/upgrade", `{"acknowledgeRestart":true}`); rec.Code != 200 {
		t.Fatalf("start relay upgrade failed: %d", rec.Code)
	}
	if err := app.Store.transactionWithBackupPause(true, true, func(s *State) error {
		return SaveDoc(s, backupPauseCollection, "default", backupPauseGate{Version: 1, TokenHash: tokenHash("upgrade-gate-test-0123456789"), AcquiredAt: time.Now().UnixMilli()})
	}); err != nil {
		t.Fatal(err)
	}
	rBody, _ := json.Marshal(AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.0"})
	rReq := httptest.NewRequest(http.MethodPost, "/api/relay-agent/v2/upgrade-sync", bytes.NewReader(rBody))
	rReq.Header.Set("Content-Type", "application/json")
	rReq.Header.Set("Authorization", "Bearer "+relayToken)
	rRec := httptest.NewRecorder()
	mux.ServeHTTP(rRec, rReq)
	if rRec.Code != 503 {
		t.Fatalf("expected 503 for relayUpgradeSync under backup pause, got %d %s", rRec.Code, rRec.Body.String())
	}
}

func TestRelayUpgradeSyncCredentialPrecheck(t *testing.T) {
	app, _, mux, _, _, _, relayID, relayToken := setupAgentUpgradeTest(t, "v2.20.1")

	sendSync := func(token, remote string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/relay-agent/v2/upgrade-sync", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if remote != "" {
			req.RemoteAddr = remote
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Warm the credential index with one valid sync.
	if rec := sendSync(relayToken, "198.51.100.1:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"}); rec.Code != 200 {
		t.Fatalf("initial valid relay upgrade-sync failed: %d %s", rec.Code, rec.Body.String())
	}

	junk := strings.Repeat("j", 64)
	otherRelayID := commerceID()

	// Seed one miss so the negative cache is hot, then verify repeated bad
	// requests never acquire Store.mu.
	if rec := sendSync(junk, "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"}); rec.Code != 401 {
		t.Fatalf("warm miss status = %d, want 401", rec.Code)
	}
	codes := whileStoreLocked(t, app, func() []int {
		r1 := sendSync(junk, "198.51.100.2:1000", map[string]any{"runningVersion": "v2.20.1"})                                // missing agentId
		r2 := sendSync(junk, "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: "short-id", RunningVersion: "v2.20.1"})   // malformed agentId
		r3 := sendSync(junk, "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: relayID, InstanceID: "bad", RunningVersion: "v2.20.1"})
		r4 := sendSync("too-short", "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"})
		r5 := sendSync("", "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"})
		r6 := sendSync(junk, "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"})
		r7 := sendSync(relayToken, "198.51.100.2:1000", AgentUpgradeSyncRequest{AgentID: otherRelayID, RunningVersion: "v2.20.1"})
		for _, rec := range []*httptest.ResponseRecorder{r1, r2, r3, r4, r5, r6, r7} {
			if strings.Contains(rec.Body.String(), junk) || strings.Contains(rec.Body.String(), relayToken) {
				t.Errorf("response body leaked bearer credential: %s", rec.Body.String())
			}
		}
		return []int{r1.Code, r2.Code, r3.Code, r4.Code, r5.Code, r6.Code, r7.Code}
	})
	want := []int{400, 400, 400, 401, 401, 401, 401}
	for i := range want {
		if codes[i] != want[i] {
			t.Fatalf("whileStoreLocked case %d got %d, want %d (all=%v)", i, codes[i], want[i], codes)
		}
	}

	// Empty agentId in index with valid format isn't possible, and empty TokenHash in
	// a corrupted credential index must also fail closed when store writes happened.
	app.credentials.mu.Lock()
	app.credentials.index.relay[commerceHash(junk)] = ""
	app.credentials.mu.Unlock()
	if rec := sendSync(junk, "198.51.100.3:1000", AgentUpgradeSyncRequest{AgentID: "", RunningVersion: "v2.20.1"}); rec.Code != 400 {
		t.Fatalf("empty agentId must return 400, got %d", rec.Code)
	}

	// Rate limit applies after agentAuthFailureLimit unknown/bad token attempts,
	// without blocking a valid credential from the same source IP.
	for i := 0; i < agentAuthFailureLimit; i++ {
		if rec := sendSync(junk, "198.51.100.4:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"}); rec.Code != 401 {
			t.Fatalf("failure %d got %d, want 401", i, rec.Code)
		}
	}
	limited := sendSync(junk, "198.51.100.4:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"})
	if limited.Code != 429 || limited.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d hdr=%q", limited.Code, limited.Header().Get("Retry-After"))
	}
	if rec := sendSync(relayToken, "198.51.100.4:1000", AgentUpgradeSyncRequest{AgentID: relayID, RunningVersion: "v2.20.1"}); rec.Code != 200 {
		t.Fatalf("valid token from rate-limited IP must still succeed, got %d %s", rec.Code, rec.Body.String())
	}

	// Newly added/rotated token succeeds immediately via store revision invalidation.
	newID := commerceID()
	newTok := commerceID() + commerceID()
	if err := app.Store.Update(func(s *State) error {
		return SaveDoc(s, "relay_agents", newID, RelayAgent{
			ID:         newID,
			Name:       "relay-upg-new",
			Address:    "203.0.113.20",
			Capability: "relay",
			Enabled:    true,
			TokenHash:  commerceHash(newTok),
			PortRanges: []PortRange{{Start: 22000, End: 22010}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if rec := sendSync(newTok, "198.51.100.5:1000", AgentUpgradeSyncRequest{AgentID: newID, RunningVersion: "v2.20.1"}); rec.Code != 200 {
		t.Fatalf("newly stored token failed: %d %s", rec.Code, rec.Body.String())
	}

	// Expired credential cache rebuilds cleanly for valid credentials.
	app.credentials.mu.Lock()
	app.credentials.builtAt = time.Now().Add(-2 * credentialIndexMaxAge)
	app.credentials.mu.Unlock()
	if rec := sendSync(newTok, "198.51.100.5:1000", AgentUpgradeSyncRequest{AgentID: newID, RunningVersion: "v2.20.1"}); rec.Code != 200 {
		t.Fatalf("valid token after cache expiry failed: %d %s", rec.Code, rec.Body.String())
	}

	// Revoked/archived credential fails 401.
	if err := app.Store.Update(func(s *State) error {
		ag, ok := LoadDoc[RelayAgent](s, "relay_agents", newID)
		if !ok {
			return nil
		}
		ag.Archived = true
		return SaveDoc(s, "relay_agents", newID, ag)
	}); err != nil {
		t.Fatal(err)
	}
	if rec := sendSync(newTok, "198.51.100.5:1000", AgentUpgradeSyncRequest{AgentID: newID, RunningVersion: "v2.20.1"}); rec.Code != 401 {
		t.Fatalf("archived relay token must return 401, got %d", rec.Code)
	}
}
