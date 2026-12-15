package control

import (
	"errors"
	"slices"
)

func liveUpgradeBatch(b AgentUpgradeBatch) bool { return b.Status == "running" || b.Status == "paused" }
func upgradePreventsRemoval(s *State, role, id string, now int64) bool {
	if agentHasBlockingUpgrade(s, role, id, now) {
		return true
	}
	for _, b := range ListDocs[AgentUpgradeBatch](s, agentUpgradeBatchCollection) {
		if b.Role == role && liveUpgradeBatch(b) && (b.CurrentAgentID == id || b.FailedAgentID == id || slices.Contains(b.Queue, id)) {
			return true
		}
	}
	return false
}

// Only an explicit administrator confirmation may account for a member
// repaired outside its batch. Unknown results still need reconciliation.
func batchMemberAtTarget(s *State, b AgentUpgradeBatch, now int64) bool {
	id := b.FailedAgentID
	if id == "" || agentHasBlockingUpgrade(s, b.Role, id, now) {
		return false
	}
	if b.Role == "executor" {
		v, ok := LoadDoc[ExecutorRecord](s, "executors", id)
		return ok && v.ID == id && (v.Status == "active" || v.Status == "draining") && v.Version == b.TargetVersion && v.LastSeenAt <= now && now-v.LastSeenAt < 90000
	}
	v, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
	return b.Role == "relay" && ok && v.ID == id && v.Enabled && !v.Archived && !v.AccountingDegraded && !relayAgentRecoveryRequired(s, v) && v.Version == b.TargetVersion && v.LastSeen <= now && now-v.LastSeen < relayLeaseMS
}

func (a *App) checkBatchAdvance(s *State, role, id, target string) error {
	if !loadAgentUpgradeSettings(s).BatchEnabled {
		return errors.New("批量升级已关闭，请检查升级设置")
	}
	version, ok := a.agentUpgradeTargetVersion()
	if !ok || version != target {
		return errors.New("面板目标版本已变化，请取消原批次并重新核对")
	}
	if boolSetting(s, "maintenance") || backupPauseGatePresent(s) || backupOperationPending(s) {
		return errors.New("维护或备份期间不能推进批量升级")
	}
	for _, b := range ListDocs[AgentUpgradeBatch](s, agentUpgradeBatchCollection) {
		if b.ID != id && b.Role == role && liveUpgradeBatch(b) {
			return errors.New("同角色存在其他未结束批次，请先核对并取消多余批次")
		}
	}
	return nil
}
func checkRestoreUpgrades(s *State, now int64) error {
	for _, raw := range s.Docs[agentUpgradeCollection] {
		var u AgentUpgradeRecord
		if !backupPauseDecode(raw, &u) || agentUpgradeBlockingState(evaluateUpgradeTimeoutCopy(u, now).State) {
			return errors.New("存在正在升级或待核实的节点，请先核对")
		}
	}
	for _, raw := range s.Docs[agentUpgradeBatchCollection] {
		var b AgentUpgradeBatch
		if !backupPauseDecode(raw, &b) || liveUpgradeBatch(b) {
			return errors.New("请先完成或取消未结束的升级批次")
		}
	}
	return nil
}
func quarantineRestoredUpgrades(s *State, now int64) error {
	for key, raw := range s.Docs[agentUpgradeCollection] {
		var u AgentUpgradeRecord
		if !backupPauseDecode(raw, &u) {
			return errors.New("升级记录损坏")
		}
		if !agentUpgradeBlockingState(u.State) {
			continue
		}
		u.Phase = "restore_isolated"
		u.UpdatedAt = now
		if u.State == "queued" {
			u.State = "cancelled"
			u.FinishedAt = now
			u.Message = "旧站未领取的升级已取消"
		} else {
			u.State = "timeout_unknown"
			u.Message = "灾备导入的升级状态待人工核实，未重新派发"
		}
		if err := SaveDoc(s, agentUpgradeCollection, key, u); err != nil {
			return err
		}
	}
	for key, raw := range s.Docs[agentUpgradeBatchCollection] {
		var b AgentUpgradeBatch
		if !backupPauseDecode(raw, &b) {
			return errors.New("批量升级记录损坏")
		}
		if !liveUpgradeBatch(b) {
			continue
		}
		b.Status = "cancelled"
		b.PauseReason = "灾备导入后隔离旧批次"
		b.UpdatedAt = now
		if err := SaveDoc(s, agentUpgradeBatchCollection, key, b); err != nil {
			return err
		}
	}
	return nil
}
