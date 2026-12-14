package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"
)

// Restore uses an allowlist, never a list of known financial tables. Newly added
// collections stay current until their ownership and references are reviewed.
var safeRestoreCollections = []string{"articles", "attachments", "routes", "relay_agents", "executors"}
var preservedCommerceSettings = []string{"paidCreate", "planSale", "cards", "paywx", "payali", "purchaseRequireVerifiedEmail"}

type RestoreDifference struct {
	Collection string `json:"collection"`
	Current    int    `json:"current"`
	Snapshot   int    `json:"snapshot"`
	Added      int    `json:"added"`
	Changed    int    `json:"changed"`
	Removed    int    `json:"removed"`
}
type RestorePreflight struct {
	CurrentSHA256        string              `json:"currentSha256"`
	CurrentUsers         int                 `json:"currentUsers"`
	Differences          []RestoreDifference `json:"differences"`
	PreservedCollections []string            `json:"preservedCollections"`
	PreservedRoutes      []string            `json:"preservedRoutes"`
	PreservedNodes       []string            `json:"preservedNodes"`
	Blockers             []string            `json:"blockers"`
	SettingKeys          []string            `json:"settingKeys"`
	RecoveryRequired     bool                `json:"recoveryRequired"`
	RecoveryRules        []string            `json:"recoveryRules"`
	Warnings             []string            `json:"warnings"`
}

func cloneState(s *State) (*State, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var result State
	err = json.Unmarshal(raw, &result)
	return &result, err
}

// A heartbeat can arrive between preview and restore on any path. Keep
// topology, generation and stop proof on retiring and prepared segments.
func stripRestoreHeartbeats(raw any) {
	segments, _ := raw.([]any)
	for _, item := range segments {
		segment, _ := item.(map[string]any)
		for _, key := range []string{"ackAt", "lastLease", "runtimeObservedAt"} {
			delete(segment, key)
		}
	}
}

