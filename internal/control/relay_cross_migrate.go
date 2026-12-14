package control

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Moving rules to another route (POST /api/admin/routes/{id}/migrate-rules)
// runs in two phases, so a member never loses service before holding a
// working configuration for the new route:
//
//  1. Accept: each rule gets a new rule on the target route, built for the
//     same approved target and credentials. The source keeps running.
//  2. Once the new rule runs and its configuration may be downloaded, the
//     source is kept for a grace period, then revoked: at its end, when an
//     administrator finalizes, or when the member says they switched.
//
// Rules behind a customer front are skipped: their front would need
// redeploying to a new port before the source could stop.

// relayCrossMigrationItem is one rule in a batch report.
type relayCrossMigrationItem struct {
	RuleID       string `json:"ruleId"`
	TargetRuleID string `json:"targetRuleId,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// relayCrossMigrationReport sorts a batch's rules by where they stand.
type relayCrossMigrationReport struct {
	MigrationID string                    `json:"migrationId"`
	Accepted    []relayCrossMigrationItem `json:"accepted"`
	Ready       []relayCrossMigrationItem `json:"ready"`
	Completed   []relayCrossMigrationItem `json:"completed"`
	Skipped     []relayCrossMigrationItem `json:"skipped"`
	Failed      []relayCrossMigrationItem `json:"failed"`
}

func newRelayCrossMigrationReport(id string) relayCrossMigrationReport {
	empty := []relayCrossMigrationItem{}
	return relayCrossMigrationReport{MigrationID: id, Accepted: empty, Ready: slices.Clone(empty), Completed: slices.Clone(empty), Skipped: slices.Clone(empty), Failed: slices.Clone(empty)}
}

// Transaction-local pointers keep later lookups current after a state change.
type relayRuleIndex struct {
	rules []UserRule
	byID  map[string]*UserRule
}

func newRelayRuleIndex(s *State) *relayRuleIndex {
	rules := ListDocs[UserRule](s, "user_rules")
	idx := &relayRuleIndex{rules: rules, byID: make(map[string]*UserRule, len(rules))}
	for i := range rules {
		idx.byID[rules[i].ID] = &rules[i]
	}
	return idx
}

func saveCrossRule(s *State, r *UserRule) error {
	return SaveDoc(s, "user_rules", r.UserID+":"+r.RouteID, r)
}

func relayCrossPair(source, target *UserRule) bool {
	return source != nil && target != nil && source.UserID == target.UserID && source.CrossMigrationID != "" && target.CrossMigrationID == source.CrossMigrationID && source.MigratedToRuleID == target.ID && target.MigratedFromRuleID == source.ID
}

// A historical success does not establish that a member can switch now.
func relayCrossMigrationTargetUsable(s *State, source, target *UserRule, now int64) bool {
	if !relayCrossPair(source, target) || source.State == "revoking" || (target.State != "active" && target.State != "pending") || target.SealedConfig == "" || len(target.Segments) == 0 || relayRecoveryRequired(s, *source) || relayRecoveryRequired(s, *target) || target.ReconcileState == "config_error" || target.FrontReprovisionNeeded || target.FrontOp != nil {
		return false
	}
	if !relayMigrationVerified(target, relayVerifySettings(s)) {
		return false
	}
	route, ok := LoadDoc[Route](s, "routes", target.RouteID)
	if !ok || target.EntitlementVersion != entitlementVersion(s, target.UserID) {
		return false
	}
	rate := relayRate(s.Users[target.UserID], route)
	// segments: active-only (only the current download path must be serving)
	for _, seg := range target.Segments {
		if seg.Runtime.Version != target.Version || seg.Runtime.RateMbps != rate || !relaySegmentReady(s, seg, now) || seg.FirewallStatus == "error" || seg.FirewallStatus == "pending" || seg.ConfigError {
			return false
		}
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
		if action, _ := relayV2DesiredForRoute(s, agent, route, true, *target, now); action != "upsert" {
			return false
		}
	}
	return true
}

func relayCrossMigrationStatus(s *State, report *relayCrossMigrationReport, source, target *UserRule, now int64) {
	item := relayCrossMigrationItem{RuleID: source.ID, TargetRuleID: source.MigratedToRuleID}
	switch {
	case source.State == "revoking":
		report.Completed = append(report.Completed, item)
	case !relayCrossPair(source, target) || target.State == "revoking":
		item.Reason = "目标规则已撤销或迁移关系已解除"
		report.Failed = append(report.Failed, item)
	case target.DownloadReadyAt > 0 && relayCrossMigrationTargetUsable(s, source, target, now):
		report.Ready = append(report.Ready, item)
	default:
		report.Accepted = append(report.Accepted, item)
	}
}

func (a *App) relayMigrateRules(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		TargetRouteID string   `json:"targetRouteId"`
		MigrationID   string   `json:"migrationId"`
		RuleIDs       []string `json:"ruleIds,omitempty"`
		GraceHours    *int     `json:"graceHours,omitempty"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	if err := commerceReqID(in.MigrationID); err != nil {
		commerceError(w, 400, errors.New("migrationId 必须为 8–128 个字符"))
		return
	}
	grace := relayEntryGraceDefault
	if in.GraceHours != nil {
		grace = min(max(*in.GraceHours, 0), relayEntryGraceMax)
	}
	sourceID := r.PathValue("id")
	report := newRelayCrossMigrationReport(in.MigrationID)
	now := time.Now().UnixMilli()
	slices.Sort(in.RuleIDs)
	batch := RelayCrossMigrationBatch{ID: in.MigrationID, SourceRouteID: sourceID, TargetRouteID: in.TargetRouteID, GraceHours: grace, RuleIDs: slices.Compact(in.RuleIDs), CreatedAt: now}
	err = a.Store.Update(func(s *State) error {
		idx := newRelayRuleIndex(s)
		if replay, err := batch.replay(s, idx); err != nil {
			return err
		} else if replay {
			report = batch.report(s, idx, now)
			return nil
		}
		if boolSetting(s, "maintenance") {
			return errors.New("站点维护期间暂停迁移规则")
		}
		if _, ok := LoadDoc[Route](s, "routes", sourceID); !ok {
			return errors.New("源线路不存在")
		}
		target, ok := LoadDoc[Route](s, "routes", in.TargetRouteID)
		if !ok || in.TargetRouteID == sourceID {
			return errors.New("目标线路不存在或与源线路相同")
		}
		if err := normalizeRelayRoute(s, &target); err != nil {
			return err
		}
		if err := relayValidateRoute(s, target); err != nil {
			return err
		}
		requireFront, online := relayEffective(s, target)
		switch {
		case !target.Enabled:
			return errors.New("目标线路未启用")
		case target.AdmissionsClosed:
			return errors.New("目标线路已停止接纳新配置，请先开放接纳后再迁移")
		case requireFront:
			return errors.New("目标线路要求自备前置机，批量迁移暂不支持")
		case !online:
			return errors.New("目标线路有离线节点，请稍后再迁移")
		case !relayRouteSocksGuardReady(s, target):
			return errors.New("目标线路含旧版节点，尚未确认默认 SOCKS 屏蔽，请先升级")
		}
		for _, id := range relayRouteAgents(target) {
			agent, found := LoadDoc[RelayAgent](s, "relay_agents", id)
			if !found || relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded {
				return errors.New("目标线路的节点需要恢复核对或计量已降级")
			}
		}
		var sources []UserRule
		for _, rule := range idx.rules {
			_, selected := slices.BinarySearch(batch.RuleIDs, rule.ID)
			if rule.RouteID == sourceID && (len(batch.RuleIDs) == 0 || selected) {
				sources = append(sources, rule)
			}
		}
		sort.Slice(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })
		accepted := 0
		resources := newRelayBuildBatch()
		for _, source := range sources {
			skip := func(reason string) {
				report.Skipped = append(report.Skipped, relayCrossMigrationItem{RuleID: source.ID, Reason: reason})
			}
			switch {
			case source.State == "paused":
				skip("paused")
				continue
			case source.MigratedFromRuleID != "" && idx.byID[source.MigratedFromRuleID] != nil:
				skip("upstream_migrating")
				continue
			case source.MigratedToRuleID != "":
				skip("already_migrating")
				continue
			case source.HasFront || source.FrontOp != nil || source.State == "awaiting_front":
				skip("front_not_supported_in_batch")
				continue
			case source.State == "revoking" || source.State == "failed":
				skip("not_running")
				continue
			case source.Migration != nil:
				skip("migration_in_progress")
				continue
			case relayRecoveryRequired(s, source):
				skip("recovery_required")
				continue
			}
			user := s.Users[source.UserID]
			if !relayEntitled(user, now) {
				skip("not_entitled")
				continue
			}
			if !userCanUseRoute(user, target) {
				skip("level_insufficient")
				continue
			}
			if _, exists := LoadDoc[UserRule](s, "user_rules", source.UserID+":"+target.ID); exists {
				skip("target_exists")
				continue
			}
			built, err := a.relayBuildCrossMigrationRule(s, user, target, source, in.MigrationID, now, resources)
			if err != nil {
				report.Failed = append(report.Failed, relayCrossMigrationItem{RuleID: source.ID, Reason: err.Error()})
				continue
			}
			built.MigratedFromRuleID, built.CrossMigrationID, built.SourceGraceHours = source.ID, in.MigrationID, grace
			// A former destination can become a source after the upstream
			// is archived. Its previous readiness must not start the next grace.
			source.MigratedFromRuleID, source.DownloadReadyAt, source.SourceGraceUntil = "", 0, 0
			source.MigratedToRuleID, source.CrossMigrationID, source.SourceGraceHours = built.ID, in.MigrationID, grace
			if err := SaveDoc(s, "user_rules", built.UserID+":"+built.RouteID, built); err != nil {
				return err
			}
			if err := SaveDoc(s, "user_rules", source.UserID+":"+source.RouteID, source); err != nil {
				return err
			}
			report.Accepted = append(report.Accepted, relayCrossMigrationItem{RuleID: source.ID, TargetRuleID: built.ID})
			accepted++
		}
		batch.Items, batch.Skipped, batch.Failed = report.Accepted, report.Skipped, report.Failed
		if err := batch.save(s, idx); err != nil {
			return err
		}
		if accepted == 0 {
			return nil
		}
		return commerceAuditNote(s, admin.ID, "relay_route.migrate_rules", sourceID, fmt.Sprintf("%s → %s：%d 条（%s）", sourceID, target.ID, accepted, in.MigrationID))
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, report)
}

