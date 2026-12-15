package control

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

const (
	agentUpgradeCollection      = "agent_upgrades"
	agentUpgradeBatchCollection = "agent_upgrade_batches"
	agentUpgradeHeader          = "X-MSBOOST-Agent-Upgrade"
	agentUpgradePendingHeader   = "X-MSBOOST-Agent-Upgrade-Pending"

	agentUpgradePickupTimeoutMS  int64 = 5 * 60 * 1000
	agentUpgradeInstallTimeoutMS int64 = 10 * 60 * 1000
	agentUpgradeDrainSafetyMS    int64 = 65 * 60 * 1000
)

// AgentUpgradeSettings controls whether panel-initiated Agent one-click
// upgrades are enabled. Both flags default to false so v2.20.0 rolls out
// conservatively and can be canary-verified via v2.20.1 before opening batches.
type AgentUpgradeSettings struct {
	Enabled      bool `json:"enabled"`
	BatchEnabled bool `json:"batchEnabled"`
}

func loadAgentUpgradeSettings(s *State) AgentUpgradeSettings {
	raw, ok := s.Settings["agentUpgrade"]
	if !ok || raw == nil {
		return AgentUpgradeSettings{}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return AgentUpgradeSettings{}
	}
	var out AgentUpgradeSettings
	if json.Unmarshal(b, &out) != nil {
		return AgentUpgradeSettings{}
	}
	if !out.Enabled {
		out.BatchEnabled = false
	}
	return out
}