func restoreScopeFingerprint(s *State) (string, error) {
	// Money/traffic may continue to arrive during maintenance. We merge the latest
	// complete current state inside the write transaction rather than rejecting it.
	scope := map[string]any{"settings": s.Settings}
	for _, name := range append(append([]string{}, safeRestoreCollections...), "user_rules") {
		documents := map[string]any{}
		for id, raw := range s.Docs[name] {
			var document map[string]any
			if err := json.Unmarshal(raw, &document); err != nil {
				return "", errors.New("预检范围中存在无效数据")
			}
			switch name {
			case "relay_agents":
				for _, key := range []string{"lastSeen", "online", "version", "controlStatus", "accountingDegraded"} {
					delete(document, key)
				}
				agent, _ := LoadDoc[RelayAgent](s, "relay_agents", id)
				if !restoreAgentNeedsRecovery(s, agent) {
					delete(document, "bootId")
				}
			case "executors":
				for _, key := range []string{"lastSeenAt", "lastIP", "ip", "online", "version"} {
					delete(document, key)
				}
			case "user_rules":
				// Acknowledgements, leases and cumulative meters are not a topology
				// edit. Rule identity/version and configured target remain bound.
				delete(document, "trafficBytes")
				delete(document, "inputBytes")
				delete(document, "outputBytes")
				delete(document, "trafficEntitlementVersion")
				stripRestoreHeartbeats(document["segments"])
				stripRestoreHeartbeats(document["retiringSegments"])
				migration, _ := document["migration"].(map[string]any)
				stripRestoreHeartbeats(migration["pendingSegments"])
				rule, _ := LoadDoc[UserRule](s, "user_rules", id)
				if restoreRuleNeedsRecovery(s, rule) {
					if segments, ok := document["segments"].([]any); ok {
						for _, rawSegment := range segments {
							if segment, ok := rawSegment.(map[string]any); ok {
								for _, key := range []string{"ackState", "appliedGeneration", "stopConfirmed", "everReady", "runtimeState"} {
									delete(segment, key)
								}
							}
						}
					}
				} else {
					delete(document, "segments")
				}
			}
			documents[id] = document
		}
		scope[name] = documents
	}
	scope["relay_v2_control"] = s.Docs["relay_v2_control"]
	raw, err := json.Marshal(scope)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

func validateRestoreIdle(s *State) error {
	if err := checkRestoreUpgrades(s, time.Now().UnixMilli()); err != nil {
		return err
	}
	if backupPauseGatePresent(s) {
		return ErrBackupPauseActive
	}
	if backupOperationPending(s) {
		return errors.New("存在进行中或未核实结束的备份操作，不能通过恢复清除活动标记")
	}
	if !boolSetting(s, "maintenance") {
		return errors.New("请先开启维护模式，然后重新预检")
	}
	for _, operation := range ListDocs[taskOperation](s, "task_operations") {
		if operationBusy(operation) {
			return errors.New("存在未结束或待核对的 VPS 操作，请先核对任务记录")
		}
	}
	for _, raw := range s.Docs["tasks"] {
		var task map[string]any
		if json.Unmarshal(raw, &task) != nil {
			return errors.New("当前任务记录无效，不能安全恢复")
		}
		if task["state"] == "running" || task["state"] == "queued" {
			return errors.New("存在未结束的任务")
		}
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		for _, segment := range relayRuleAllSegments(rule) {
			if !restoreSegmentMayKeepLast(s, segment) && segment.LastLease > time.Now().UnixMilli() {
				return errors.New("请先暂停全部本站中转并等待租约失效")
			}
		}
	}
	return nil
}

func mergeSafeRestore(current, snapshot *State) (*State, RestorePreflight, error) {
	report := RestorePreflight{CurrentUsers: len(current.Users), Differences: []RestoreDifference{}, PreservedCollections: []string{}, PreservedRoutes: []string{}, PreservedNodes: []string{}, Blockers: []string{}, RecoveryRules: []string{}, Warnings: []string{}}
	merged, err := cloneState(current)
	if err != nil {
		return nil, report, err
	}
	report.CurrentSHA256, err = restoreScopeFingerprint(current)
	if err != nil {
		return nil, report, err
	}
	copySnapshot, err := cloneState(snapshot)
	if err != nil {
		return nil, report, err
	}
	merged.Settings = copySnapshot.Settings
	for _, key := range preservedCommerceSettings {
		delete(merged.Settings, key)
		if value, ok := current.Settings[key]; ok {
			merged.Settings[key] = value
		}
	}
	settingNames := map[string]bool{}
	for key := range current.Settings {
		settingNames[key] = true
	}
	for key := range merged.Settings {
		settingNames[key] = true
	}
	report.SettingKeys = []string{}
	for key := range settingNames {
		if !reflect.DeepEqual(current.Settings[key], merged.Settings[key]) {
			report.SettingKeys = append(report.SettingKeys, key)
		}
	}
	sort.Strings(report.SettingKeys)
	allowed := map[string]bool{}
	for _, name := range safeRestoreCollections {
		allowed[name] = true
		merged.Docs[name] = copySnapshot.Docs[name]
		if merged.Docs[name] == nil {
			merged.Docs[name] = map[string]json.RawMessage{}
		}
	}
	// Existing per-user configurations and their metering cannot be rewound.
	// Keep their route topology even if the backup predates or differs from it.
	protectedRoutes, protectedNodes := map[string]bool{}, map[string]bool{}
	protectNode := func(id string) error {
		if id == "" {
			return nil
		}
		node, ok := current.Docs["relay_agents"][id]
		if !ok {
			return errors.New("当前中转资源引用的节点不存在，请先修复关联")
		}
		if !reflect.DeepEqual(node, merged.Docs["relay_agents"][id]) {
			protectedNodes[id] = true
		}
		merged.Docs["relay_agents"][id] = node
		return nil
	}
	for _, rule := range ListDocs[UserRule](current, "user_rules") {
		route, ok := LoadDoc[Route](current, "routes", rule.RouteID)
		if !ok {
			return nil, report, fmt.Errorf("当前用户规则 %s 引用的线路不存在，请先修复关联", rule.ID)
		}
		if !reflect.DeepEqual(current.Docs["routes"][route.ID], merged.Docs["routes"][route.ID]) {
			protectedRoutes[route.ID] = true
		}
		merged.Docs["routes"][route.ID] = current.Docs["routes"][route.ID]
		for _, id := range relayRouteAgents(route) {
			if err := protectNode(id); err != nil {
				return nil, report, err
			}
		}
		// A kept segment may still belong to a previous route topology.
		for _, segment := range relayRuleAllSegments(rule) {
			if err := protectNode(segment.AgentID); err != nil {
				return nil, report, err
			}
		}
	}
	for _, agent := range ListDocs[RelayAgent](current, "relay_agents") {
		if restoreAgentNeedsRecovery(current, agent) {
			if err := protectNode(agent.ID); err != nil {
				return nil, report, err
			}
		}
	}
	// A snapshot may refer to a current node that was not in its backup manifest.
	for _, route := range ListDocs[Route](merged, "routes") {
		for _, id := range relayRouteAgents(route) {
			if id == "" {
				continue
			}
			if _, ok := merged.Docs["relay_agents"][id]; !ok {
				if node, found := current.Docs["relay_agents"][id]; found {
					merged.Docs["relay_agents"][id] = node
					protectedNodes[id] = true
				}
			}
		}
	}
	// Preserve executor identity references in current audit/task history.
	for id, raw := range current.Docs["executors"] {
		if _, ok := merged.Docs["executors"][id]; !ok {
			merged.Docs["executors"][id] = raw
		}
	}
	for id := range protectedRoutes {
		report.PreservedRoutes = append(report.PreservedRoutes, id)
	}
	for id := range protectedNodes {
		report.PreservedNodes = append(report.PreservedNodes, id)
	}
	sort.Strings(report.PreservedRoutes)
	sort.Strings(report.PreservedNodes)
	for name := range current.Docs {
		if !allowed[name] {
			report.PreservedCollections = append(report.PreservedCollections, name)
		}
	}
	sort.Strings(report.PreservedCollections)
	for _, name := range safeRestoreCollections {
		diff := RestoreDifference{Collection: name, Current: len(current.Docs[name]), Snapshot: len(snapshot.Docs[name])}
		for id, raw := range merged.Docs[name] {
			previous, found := current.Docs[name][id]
			if !found {
				diff.Added++
			} else if !reflect.DeepEqual(raw, previous) {
				diff.Changed++
			}
		}
		for id := range current.Docs[name] {
			if _, found := merged.Docs[name][id]; !found {
				diff.Removed++
			}
		}
		report.Differences = append(report.Differences, diff)
	}
	if _, err := relayRetirementNow(merged); err != nil {
		return nil, report, err
	}
	if err := validateRestoreReferences(merged); err != nil {
		return nil, report, err
	}
	// Include recovered node definitions too: a deleted keep_last node may be
	// absent from today's database but still hold old processes on its VPS.
	report.RecoveryRequired = restoreRelayNeedsRecovery(merged)
	for _, rule := range ListDocs[UserRule](merged, "user_rules") {
		if restoreRuleNeedsRecovery(merged, rule) {
			report.RecoveryRules = append(report.RecoveryRules, rule.ID)
		}
	}
	sort.Strings(report.RecoveryRules)
	if report.RecoveryRequired {
		report.Warnings = append(report.Warnings, "离线保留节点可能仍在中转；恢复将保留资源并进入 recovery_required，撤销管理凭据不代表业务已停止。当前未提供受信无损接管，不能直接重新部署或释放端口。")
	}
	return merged, report, nil
}

func validateRestoreReferences(s *State) error {
	for id, raw := range s.Docs["routes"] {
		var route Route
		if json.Unmarshal(raw, &route) != nil || id != route.ID {
			return errors.New("备份线路数据无效")
		}
		for _, node := range relayRouteAgents(route) {
			if node != "" {
				if _, ok := LoadDoc[RelayAgent](s, "relay_agents", node); !ok {
					return fmt.Errorf("线路 %s 缺少节点 %s；请使用包含节点定义的备份", id, node)
				}
			}
		}
	}
	for id, raw := range s.Docs["relay_agents"] {
		var agent RelayAgent
		if json.Unmarshal(raw, &agent) != nil || agent.ID != id {
			return errors.New("备份节点数据无效")
		}
	}
	for id, raw := range s.Docs["user_rules"] {
		var rule UserRule
		if json.Unmarshal(raw, &rule) != nil || rule.ID == "" || rule.UserID == "" || id != rule.UserID+":"+rule.RouteID {
			return errors.New("用户中转身份关联无效")
		}
		if _, ok := LoadDoc[Route](s, "routes", rule.RouteID); !ok {
			return errors.New("用户中转引用的线路不存在")
		}
		for _, segment := range relayRuleAllSegments(rule) {
			if segment.AgentID != "" {
				if _, ok := LoadDoc[RelayAgent](s, "relay_agents", segment.AgentID); !ok {
					return errors.New("用户中转保留资源引用的节点不存在")
				}
			}
		}
	}
	for id, raw := range s.Docs["articles"] {
		var article Article
		if json.Unmarshal(raw, &article) != nil || article.ID != id {
			return errors.New("备份文章数据无效")
		}
		for _, attachment := range article.Attachments {
			object, ok := LoadDoc[attachmentObject](s, "attachments", attachment.ID)
			if !ok || object.ArticleID != id || object.Metadata != attachment || len(object.Bytes) != attachment.Size {
				return errors.New("备份文章附件关联或大小不一致")
			}
		}
	}
	for id, raw := range s.Docs["attachments"] {
		var object attachmentObject
		// A backup always carries bodies inline (see inlineAttachmentDocs).
		if json.Unmarshal(raw, &object) != nil || object.Metadata.ID != id || object.Metadata.Size != len(object.Bytes) || object.StoredInTable {
			return errors.New("备份附件数据无效")
		}
		article, ok := LoadDoc[Article](s, "articles", object.ArticleID)
		found := false
		for _, meta := range article.Attachments {
			if meta.ID == id {
				found = true
			}
		}
		if !ok || !found {
			return errors.New("备份含有无文章引用的附件")
		}
	}
	return nil
}

func isolateRestoredState(s *State, disaster bool) error {
	if disaster {
		if err := quarantineRestoredUpgrades(s, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	// A snapshot's local orchestration gate is not ownership of the new site.
	// Relay recovery isolation below is separate and must remain in force.
	delete(s.Docs, backupPauseCollection)
	delete(s.Docs, "backup_operations")
	s.Sessions = map[string]*Session{}
	s.Settings["maintenance"] = true
	delete(s.Docs, "email_challenges")
	delete(s.Docs, "executor_agents")
	// Backups hold no relay-code SSH, so no restored code may stay usable.
	if _, err := endOwnerRelayCodes(s, "", "restore", "system", time.Now()); err != nil {
		return err
	}
	if err := prepareRestoredRelay(s, time.Now().UnixMilli(), disaster); err != nil {
		return err
	}
	for _, agent := range ListDocs[RelayAgent](s, "relay_agents") {
		agent.RestoreFrozen = agent.RestoreFrozen || agent.Enabled
		agent.Enabled, agent.Online = false, false
		agent.TokenHash, agent.EnrollmentHash = "", ""
		clearRelayEnrollmentRetry(&agent)
		if agent.ReconcileState != "recovery_required" {
			agent.BootID = ""
		} else {
			// Keep the last installation/instance identity as evidence only;
			// retaining it does not retain an authentication credential.
			agent.ControlStatus = "auth_error"
		}
		agent.EnrollmentExpires, agent.LastSeen = 0, 0
		if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
			return err
		}
	}
	for id, raw := range s.Docs["executors"] {
		var agent map[string]any
		if json.Unmarshal(raw, &agent) != nil {
			return errors.New("执行机定义无效")
		}
		agent["tokenHash"], agent["status"], agent["lastSeenAt"] = "", "disabled", 0
		if err := SaveDoc(s, "executors", id, agent); err != nil {
			return err
		}
	}
	for key, raw := range s.Docs["tasks"] {
		var task Task
		if json.Unmarshal(raw, &task) != nil {
			return errors.New("任务记录无效")
		}
		op, exists := LoadDoc[taskOperation](s, "task_operations", key)
		uncertain := task.State == "running" || task.State == "unknown" || task.State == "executed" || task.State == "interrupted"
		if exists || uncertain || task.State == "queued" {
			if !exists {
				op = taskOperation{ID: key, Hosts: []string{taskHost(task.Host)}, Status: "resolved"}
				op.Request.Kind = task.Kind
			}
			// Restoring a snapshot never grants an old executor permission to
			// report into the new site, even after that executor is re-enrolled.
			op.LeaseHash, op.Receipt = "", ""
			if op.Status == "queued" {
				op.Status = "resolved"
			} else if (exists && op.Status != "resolved") || (!exists && uncertain && !readOnlyTaskKind(task.Kind)) {
				op.Status = "review"
			}
			// A read-only check changed nothing on a server, so an
			// interrupted one needs no review. Holding it in review blocked
			// pause-backups and TLS rotation after restoring a snapshot taken
			// during a relay check or mirror probe.
			if readOnlyTaskKind(task.Kind) {
				op.Status = "resolved"
			}
			task.NeedsReview = operationBusy(op)
			if task.NeedsReview {
				op.Status = "review"
				task.NextStep = "请在 VPS 控制台确认原操作已经结束，再从任务详情解除占用"
			}
			if task.State == "running" || task.State == "queued" {
				task.State, task.Message = "interrupted", "备份恢复后任务不自动重放"
			}
			if err := SaveDoc(s, "task_operations", key, op); err != nil {
				return err
			}
			if err := SaveDoc(s, "tasks", key, task); err != nil {
				return err
			}
		}
	}
	p, _ := LoadDoc[BackupPlan](s, "backup_plans", "default")
	p.Enabled = false
	if err := SaveDoc(s, "backup_plans", "default", p); err != nil {
		return err
	}
	if disaster {
		for _, key := range []string{"paidCreate", "planSale", "cards", "paywx", "payali"} {
			s.Settings[key] = false
		}
		for _, channel := range ListDocs[PaymentChannel](s, "payment_channels") {
			channel.Enabled = false
			if err := SaveDoc(s, "payment_channels", channel.ID, channel); err != nil {
				return err
			}
		}
		// Snapshot backup records refer to files on the old machine; keep their
		// history without presenting them as locally downloadable copies.
		for _, record := range ListDocs[BackupRecord](s, "backups") {
			if record.Targets == nil {
				record.Targets = map[string]string{}
			}
			record.Targets["local"], record.Status = "not_restored", "local_missing"
			if err := SaveDoc(s, "backups", record.ID, record); err != nil {
				return err
			}
		}
	}
	return nil
}
