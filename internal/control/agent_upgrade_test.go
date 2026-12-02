package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	relayID := "relay-upg-1"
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