// relayBuildCrossMigrationRule builds the target rule for source: the same
// approved target, taken from the source's exit (never from its sealed
// configuration, which names the old entry), and the same credentials.
func (a *App) relayBuildCrossMigrationRule(s *State, user *User, target Route, source UserRule, migrationID string, now int64, resources *relayBuildBatch) (UserRule, error) {
	if source.SealedConfig == "" {
		return UserRule{}, errors.New("源规则没有可迁移的配置")
	}
	addresses := relayVerifyTargets(source)
	if len(addresses) == 0 {
		return UserRule{}, errors.New("源规则没有可用的已核准目标")
	}
	for _, agent := range ListDocs[RelayAgent](s, "relay_agents") {
		for _, address := range addresses {
			host, _, _ := net.SplitHostPort(address)
			if relayNodeHasAddress(agent, host) {
				return UserRule{}, errors.New("目标指向本站托管中转节点")
			}
		}
	}
	raw, err := a.Open(source.SealedConfig)
	if err != nil {
		return UserRule{}, err
	}
	defer clear(raw)
	udp := source.UDP != "" && relayVerifySettings(s).Donation != "off" && relayAgentsCapable(s, relayRouteAgents(target), relayruntime.UDPForwardCapability)
	built, err := a.relayBuildRule(s, user, target, relayRuleSpec{Batch: resources, TargetHash: source.TargetHash, TargetHost: source.TargetHost, TargetPort: source.TargetPort, TargetAddresses: addresses, RequestID: "migration:" + migrationID, Config: raw, UDPEligible: udp}, now)
	if err != nil {
		return UserRule{}, err
	}
	if check := source.Verify; check != nil && check.State == "exempt" && built.Verify != nil {
		// An administrator's exemption is about the target, which moves
		// unchanged: the new rule keeps it instead of being checked again.
		built.Verify = &RuleVerify{State: "exempt", ExemptReason: check.ExemptReason}
	}
	return built, nil
}