// AgentUpgradeRecord tracks the latest panel-initiated upgrade for one role+agent.
type AgentUpgradeRecord struct {
	RequestID     string `json:"requestId"`
	Role          string `json:"role"` // "executor" or "relay"
	AgentID       string `json:"agentId"`
	AgentName     string `json:"agentName"`
	FromVersion   string `json:"fromVersion"`
	TargetVersion string `json:"targetVersion"`
	State         string `json:"state"` // queued, draining, downloading, installing, succeeded, failed, timeout_unknown, cancelled
	Phase         string `json:"phase,omitempty"`
	ActiveTasks   int    `json:"activeTasks,omitempty"`
	RolledBack    bool   `json:"rolledBack,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
	Message       string `json:"message,omitempty"`
	CreatedBy     string `json:"createdBy"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`
	InstallingAt  int64  `json:"installingAt,omitempty"`
	FinishedAt    int64  `json:"finishedAt,omitempty"`
	BatchID       string `json:"batchId,omitempty"`
}

// AgentUpgradeBatch tracks a sequential batch upgrade. Only one agent in the
// batch runs at a time; any failure or unknown timeout pauses remaining items.
type AgentUpgradeBatch struct {
	ID                 string   `json:"id"`
	Role               string   `json:"role"`
	TargetVersion      string   `json:"targetVersion"`
	Queue              []string `json:"queue"`
	CurrentAgentID     string   `json:"currentAgentId,omitempty"`
	Completed          []string `json:"completed,omitempty"`
	FailedAgentID      string   `json:"failedAgentId,omitempty"`
	Status             string   `json:"status"` // running, paused, completed, cancelled
	PauseReason        string   `json:"pauseReason,omitempty"`
	AcknowledgeRestart bool     `json:"acknowledgeRestart,omitempty"`
	CreatedBy          string   `json:"createdBy"`
	CreatedAt          int64    `json:"createdAt"`
	UpdatedAt          int64    `json:"updatedAt"`
}

// AgentUpgradeSyncRequest is sent by an executor or relay agent to report local
// updater status, report drain progress, or atomically claim install approval.
type AgentUpgradeSyncRequest struct {
	AgentID        string               `json:"agentId,omitempty"`
	InstanceID     string               `json:"instanceId,omitempty"`
	RunningVersion string               `json:"runningVersion"`
	ActiveTasks    int                  `json:"activeTasks,omitempty"`
	DrainState     string               `json:"drainState,omitempty"` // "" or "draining"
	ClaimInstall   bool                 `json:"claimInstall,omitempty"`
	RequestID      string               `json:"requestId,omitempty"`
	DrainTimeout   bool                 `json:"drainTimeout,omitempty"`
	TriggerError   string               `json:"triggerError,omitempty"`
	LocalStatus    *agentupdater.Status `json:"localStatus,omitempty"`
}

// AgentUpgradeSyncResponse tells the calling agent whether an upgrade is pending,
// cancelled, or approved to invoke the local root updater.
type AgentUpgradeSyncResponse struct {
	Command         *AgentUpgradeCommand `json:"command,omitempty"`
	InstallApproved bool                 `json:"installApproved,omitempty"`
	State           string               `json:"state,omitempty"`
	Message         string               `json:"message,omitempty"`
}

type AgentUpgradeCommand struct {
	RequestID     string `json:"requestId"`
	TargetVersion string `json:"targetVersion"`
	State         string `json:"state"`
}

func agentUpgradeKey(role, agentID string) string {
	return role + ":" + agentID
}

// agentUpgradeBlockingState reports whether this upgrade state must continue
// blocking duplicate upgrades, executor job dispatch (/next -> 204), and
// whole-site backup pause preflight. Notably, timeout_unknown keeps blocking
// until the node reports back or an administrator explicitly resolves it.
func agentUpgradeBlockingState(state string) bool {
	switch state {
	case "queued", "draining", "downloading", "installing", "timeout_unknown":
		return true
	default:
		return false
	}
}

func (a *App) agentUpgradeTargetVersion() (string, bool) {
	v := strings.TrimSpace(a.Config.Version)
	if !agentupdater.IsStableVersion(v) {
		return "", false
	}
	cmp, err := agentupdater.CompareSemver(v, agentupdater.MinUpgradeVersion)
	if err != nil || cmp < 0 {
		return "", false
	}
	return v, true
}

func agentUpgradeVersionEligible(currentVersion, targetVersion string) bool {
	if !agentupdater.IsStableVersion(targetVersion) {
		return false
	}
	if !agentupdater.IsStableVersion(currentVersion) {
		return false
	}
	cmp, err := agentupdater.CompareSemver(targetVersion, currentVersion)
	return err == nil && cmp > 0
}

func (a *App) computeAgentUpgradeAvailability(s *State, role, agentID, version string, capabilities []string, online, blocked bool, now int64) (supported bool, available bool, latest *AgentUpgradeRecord) {
	supported = slices.Contains(capabilities, executor.AgentUpgradeCapability)
	if rec, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey(role, agentID)); ok {
		r := evaluateUpgradeTimeoutCopy(rec, now)
		latest = &r
	}
	target, panelOK := a.agentUpgradeTargetVersion()
	settings := loadAgentUpgradeSettings(s)
	activeBlocking := latest != nil && agentUpgradeBlockingState(latest.State)
	available = settings.Enabled && panelOK && supported && online && !blocked && !activeBlocking && agentUpgradeVersionEligible(version, target)
	return supported, available, latest
}

func evaluateUpgradeTimeoutCopy(rec AgentUpgradeRecord, now int64) AgentUpgradeRecord {
	switch rec.State {
	case "queued":
		if rec.CreatedAt > 0 && now-rec.CreatedAt > agentUpgradePickupTimeoutMS {
			rec.State = "failed"
			rec.ErrorCode = "pickup_timeout"
			rec.Message = "节点 5 分钟内未领取升级指令，请检查管理连接后重试"
			rec.UpdatedAt = now
			rec.FinishedAt = now
		}
	case "downloading", "installing":
		ref := rec.InstallingAt
		if ref == 0 {
			ref = rec.UpdatedAt
		}
		if ref > 0 && now-ref > agentUpgradeInstallTimeoutMS {
			rec.State = "timeout_unknown"
			rec.ErrorCode = "install_timeout_unknown"
			rec.Message = "升级进入安装阶段超过 10 分钟未收到终态回报；已保持派单与停站备份阻断，请核查节点状态"
			rec.UpdatedAt = now
		}
	case "draining":
		if rec.CreatedAt > 0 && now-rec.CreatedAt > agentUpgradeDrainSafetyMS {
			rec.State = "timeout_unknown"
			rec.ErrorCode = "drain_timeout_unknown"
			rec.Message = "执行机排空超过 65 分钟未收到终态回报；已保持派单与停站备份阻断，请核查执行机状态"
			rec.UpdatedAt = now
		}
	}
	return rec
}

func sweepAgentUpgradeTimeoutsLocked(s *State, now int64) error {
	for key, raw := range s.Docs[agentUpgradeCollection] {
		var rec AgentUpgradeRecord
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		next := evaluateUpgradeTimeoutCopy(rec, now)
		if next.State != rec.State {
			if err := SaveDoc(s, agentUpgradeCollection, key, next); err != nil {
				return err
			}
			if next.BatchID != "" {
				_ = advanceAgentUpgradeBatchLocked(s, next, now)
			}
		}
	}
	return nil
}

func agentHasBlockingUpgrade(s *State, role, agentID string, now int64) bool {
	rec, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey(role, agentID))
	if !ok {
		return false
	}
	rec = evaluateUpgradeTimeoutCopy(rec, now)
	return agentUpgradeBlockingState(rec.State)
}

func executorHasBlockingUpgrade(s *State, executorID string, now int64) bool {
	return agentHasBlockingUpgrade(s, "executor", executorID, now)
}

func (a *App) RegisterAgentUpgrades(mux *http.ServeMux, tasks *TaskService) {
	mux.HandleFunc("GET /api/admin/agent-upgrades", a.adminListAgentUpgrades)
	mux.HandleFunc("POST /api/admin/executors/{id}/upgrade", a.adminStartExecutorUpgrade)
	mux.HandleFunc("POST /api/admin/relay-agents/{id}/upgrade", a.adminStartRelayUpgrade)
	mux.HandleFunc("POST /api/admin/agent-upgrades/batch", a.adminStartBatchUpgrade)
	mux.HandleFunc("POST /api/admin/agent-upgrades/{role}/{id}/cancel", a.adminCancelAgentUpgrade)
	mux.HandleFunc("POST /api/admin/agent-upgrades/{role}/{id}/resolve", a.adminResolveAgentUpgrade)
	mux.HandleFunc("POST /api/admin/agent-upgrades/batches/{id}/resume", a.adminResumeBatchUpgrade)
	mux.HandleFunc("POST /api/admin/agent-upgrades/batches/{id}/cancel", a.adminCancelBatchUpgrade)
	mux.HandleFunc("POST /api/relay-agent/v2/upgrade-sync", a.relayUpgradeSync)
	if tasks != nil {
		mux.HandleFunc("POST /api/executor/upgrade-sync", func(w http.ResponseWriter, r *http.Request) {
			a.executorUpgradeSync(tasks, w, r)
		})
	}
}

func (a *App) agentUpgradeListMetaLocked(s *State, role string) map[string]any {
	settings := loadAgentUpgradeSettings(s)
	target, eligible := a.agentUpgradeTargetVersion()
	batches := ListDocs[AgentUpgradeBatch](s, agentUpgradeBatchCollection)
	sort.Slice(batches, func(i, j int) bool {
		if batches[i].CreatedAt != batches[j].CreatedAt {
			return batches[i].CreatedAt > batches[j].CreatedAt
		}
		return batches[i].ID < batches[j].ID
	})
	var activeBatch *AgentUpgradeBatch
	var activeBatches []AgentUpgradeBatch
	for i := range batches {
		if batches[i].Role == role && (batches[i].Status == "running" || batches[i].Status == "paused") {
			b := batches[i]
			activeBatches = append(activeBatches, b)
			if activeBatch == nil {
				activeBatch = &b
			}
		}
	}
	return map[string]any{
		"settings":      settings,
		"panelVersion":  a.Config.Version,
		"targetVersion": target,
		"panelEligible": eligible,
		"activeBatch":   activeBatch,
		"activeBatches": activeBatches,
	}
}

func (a *App) adminListAgentUpgrades(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		Fail(w, 403, err.Error())
		return
	}
	now := time.Now().UnixMilli()
	_ = a.Store.Update(func(s *State) error { return sweepAgentUpgradeTimeoutsLocked(s, now) })
	var upgrades []AgentUpgradeRecord
	var batches []AgentUpgradeBatch
	var settings AgentUpgradeSettings
	_ = a.Store.View(func(s *State) error {
		settings = loadAgentUpgradeSettings(s)
		upgrades = ListDocs[AgentUpgradeRecord](s, agentUpgradeCollection)
		batches = ListDocs[AgentUpgradeBatch](s, agentUpgradeBatchCollection)
		return nil
	})
	sort.Slice(upgrades, func(i, j int) bool {
		if upgrades[i].UpdatedAt != upgrades[j].UpdatedAt {
			return upgrades[i].UpdatedAt > upgrades[j].UpdatedAt
		}
		return upgrades[i].RequestID < upgrades[j].RequestID
	})
	sort.Slice(batches, func(i, j int) bool {
		if batches[i].CreatedAt != batches[j].CreatedAt {
			return batches[i].CreatedAt > batches[j].CreatedAt
		}
		return batches[i].ID < batches[j].ID
	})
	target, eligible := a.agentUpgradeTargetVersion()
	WriteJSON(w, 200, map[string]any{
		"settings":      settings,
		"panelVersion":  a.Config.Version,
		"targetVersion": target,
		"panelEligible": eligible,
		"upgrades":      upgrades,
		"batches":       batches,
	})
}

func (a *App) startSingleUpgradeLocked(s *State, role, agentID, targetVersion, actorEmail, batchID string, acknowledgeRestart bool, now int64) (AgentUpgradeRecord, int, error) {
	settings := loadAgentUpgradeSettings(s)
	if !settings.Enabled {
		return AgentUpgradeRecord{}, 403, errors.New("面板一键升级 Agent 功能当前未开启，请先在系统设置中开启")
	}
	if batchID != "" {
		if err := a.checkBatchAdvance(s, role, batchID, targetVersion); err != nil {
			return AgentUpgradeRecord{}, 409, err
		}
	}
	if role != "executor" && role != "relay" {
		return AgentUpgradeRecord{}, 400, errors.New("无效的 Agent 角色")
	}
	if role == "relay" && !acknowledgeRestart {
		return AgentUpgradeRecord{}, 400, errors.New("升级中转节点会短暂中断现有连接，请勾选确认维护窗口后再提交")
	}
	if err := sweepAgentUpgradeTimeoutsLocked(s, now); err != nil {
		return AgentUpgradeRecord{}, 500, err
	}
	key := agentUpgradeKey(role, agentID)
	if existing, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, key); ok && agentUpgradeBlockingState(existing.State) {
		if existing.State == "timeout_unknown" {
			return AgentUpgradeRecord{}, 409, errors.New("该节点上次升级结果不明，请先核实节点状态并解除阻塞")
		}
		return AgentUpgradeRecord{}, 409, errors.New("该节点已有正在进行中的升级任务")
	}

	var name, fromVer string
	if role == "executor" {
		rec, ok := LoadDoc[ExecutorRecord](s, "executors", agentID)
		if !ok {
			return AgentUpgradeRecord{}, 404, errors.New("执行机不存在")
		}
		if rec.Status != "active" && rec.Status != "draining" {
			return AgentUpgradeRecord{}, 409, errors.New("执行机已停用或撤销，不能发起升级")
		}
		if rec.LastSeenAt == 0 || now-rec.LastSeenAt >= 90000 {
			return AgentUpgradeRecord{}, 409, errors.New("执行机当前离线，无法发起一键升级")
		}
		if !slices.Contains(rec.Capabilities, executor.AgentUpgradeCapability) {
			return AgentUpgradeRecord{}, 409, errors.New("该执行机尚未安装本机更新器，请先通过 SSH 执行一次原地升级")
		}
		if !agentUpgradeVersionEligible(rec.Version, targetVersion) {
			return AgentUpgradeRecord{}, 409, errors.New("目标版本必须高于执行机当前运行版本")
		}
		name, fromVer = rec.Name, rec.Version
	} else {
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", agentID)
		if !ok || agent.Archived {
			return AgentUpgradeRecord{}, 404, errors.New("中转节点不存在或已封存")
		}
		if !agent.Enabled {
			return AgentUpgradeRecord{}, 409, errors.New("中转节点已停用，请先核对状态")
		}
		if agent.LastSeen == 0 || now-agent.LastSeen >= relayLeaseMS {
			return AgentUpgradeRecord{}, 409, errors.New("中转节点管理连接离线，无法发起一键升级")
		}
		if relayAgentRecoveryRequired(s, agent) {
			return AgentUpgradeRecord{}, 409, errors.New("节点处于恢复冻结状态，禁止发起一键升级")
		}
		if agent.AccountingDegraded {
			return AgentUpgradeRecord{}, 409, errors.New("节点处于计量降级状态，禁止发起一键升级")
		}
		if !slices.Contains(agent.Capabilities, relayruntime.AgentUpgradeCapability) {
			return AgentUpgradeRecord{}, 409, errors.New("该节点尚未安装本机更新器，请先通过 SSH 执行一次保留配置的原地升级")
		}
		if !agentUpgradeVersionEligible(agent.Version, targetVersion) {
			return AgentUpgradeRecord{}, 409, errors.New("目标版本必须高于节点当前运行版本")
		}
		name, fromVer = agent.Name, agent.Version
	}

	rec := AgentUpgradeRecord{
		RequestID:     "upg_" + ID()[:16],
		Role:          role,
		AgentID:       agentID,
		AgentName:     name,
		FromVersion:   fromVer,
		TargetVersion: targetVersion,
		State:         "queued",
		Phase:         "queued",
		Message:       "升级指令已下发，等待节点领取",
		CreatedBy:     actorEmail,
		CreatedAt:     now,
		UpdatedAt:     now,
		BatchID:       batchID,
	}
	if err := SaveDoc(s, agentUpgradeCollection, key, rec); err != nil {
		return AgentUpgradeRecord{}, 500, err
	}
	_ = commerceAudit(s, actorEmail, "agent_upgrade.start", role+":"+agentID+" "+fromVer+"->"+targetVersion)
	return rec, 200, nil
}

func (a *App) adminStartExecutorUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	target, ok := a.agentUpgradeTargetVersion()
	if !ok {
		Fail(w, 409, "当前面板为非正式发布版本，不支持面板一键升级 Agent")
		return
	}
	id := r.PathValue("id")
	var rec AgentUpgradeRecord
	status := 200
	err = a.Store.Update(func(s *State) error {
		var e error
		rec, status, e = a.startSingleUpgradeLocked(s, "executor", id, target, actor.Email, "", false, time.Now().UnixMilli())
		return e
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"upgrade": rec})
}

func (a *App) adminStartRelayUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	target, ok := a.agentUpgradeTargetVersion()
	if !ok {
		Fail(w, 409, "当前面板为非正式发布版本，不支持面板一键升级 Agent")
		return
	}
	var in struct {
		AcknowledgeRestart bool `json:"acknowledgeRestart"`
	}
	if err := Decode(r, &in); err != nil {
		Fail(w, 400, "请求参数无效")
		return
	}
	id := r.PathValue("id")
	var rec AgentUpgradeRecord
	status := 200
	err = a.Store.Update(func(s *State) error {
		var e error
		rec, status, e = a.startSingleUpgradeLocked(s, "relay", id, target, actor.Email, "", in.AcknowledgeRestart, time.Now().UnixMilli())
		return e
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"upgrade": rec})
}

func (a *App) adminStartBatchUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	target, ok := a.agentUpgradeTargetVersion()
	if !ok {
		Fail(w, 409, "当前面板为非正式发布版本，不支持面板一键升级 Agent")
		return
	}
	var in struct {
		Role               string   `json:"role"`
		AgentIDs           []string `json:"agentIds"`
		AcknowledgeRestart bool     `json:"acknowledgeRestart"`
	}
	if err := Decode(r, &in); err != nil || (in.Role != "executor" && in.Role != "relay") || len(in.AgentIDs) == 0 || len(in.AgentIDs) > 100 {
		Fail(w, 400, "请选择需要顺序升级的执行机或中转节点")
		return
	}
	if in.Role == "relay" && !in.AcknowledgeRestart {
		Fail(w, 400, "批量升级中转节点必须确认维护窗口与短暂断流风险")
		return
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(in.AgentIDs))
	for _, id := range in.AgentIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		Fail(w, 400, "未提供有效的目标节点")
		return
	}
	now := time.Now().UnixMilli()
	var batch AgentUpgradeBatch
	var first AgentUpgradeRecord
	status := 200
	err = a.Store.Update(func(s *State) error {
		settings := loadAgentUpgradeSettings(s)
		if !settings.Enabled || !settings.BatchEnabled {
			status = 403
			return errors.New("批量顺序升级未开启，请先完成单台灰度验证并在系统设置中开启批量升级")
		}
		for _, existing := range ListDocs[AgentUpgradeBatch](s, agentUpgradeBatchCollection) {
			if existing.Role == in.Role && liveUpgradeBatch(existing) {
				status = 409
				return errors.New("同角色还有执行中或暂停的批量升级，请先继续或取消")
			}
		}
		batch = AgentUpgradeBatch{
			ID:                 "bat_" + ID()[:16],
			Role:               in.Role,
			TargetVersion:      target,
			CurrentAgentID:     ids[0],
			Queue:              ids[1:],
			Status:             "running",
			AcknowledgeRestart: in.AcknowledgeRestart,
			CreatedBy:          actor.Email,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		var e error
		first, status, e = a.startSingleUpgradeLocked(s, in.Role, ids[0], target, actor.Email, batch.ID, in.AcknowledgeRestart, now)
		if e != nil {
			return e
		}
		if err := SaveDoc(s, agentUpgradeBatchCollection, batch.ID, batch); err != nil {
			status = 500
			return err
		}
		_ = commerceAudit(s, actor.Email, "agent_upgrade.batch", in.Role+":"+batch.ID+" "+target)
		return nil
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"batch": batch, "upgrade": first})
}

func (a *App) adminCancelAgentUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	role, id := r.PathValue("role"), r.PathValue("id")
	if role != "executor" && role != "relay" {
		Fail(w, 400, "无效的 Agent 角色")
		return
	}
	now := time.Now().UnixMilli()
	var rec AgentUpgradeRecord
	status := 200
	err = a.Store.Update(func(s *State) error {
		key := agentUpgradeKey(role, id)
		current, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, key)
		if !ok {
			status = 404
			return errors.New("未找到升级任务")
		}
		current = evaluateUpgradeTimeoutCopy(current, now)
		// Atomic mutual exclusion with Agent claimInstall: once the node has
		// claimed installation authority (downloading/installing) or entered
		// timeout_unknown, cancellation MUST fail with 409.
		if current.State != "queued" && current.State != "draining" {
			status = 409
			return errors.New("节点已进入安装阶段或已终结，不能取消")
		}
		current.State = "cancelled"
		current.Phase = "cancelled"
		current.Message = "管理员已取消本次升级"
		current.UpdatedAt = now
		current.FinishedAt = now
		if err := SaveDoc(s, agentUpgradeCollection, key, current); err != nil {
			status = 500
			return err
		}
		if current.BatchID != "" {
			_ = advanceAgentUpgradeBatchLocked(s, current, now)
		}
		_ = commerceAudit(s, actor.Email, "agent_upgrade.cancel", key+" "+current.RequestID)
		rec = current
		return nil
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"upgrade": rec})
}

func (a *App) adminResolveAgentUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	role, id := r.PathValue("role"), r.PathValue("id")
	if role != "executor" && role != "relay" {
		Fail(w, 400, "无效的 Agent 角色")
		return
	}
	var in struct {
		Confirm string `json:"confirm"`
		Note    string `json:"note"`
	}
	if err := Decode(r, &in); err != nil || in.Confirm != "RESOLVE_AGENT_UPGRADE_UNKNOWN" {
		Fail(w, 400, "请明确确认已核实节点现场状态后再解除未知阻塞")
		return
	}
	now := time.Now().UnixMilli()
	var rec AgentUpgradeRecord
	status := 200
	err = a.Store.Update(func(s *State) error {
		key := agentUpgradeKey(role, id)
		current, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, key)
		if !ok {
			status = 404
			return errors.New("未找到升级任务")
		}
		current = evaluateUpgradeTimeoutCopy(current, now)
		if current.State != "timeout_unknown" {
			status = 409
			return errors.New("仅 timeout_unknown 状态需要人工核实解除")
		}
		actualVer := ""
		if role == "executor" {
			if ex, ok := LoadDoc[ExecutorRecord](s, "executors", id); ok {
				actualVer = ex.Version
			}
		} else {
			if ag, ok := LoadDoc[RelayAgent](s, "relay_agents", id); ok {
				actualVer = ag.Version
			}
		}
		note := strings.TrimSpace(in.Note)
		if len(note) > 200 {
			note = note[:200]
		}
		if actualVer == current.TargetVersion {
			current.State = "succeeded"
			current.Phase = "succeeded"
			current.ErrorCode = ""
			current.Message = "管理员已核实节点运行目标版本 " + current.TargetVersion
		} else {
			current.State = "failed"
			current.Phase = "resolved"
			current.ErrorCode = "resolved_by_admin"
			current.Message = "管理员核实后解除未知阻塞"
			if note != "" {
				current.Message += "：" + note
			}
		}
		current.UpdatedAt = now
		current.FinishedAt = now
		if err := SaveDoc(s, agentUpgradeCollection, key, current); err != nil {
			status = 500
			return err
		}
		if current.BatchID != "" {
			if b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, current.BatchID); ok {
				if b.Status == "running" && b.CurrentAgentID == current.AgentID {
					_ = a.advanceAgentUpgradeBatchForAppLocked(s, current, now)
				} else if b.Status == "paused" && b.FailedAgentID == current.AgentID {
					b.UpdatedAt = now
					if current.State == "succeeded" {
						if !slices.Contains(b.Completed, current.AgentID) {
							b.Completed = append(b.Completed, current.AgentID)
						}
						b.FailedAgentID = ""
						if len(b.Queue) == 0 {
							b.Status = "completed"
							b.CurrentAgentID = ""
							b.PauseReason = ""
						} else {
							b.PauseReason = "已人工核实完成，可点击「继续剩余」推进后续节点"
						}
					} else {
						b.PauseReason = current.Message
					}
					_ = SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
				}
			}
		}
		_ = commerceAudit(s, actor.Email, "agent_upgrade.resolve", key+" "+current.RequestID+"->"+current.State)
		rec = current
		return nil
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"upgrade": rec})
}

func (a *App) adminResumeBatchUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	var in struct {
		ConfirmCompletedAgentID string `json:"confirmCompletedAgentId"`
	}
	if r.ContentLength != 0 && Decode(r, &in) != nil {
		Fail(w, 400, "确认信息无效")
		return
	}
	batchID := r.PathValue("id")
	now := time.Now().UnixMilli()
	var batch AgentUpgradeBatch
	status := 200
	err = a.Store.Update(func(s *State) error {
		b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, batchID)
		if !ok {
			status = 404
			return errors.New("批量升级任务不存在")
		}
		if b.Status != "paused" {
			status = 409
			return errors.New("仅已暂停的批量升级可以继续")
		}
		if e := a.checkBatchAdvance(s, b.Role, b.ID, b.TargetVersion); e != nil {
			status = 409
			return e
		}
		if in.ConfirmCompletedAgentID != "" {
			if in.ConfirmCompletedAgentID != b.FailedAgentID || !batchMemberAtTarget(s, b, now) {
				status = 409
				return errors.New("节点未在线确认目标版本或仍有未完成升级，请刷新后核实")
			}
			if !slices.Contains(b.Completed, b.FailedAgentID) {
				b.Completed = append(b.Completed, b.FailedAgentID)
			}
			b.Queue = slices.DeleteFunc(b.Queue, func(id string) bool { return id == b.FailedAgentID })
			if e := commerceAudit(s, actor.Email, "agent_upgrade.batch_confirm", b.ID+" "+b.Role+":"+b.FailedAgentID+" "+b.TargetVersion); e != nil {
				return e
			}
			b.FailedAgentID, b.PauseReason = "", ""
		}
		if b.FailedAgentID != "" && !slices.Contains(b.Queue, b.FailedAgentID) {
			b.Queue = append([]string{b.FailedAgentID}, b.Queue...)
		}
		if len(b.Queue) == 0 {
			b.Status = "completed"
			b.CurrentAgentID = ""
			b.UpdatedAt = now
			batch = b
			return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
		}
		nextID := b.Queue[0]
		b.Queue = b.Queue[1:]
		b.CurrentAgentID = nextID
		b.FailedAgentID = ""
		b.PauseReason = ""
		b.Status = "running"
		b.UpdatedAt = now
		if _, st, e := a.startSingleUpgradeLocked(s, b.Role, nextID, b.TargetVersion, actor.Email, b.ID, b.AcknowledgeRestart, now); e != nil {
			if in.ConfirmCompletedAgentID == "" {
				status = st
				return e
			}
			// Keep the verified member complete even if the next one needs attention.
			b.Status, b.CurrentAgentID, b.FailedAgentID, b.PauseReason = "paused", "", nextID, e.Error()
			b.Queue = append([]string{nextID}, b.Queue...)
		}
		batch = b
		_ = commerceAudit(s, actor.Email, "agent_upgrade.batch_resume", b.ID)
		return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"batch": batch})
}

func (a *App) adminCancelBatchUpgrade(w http.ResponseWriter, r *http.Request) {
	actor, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	batchID := r.PathValue("id")
	now := time.Now().UnixMilli()
	var batch AgentUpgradeBatch
	status := 200
	err = a.Store.Update(func(s *State) error {
		b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, batchID)
		if !ok {
			status = 404
			return errors.New("批量升级任务不存在")
		}
		if b.Status != "running" && b.Status != "paused" {
			status = 409
			return errors.New("批量升级任务已结束")
		}
		b.Status = "cancelled"
		b.Queue = nil
		b.UpdatedAt = now
		batch = b
		_ = commerceAudit(s, actor.Email, "agent_upgrade.batch_cancel", b.ID)
		return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
	})
	if err != nil {
		Fail(w, status, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"batch": batch})
}

func (a *App) advanceAgentUpgradeBatchForAppLocked(s *State, finished AgentUpgradeRecord, now int64) error {
	if finished.BatchID == "" {
		return nil
	}
	b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, finished.BatchID)
	if !ok || b.Status != "running" || b.CurrentAgentID != finished.AgentID {
		return nil
	}
	b.UpdatedAt = now
	if finished.State != "succeeded" {
		b.Status = "paused"
		b.FailedAgentID = finished.AgentID
		b.PauseReason = finished.Message
		return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
	}
	b.Completed = append(b.Completed, finished.AgentID)
	if len(b.Queue) == 0 {
		b.Status = "completed"
		b.CurrentAgentID = ""
		return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
	}
	nextID := b.Queue[0]
	b.Queue = b.Queue[1:]
	b.CurrentAgentID = nextID
	if _, _, err := a.startSingleUpgradeLocked(s, b.Role, nextID, b.TargetVersion, b.CreatedBy, b.ID, b.AcknowledgeRestart, now); err != nil {
		b.Status = "paused"
		b.FailedAgentID = nextID
		b.PauseReason = err.Error()
		b.Queue = append([]string{nextID}, b.Queue...)
		b.CurrentAgentID = ""
	}
	return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
}

func advanceAgentUpgradeBatchLocked(s *State, finished AgentUpgradeRecord, now int64) error {
	if finished.BatchID == "" {
		return nil
	}
	b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, finished.BatchID)
	if !ok || b.Status != "running" || b.CurrentAgentID != finished.AgentID {
		return nil
	}
	b.UpdatedAt = now
	if finished.State != "succeeded" {
		b.Status = "paused"
		b.FailedAgentID = finished.AgentID
		b.PauseReason = finished.Message
		return SaveDoc(s, agentUpgradeBatchCollection, b.ID, b)
	}
	return nil
}

func (a *App) processAgentUpgradeSyncLocked(s *State, role, agentID string, in AgentUpgradeSyncRequest, serverClaimed int, now int64) (AgentUpgradeSyncResponse, error) {
	key := agentUpgradeKey(role, agentID)
	rec, ok := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, key)
	if !ok {
		return AgentUpgradeSyncResponse{}, nil
	}
	if rec.Phase == "restore_isolated" {
		return AgentUpgradeSyncResponse{State: rec.State}, nil
	}
	rec = evaluateUpgradeTimeoutCopy(rec, now)

	// Reconcile terminal or in-progress status reported from the host status file.
	// Never declare success solely from a new process reporting targetVersion
	// while install-agent.sh is still verifying/potentially rolling back: require
	// BOTH the updater's terminal StateInstalled for this requestId AND a live
	// running process matching targetVersion.
	if in.LocalStatus != nil && in.LocalStatus.RequestID == rec.RequestID {
		switch in.LocalStatus.State {
		case agentupdater.StateDownloading:
			if rec.State == "installing" || rec.State == "queued" || rec.State == "draining" {
				rec.State = "downloading"
				rec.Phase = "downloading"
				rec.Message = "节点正在下载并验签目标版本"
				rec.UpdatedAt = now
			}
		case agentupdater.StateInstalling:
			if rec.State == "queued" || rec.State == "draining" || rec.State == "downloading" {
				rec.State = "installing"
				rec.Phase = "installing"
				if rec.InstallingAt == 0 {
					rec.InstallingAt = now
				}
				rec.Message = "节点正在安装并重启验收"
				rec.UpdatedAt = now
			}
		case agentupdater.StateFailed:
			if agentUpgradeBlockingState(rec.State) {
				rec.State = "failed"
				rec.Phase = in.LocalStatus.Phase
				rec.RolledBack = in.LocalStatus.RolledBack
				rec.ErrorCode = in.LocalStatus.ErrorCode
				rec.Message = in.LocalStatus.Message
				if rec.Message == "" {
					rec.Message = "节点升级失败"
				}
				rec.UpdatedAt = now
				rec.FinishedAt = now
				_ = commerceAudit(s, role+":"+agentID, "agent_upgrade.result", key+" failed "+rec.ErrorCode)
			}
		case agentupdater.StateInstalled:
			if agentUpgradeBlockingState(rec.State) && in.LocalStatus.TargetVersion == rec.TargetVersion && in.RunningVersion == rec.TargetVersion {
				rec.State = "succeeded"
				rec.Phase = "succeeded"
				rec.ErrorCode = ""
				rec.RolledBack = false
				rec.Message = "已成功升级至 " + rec.TargetVersion
				rec.UpdatedAt = now
				rec.FinishedAt = now
				_ = commerceAudit(s, role+":"+agentID, "agent_upgrade.result", key+" succeeded "+rec.TargetVersion)
			}
		}
	}

	// Agent-reported drain timeout or immediate trigger failure.
	if in.RequestID == rec.RequestID && agentUpgradeBlockingState(rec.State) {
		if in.DrainTimeout {
			rec.State = "failed"
			rec.Phase = "drain_timeout"
			rec.ErrorCode = "drain_timeout"
			rec.Message = "执行机排空超时，已自动恢复接单，原服务未重启"
			rec.UpdatedAt = now
			rec.FinishedAt = now
		} else if strings.TrimSpace(in.TriggerError) != "" {
			// Defense in depth: never let a trigger error overwrite an active or
			// installed local updater state for this same requestId.
			localActive := in.LocalStatus != nil && in.LocalStatus.RequestID == rec.RequestID &&
				(in.LocalStatus.State == agentupdater.StateDownloading || in.LocalStatus.State == agentupdater.StateInstalling || in.LocalStatus.State == agentupdater.StateInstalled)
			if !localActive {
				rec.State = "failed"
				rec.Phase = "trigger_failed"
				rec.ErrorCode = "trigger_failed"
				msg := strings.TrimSpace(in.TriggerError)
				if len(msg) > 200 {
					msg = msg[:200]
				}
				rec.Message = "触发本机更新器失败：" + msg
				rec.UpdatedAt = now
				rec.FinishedAt = now
			}
		} else if in.DrainState == "draining" && (rec.State == "queued" || rec.State == "draining") {
			rec.State = "draining"
			rec.Phase = "draining"
			rec.ActiveTasks = max(in.ActiveTasks, serverClaimed)
			rec.Message = "正在等待执行机在跑任务结束"
			rec.UpdatedAt = now
		}
	}

	resp := AgentUpgradeSyncResponse{State: rec.State}

	// Atomic claimInstall: grants installation authority iff the upgrade was NOT
	// cancelled/timed out AND (for executors) no in-flight task is still claimed
	// on the control plane (preventing a race when /next is in flight).
	if in.ClaimInstall && in.RequestID == rec.RequestID {
		switch rec.State {
		case "queued", "draining":
			if role == "executor" && serverClaimed > 0 {
				rec.State = "draining"
				rec.Phase = "draining"
				rec.ActiveTasks = serverClaimed
				rec.UpdatedAt = now
				rec.Message = "面板尚有已领取未结束的任务，继续等待排空"
				resp.InstallApproved = false
				resp.State = rec.State
			} else {
				rec.State = "installing"
				rec.Phase = "installing"
				rec.ActiveTasks = 0
				rec.InstallingAt = now
				rec.UpdatedAt = now
				rec.Message = "已获准安装，节点正在触发本机更新器"
				resp.InstallApproved = true
				resp.State = rec.State
			}
		case "installing", "downloading":
			resp.InstallApproved = true
			resp.State = rec.State
		default:
			resp.InstallApproved = false
			resp.State = rec.State
		}
	}

	if err := SaveDoc(s, agentUpgradeCollection, key, rec); err != nil {
		return AgentUpgradeSyncResponse{}, err
	}
	// Advance batch on terminal state OR immediately pause batch if sync
	// transitioned the current agent into timeout_unknown.
	if (!agentUpgradeBlockingState(rec.State) || rec.State == "timeout_unknown") && rec.BatchID != "" {
		if err := a.advanceAgentUpgradeBatchForAppLocked(s, rec, now); err != nil {
			return AgentUpgradeSyncResponse{}, err
		}
	}

	if rec.State == "queued" || rec.State == "draining" {
		resp.Command = &AgentUpgradeCommand{
			RequestID:     rec.RequestID,
			TargetVersion: rec.TargetVersion,
			State:         rec.State,
		}
	}
	return resp, nil
}

func upgradeSyncNeedsWriteLocked(s *State, rec AgentUpgradeRecord, in AgentUpgradeSyncRequest, serverClaimed int, now int64) bool {
	if !agentUpgradeBlockingState(rec.State) {
		return false
	}
	// If timeout threshold was just crossed, enter Store.Update to persist it.
	if evaluateUpgradeTimeoutCopy(rec, now).State != rec.State {
		return true
	}
	// Draining steady-state: skip Store.Update when activeTasks hasn't changed
	// and no claim/timeout/error/localStatus transition is reported, avoiding a
	// whole-state rewrite on every poll during a 45-minute job.
	if rec.State == "draining" && !in.ClaimInstall && !in.DrainTimeout && strings.TrimSpace(in.TriggerError) == "" &&
		in.RequestID == rec.RequestID && in.DrainState == "draining" &&
		(in.LocalStatus == nil || in.LocalStatus.RequestID != rec.RequestID) &&
		rec.ActiveTasks == max(in.ActiveTasks, serverClaimed) {
		return false
	}
	if rec.State != "timeout_unknown" {
		return true
	}
	// Already persisted as timeout_unknown: only mutate if the agent reports a
	// terminal local status / explicit failure, or a linked batch still needs pausing.
	if in.LocalStatus != nil && in.LocalStatus.RequestID == rec.RequestID &&
		(in.LocalStatus.State == agentupdater.StateFailed || in.LocalStatus.State == agentupdater.StateInstalled) {
		return true
	}
	if in.RequestID == rec.RequestID && (in.DrainTimeout || strings.TrimSpace(in.TriggerError) != "") {
		return true
	}
	if rec.BatchID != "" {
		if b, ok := LoadDoc[AgentUpgradeBatch](s, agentUpgradeBatchCollection, rec.BatchID); ok && b.Status == "running" {
			return true
		}
	}
	return false
}

func (a *App) executorUpgradeSync(t *TaskService, w http.ResponseWriter, r *http.Request) {
	ex, err := t.executorAuth(r)
	if err != nil {
		agentAuthFail(w, err, "执行机令牌无效")
		return
	}
	var in AgentUpgradeSyncRequest
	if err := Decode(r, &in); err != nil {
		Fail(w, 400, "升级同步请求格式无效")
		return
	}
	now := time.Now().UnixMilli()
	runningVer := strings.TrimSpace(in.RunningVersion)
	validVer := len(runningVer) <= 64 && runningVer != "" && !strings.ContainsAny(runningVer, "\x00\r\n\t ")

	// Read-only fast path: idle polls with no active upgrade and no version
	// change avoid acquiring the global store write lock or rewriting LastSeenAt.
	var (
		needWrite   bool
		fastAuthErr bool
		fastOut     AgentUpgradeSyncResponse
	)
	if err := a.Store.View(func(s *State) error {
		current, ok := LoadDoc[ExecutorRecord](s, "executors", ex.ID)
		if !ok || (current.Status != "active" && current.Status != "draining") {
			fastAuthErr = true
			return nil
		}
		if validVer && current.Version != runningVer {
			needWrite = true
		}
		rec, hasRec := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("executor", ex.ID))
		if !hasRec {
			return nil
		}
		fastOut.State = rec.State
		if rec.State == "queued" || rec.State == "draining" {
			fastOut.Command = &AgentUpgradeCommand{
				RequestID:     rec.RequestID,
				TargetVersion: rec.TargetVersion,
				State:         rec.State,
			}
		}
		t.mu.Lock()
		viewClaimed := 0
		for _, env := range t.envelopes {
			if env.AgentID == ex.ID {
				viewClaimed++
			}
		}
		t.mu.Unlock()
		if upgradeSyncNeedsWriteLocked(s, rec, in, viewClaimed, now) {
			needWrite = true
		}
		return nil
	}); err != nil {
		Fail(w, 503, "控制面升级同步暂未提交，请稍后重试")
		return
	}
	if fastAuthErr {
		Fail(w, 401, "执行机令牌已撤销")
		return
	}
	if !needWrite {
		w.Header().Set(agentUpgradeHeader, "1")
		if agentUpgradeBlockingState(fastOut.State) {
			w.Header().Set(agentUpgradePendingHeader, "1")
		}
		WriteJSON(w, 200, fastOut)
		return
	}

	var (
		out         AgentUpgradeSyncResponse
		authFailure bool
	)
	err = a.Store.Update(func(s *State) error {
		current, ok := LoadDoc[ExecutorRecord](s, "executors", ex.ID)
		if !ok || (current.Status != "active" && current.Status != "draining") {
			authFailure = true
			return errors.New("执行机令牌已撤销")
		}
		if validVer && current.Version != runningVer {
			current.Version = runningVer
			if err := SaveDoc(s, "executors", ex.ID, current); err != nil {
				return err
			}
		}
		t.mu.Lock()
		serverClaimed := 0
		for _, env := range t.envelopes {
			if env.AgentID == ex.ID {
				serverClaimed++
			}
		}
		t.mu.Unlock()
		var e error
		out, e = a.processAgentUpgradeSyncLocked(s, "executor", ex.ID, in, serverClaimed, now)
		return e
	})
	if err != nil {
		if authFailure {
			Fail(w, 401, err.Error())
		} else {
			Fail(w, 503, "控制面升级同步暂未提交，请稍后重试")
		}
		return
	}
	w.Header().Set(agentUpgradeHeader, "1")
	if agentUpgradeBlockingState(out.State) {
		w.Header().Set(agentUpgradePendingHeader, "1")
	}
	WriteJSON(w, 200, out)
}

func (a *App) relayUpgradeSync(w http.ResponseWriter, r *http.Request) {
	var in AgentUpgradeSyncRequest
	if err := Decode(r, &in); err != nil {
		Fail(w, 400, "升级同步请求格式无效")
		return
	}
	if !relayV2Identifier(in.AgentID) || (in.InstanceID != "" && !relayV2Identifier(in.InstanceID)) {
		Fail(w, 400, "升级同步请求格式无效")
		return
	}
	token, ok := bearerToken(r)
	if !ok || len(token) < 40 {
		a.agentAuthFailed(r)
		Fail(w, 401, "relay authentication failed")
		return
	}
	hash := commerceHash(token)
	if err := a.agentCredential(r, func(i *credentialIndex) bool {
		id, ok := i.relay[hash]
		return ok && id != "" && id == in.AgentID
	}); err != nil {
		agentAuthFail(w, err, "relay authentication failed")
		return
	}
	now := time.Now().UnixMilli()

	// Read-only fast path: skip Store.Update entirely when this relay has no
	// active/blocking upgrade record.
	var (
		needWrite   bool
		fastAuthErr bool
		fastOut     AgentUpgradeSyncResponse
	)
	if err := a.Store.View(func(s *State) error {
		agent, err := a.relayAgentIdentity(s, r)
		if err != nil || agent.ID != in.AgentID {
			fastAuthErr = true
			return nil
		}
		rec, hasRec := LoadDoc[AgentUpgradeRecord](s, agentUpgradeCollection, agentUpgradeKey("relay", agent.ID))
		if !hasRec {
			return nil
		}
		fastOut.State = rec.State
		if upgradeSyncNeedsWriteLocked(s, rec, in, 0, now) {
			needWrite = true
		}
		return nil
	}); err != nil {
		commerceError(w, 503, errors.New("控制面升级同步暂未提交，请稍后重试"))
		return
	}
	if fastAuthErr {
		a.agentAuthFailed(r)
		Fail(w, 401, "relay authentication failed")
		return
	}
	if !needWrite {
		w.Header().Set(agentUpgradeHeader, "1")
		if agentUpgradeBlockingState(fastOut.State) {
			w.Header().Set(agentUpgradePendingHeader, "1")
		}
		WriteJSON(w, 200, fastOut)
		return
	}

	var (
		out         AgentUpgradeSyncResponse
		authFailure bool
	)
	err := a.Store.Update(func(s *State) error {
		agent, err := a.relayAgentIdentity(s, r)
		if err != nil || agent.ID != in.AgentID {
			authFailure = true
			return errors.New("relay authentication failed")
		}
		if relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded {
			// Still allow reporting local failure/rollback status if any, but
			// never approve new installation while frozen or degraded.
			in.ClaimInstall = false
		}
		var e error
		out, e = a.processAgentUpgradeSyncLocked(s, "relay", agent.ID, in, 0, now)
		if e != nil {
			return e
		}
		if relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded {
			out.Command = nil
			out.InstallApproved = false
		}
		return nil
	})
	if err != nil {
		if authFailure {
			a.agentAuthFailed(r)
			Fail(w, 401, "relay authentication failed")
		} else {
			commerceError(w, 503, errors.New("控制面升级同步暂未提交，请稍后重试"))
		}
		return
	}
	w.Header().Set(agentUpgradeHeader, "1")
	if agentUpgradeBlockingState(out.State) {
		w.Header().Set(agentUpgradePendingHeader, "1")
	}
	WriteJSON(w, 200, out)
}