// Start the grace period and retire the source using the same readiness
// check. A temporary outage does not erase the original deadline.
func relayAdvanceCrossMigrations(s *State, now int64) error {
	idx := newRelayRuleIndex(s)
	for i := range idx.rules {
		source := &idx.rules[i]
		if source.MigratedToRuleID == "" || source.State == "revoking" {
			continue
		}
		target := idx.byID[source.MigratedToRuleID]
		if !relayCrossPair(source, target) || target.State == "revoking" {
			if relayRecoveryRequired(s, *source) {
				continue
			}
			source.MigratedToRuleID, source.CrossMigrationID, source.SourceGraceHours, source.SourceGraceUntil, source.DownloadReadyAt = "", "", 0, 0, 0
		} else {
			if source.SourceGraceUntil > now && target.DownloadReadyAt > 0 {
				continue
			}
			if !relayCrossMigrationTargetUsable(s, source, target, now) {
				continue
			}
			if target.DownloadReadyAt == 0 || source.SourceGraceUntil == 0 {
				target.DownloadReadyAt, source.DownloadReadyAt = now, now
				source.SourceGraceUntil = now + int64(source.SourceGraceHours)*3600000
				if err := saveCrossRule(s, target); err != nil {
					return err
				}
			}
			if source.SourceGraceUntil <= now {
				relayRevoke(source, now, true)
			}
		}
		if err := saveCrossRule(s, source); err != nil {
			return err
		}
	}
	return nil
}

// relayFinalizeCrossMigration revokes a migrated source now, once its target
// is downloadable. rule may be the source or the target.
func relayFinalizeCrossMigration(s *State, rule UserRule, now int64) (UserRule, error) {
	idx := newRelayRuleIndex(s)
	source := idx.byID[rule.ID]
	if rule.MigratedToRuleID == "" {
		source = idx.byID[rule.MigratedFromRuleID]
		if !relayCrossPair(source, &rule) {
			return UserRule{}, errors.New("此规则没有进行中的线路迁移")
		}
	}
	if source == nil || source.MigratedToRuleID == "" {
		return UserRule{}, errors.New("此规则没有进行中的线路迁移")
	}
	if source.State == "revoking" {
		return *source, nil
	}
	target := idx.byID[source.MigratedToRuleID]
	if target == nil || target.DownloadReadyAt == 0 || !relayCrossMigrationTargetUsable(s, source, target, now) {
		return UserRule{}, errors.New("新线路尚未就绪、已撤销或当前不可用，或有规则正在恢复核对，无法停用旧线路")
	}
	relayRevoke(source, now, true)
	return *source, saveCrossRule(s, source)
}

func (a *App) relayFinalizeMigrationAdmin(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	err = a.Store.Update(func(s *State) error {
		_, rule, ok := relayRequestRule(s, r, admin, true)
		if !ok {
			return errors.New("规则不存在")
		}
		source, err := relayFinalizeCrossMigration(s, rule, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		return commerceAudit(s, admin.ID, "relay_rule.migration.finalize", source.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true, "message": "旧线路已停用，撤销确认后释放端口"})
}

// relayFinalizeMigrationUser is the member's "I switched, stop the old line",
// on either route of the migration.
func (a *App) relayFinalizeMigrationUser(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	err = a.Store.Update(func(s *State) error {
		_, rule, ok := relayRequestRule(s, r, u, false)
		if !ok {
			return errors.New("此线路尚未配置")
		}
		source, err := relayFinalizeCrossMigration(s, rule, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		return commerceAudit(s, u.ID, "relay_rule.migration.finalize", source.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true, "message": "旧线路已停用"})
}
