package control

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Editing a route that has user rules. Every edit is first computed as an
// impact preview (relayApplyRouteEdit inside a discarded read transaction);
// one that disturbs running rules is saved only with confirmImpact and the
// preview's fingerprint, recomputed in the saving transaction, so a rule
// created or changed after the preview cannot be swept along unseen.

// relayImpact describes what saving an edit does to existing rules.
type relayImpact struct {
	ImpactLevel            string              `json:"impactLevel"`
	AffectedRuleCount      int                 `json:"affectedRuleCount"`
	FrontedRuleCount       int                 `json:"frontedRuleCount"`
	PausedByPolicyCount    int                 `json:"pausedByPolicyCount"`
	InPlaceRuleCount       int                 `json:"inPlaceRuleCount"`
	MigratingRuleCount     int                 `json:"migratingRuleCount"`
	RedownloadRuleCount    int                 `json:"redownloadRuleCount"`
	FrontRedeployRuleCount int                 `json:"frontRedeployRuleCount"`
	BillingRuleCount       int                 `json:"billingRuleCount"`
	MaxReconnects          int                 `json:"maxReconnects"`
	RetiringOfflineNodes   []string            `json:"retiringOfflineNodes"`
	EstimatedSeconds       int                 `json:"estimatedSeconds"`
	NodeCapacity           []relayNodeCapacity `json:"nodeCapacity"`
	Warnings               []string            `json:"warnings"`
	Blockers               []string            `json:"blockers"`
	RequiresConfirm        bool                `json:"requiresConfirm"`
	PreviewFingerprint     string              `json:"previewFingerprint"`
}

// relayNodeCapacity is one node's catalogue use: identities it holds, those
// this change adds, and the hard limit.
type relayNodeCapacity struct {
	AgentID string `json:"agentId"`
	Name    string `json:"name"`
	Used    int    `json:"used"`
	Planned int    `json:"planned"`
	Limit   int    `json:"limit"`
	Level   string `json:"level"`
}

func newRelayImpact() relayImpact {
	return relayImpact{ImpactLevel: "none", RetiringOfflineNodes: []string{}, NodeCapacity: []relayNodeCapacity{}, Warnings: []string{}, Blockers: []string{}}
}

var relayImpactOrder = []string{"none", "metadata", "reconnect", "migration", "redownload", "pause"}

func (impact *relayImpact) raise(level string) {
	if slices.Index(relayImpactOrder, level) > slices.Index(relayImpactOrder, impact.ImpactLevel) {
		impact.ImpactLevel = level
	}
}

func (impact *relayImpact) warn(message string) {
	if !slices.Contains(impact.Warnings, message) {
		impact.Warnings = append(impact.Warnings, message)
	}
}

// relayFingerprint binds a preview to what it was computed from: the
// subject's version, every rule it covers with its state and version, and
// every node involved with its addresses, accounting state and catalogue use.
func relayFingerprint(s *State, subject string, version int64, rules []UserRule, agentIDs []string, now int64, plan any) string {
	type ruleKey struct {
		ID, State, Recovery, MigrationID, Stage, Mode, Batch, FrontOp string
		Version                                                       int64
		HasFront, Entitled                                            bool
		Live                                                          []SegmentRef
		Level                                                         int
	}
	type nodeKey struct {
		ID                        string
		Addresses                 []string
		Degraded, Enabled, Online bool
		PortRanges                []PortRange
		Used                      int
	}
	keys := make([]ruleKey, 0, len(rules))
	for _, rule := range rules {
		key := ruleKey{ID: rule.ID, State: rule.State, Version: rule.Version, Recovery: rule.ReconcileState, Batch: rule.CrossMigrationID, HasFront: rule.HasFront}
		if user := s.Users[rule.UserID]; user != nil {
			key.Level, key.Entitled = user.Level, relayEntitled(user, now)
		}
		if m := rule.Migration; m != nil {
			key.MigrationID, key.Stage, key.Mode = m.ID, m.Stage, m.Mode
		}
		if op := rule.FrontOp; op != nil {
			key.FrontOp = op.ID
		}
		relayRuleEachLiveSegment(&rule, 0, func(seg *RelaySegment) { key.Live = append(key.Live, relaySegmentRefOf(rule, *seg)) })
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
	ids := slices.Clone(agentIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	nodes := make([]nodeKey, 0, len(ids))
	for _, id := range ids {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", id)
		nodes = append(nodes, nodeKey{ID: id, Addresses: relayNodeAddresses(agent), Degraded: agent.AccountingDegraded, Enabled: agent.Enabled, Online: agent.LastSeen > now-relayLeaseMS, PortRanges: agent.PortRanges, Used: relayAgentCatalogUsage(s, id)})
	}
	return recoveryDigest(struct {
		Subject string
		Version int64
		Rules   []ruleKey
		Nodes   []nodeKey
		Plan    any
	}{subject, version, keys, nodes, plan})
}

// relayTopologyComparable keeps the route fields that shape a rule's
// segments or its entry; the rest change no listener (relayApplyRouteEdit).
func relayTopologyComparable(r Route) Route {
	r.Name, r.Enabled, r.AdmissionsClosed, r.RateMbps = "", false, false, 0
	r.Version, r.Order, r.Online, r.Availability = 0, 0, false, ""
	r.LegacyEntryBillingRuleCount = 0
	r.AllowAnyFrontSource, r.AllowAnyHopSource = false, false
	r.LineInfo = nil
	r.Level, r.RequireFront = 0, false
	r.TrafficMode, r.TrafficMultiplierPermille = "", 0
	return r
}

// relayRouteEditOptions are the choices an administrator confirms.
type relayRouteEditOptions struct {
	ApplyBillingToExisting bool
	// CancelPendingMigration supersedes a rule's change that has not cut
	// over yet, instead of refusing the edit.
	CancelPendingMigration bool
	GraceHours             int
	ParallelProtocol       bool
	Now                    int64
}

// relayChangeGate refuses a change whose nodes cannot take it: a node that
// gets a new segment must be online, enabled, reconciled, with healthy
// accounting and the SOCKS guard (and UDP when the rule forwards it); a node
// whose running configuration changes must be reconciled with healthy
// accounting, and online when the change waits for it to switch.
func relayChangeGate(s *State, change relayRuleChange, now int64) error {
	for _, id := range change.NewAgents {
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		if !ok || !agent.Enabled || agent.LastSeen <= now-relayLeaseMS || relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded {
			return fmt.Errorf("节点「%s」须在线、启用、无需恢复核对且计量正常，才能接收新的中转段", relayAgentLabel(agent))
		}
		if !slices.Contains(agent.Capabilities, relayruntime.SocksGuardCapability) {
			return fmt.Errorf("节点「%s」为旧版程序，尚未确认默认 SOCKS 屏蔽，请先升级", relayAgentLabel(agent))
		}
		if change.Rule.UDP == "on" && !slices.Contains(agent.Capabilities, relayruntime.UDPForwardCapability) {
			return fmt.Errorf("节点「%s」不支持 UDP 中转，不能承接已开启 UDP 的规则", relayAgentLabel(agent))
		}
	}
	for _, id := range change.UpsertAgents {
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		if !ok || relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded {
			return fmt.Errorf("节点「%s」需要恢复核对或计量已降级，不能下发新的运行配置", relayAgentLabel(agent))
		}
		if change.Kind == "migration" && (!agent.Enabled || agent.LastSeen <= now-relayLeaseMS) {
			return fmt.Errorf("节点「%s」须在线并启用才能完成切流；可等待其恢复后再保存", relayAgentLabel(agent))
		}
	}
	return nil
}

// relayRecordChange adds one rule's planned change to the impact.
// relaySyncSeconds is how often a node exchanges commands with the panel;
// one exchange carries at most relayruntime.MaxV2Commands of them.
const relaySyncSeconds = 5

// relayCountChangeCommands adds, per node, the commands one rule's change
// issues: one for each segment it prepares, changes or retires.
func relayCountChangeCommands(change relayRuleChange, counts map[string]int) {
	for id, n := range change.NewDeploys {
		counts[id] += n
	}
	for _, id := range change.UpsertAgents {
		counts[id]++
	}
	m := change.Rule.Migration
	if change.Kind != "migration" || m == nil {
		return
	}
	// segments: active-only (the leaving segments are the running ones not kept)
	for _, seg := range change.Rule.Segments {
		if !slices.Contains(m.TargetOrder, relaySegmentRefOf(change.Rule, seg)) {
			counts[seg.AgentID]++
		}
	}
}

// relayEstimateSeconds is how long the busiest node needs to take every
// command, a batch per sync, once per stage: three for a migration
// (prepare, cut over, retire), one in place.
func relayEstimateSeconds(impact relayImpact, counts map[string]int) int {
	busiest := 0
	for _, n := range counts {
		busiest = max(busiest, n)
	}
	batches := max(1, (busiest+relayruntime.MaxV2Commands-1)/relayruntime.MaxV2Commands)
	switch {
	case impact.MigratingRuleCount > 0:
		return max(120, batches*relaySyncSeconds*3)
	case impact.InPlaceRuleCount > 0 || impact.BillingRuleCount > 0:
		return max(30, batches*relaySyncSeconds)
	}
	return 0
}

// relayScaleMigrationDeadlines gives each migration of one save time to get
// through the whole batch: three times the estimate, at least the default.
func relayScaleMigrationDeadlines(s *State, keys []string, estimateSeconds int) error {
	span := max(relayMigrationDeadlineMS, int64(estimateSeconds)*3*1000)
	if span == relayMigrationDeadlineMS {
		return nil
	}
	for _, key := range keys {
		rule, ok := LoadDoc[UserRule](s, "user_rules", key)
		if !ok || rule.Migration == nil {
			continue
		}
		rule.Migration.DeadlineMS = span
		rule.Migration.DeadlineAt = rule.Migration.StartedAt + span
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
	}
	return nil
}

func relayRecordChange(s *State, impact *relayImpact, change relayRuleChange, now int64) {
	switch change.Kind {
	case "in_place":
		impact.InPlaceRuleCount++
		impact.raise("reconnect")
		impact.MaxReconnects = max(impact.MaxReconnects, 1)
		if change.ProtocolSwitch {
			impact.warn("跳间协议原地切换（TCP⇄TLS）：上下游节点先后应用期间无法握手，存在短时中断窗口；建议在维护窗口进行，或在「在线变更选项」中勾选并行切换，下游先在新端口准备好再切流")
		}
	case "migration":
		impact.MigratingRuleCount++
		impact.raise("migration")
		reconnects := 1
		if change.ACLWidened > 0 {
			reconnects = 3
			impact.warn("插入或更换中间跳：保留的下游节点先放宽来源白名单、切流后再收紧，期间最多短时重连 3 次")
		}
		impact.MaxReconnects = max(impact.MaxReconnects, reconnects)
		// segments: active-only (the leaving segments are the running ones the change does not keep)
		for _, seg := range change.Rule.Segments {
			kept := false
			for _, ref := range change.Rule.Migration.TargetOrder {
				if relaySegmentRefOf(change.Rule, seg) == ref {
					kept = true
				}
			}
			if kept {
				continue
			}
			agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
			if !ok || !agent.Enabled || agent.LastSeen <= now-relayLeaseMS {
				label := seg.AgentID
				if ok {
					label = relayAgentLabel(agent)
				}
				if !slices.Contains(impact.RetiringOfflineNodes, label) {
					impact.RetiringOfflineNodes = append(impact.RetiringOfflineNodes, label)
				}
			}
		}
		if change.Mode == "immediate" {
			impact.warn("有规则已暂停或旧节点已离线，将直接切换，不等待新节点就绪")
		}
	}
	if change.Kind != "none" || change.ConfigRewrite || change.FrontRedeploy {
		impact.AffectedRuleCount++
	}
	if change.ConfigRewrite {
		impact.RedownloadRuleCount++
		impact.raise("redownload")
	}
	if change.FrontRedeploy {
		impact.FrontRedeployRuleCount++
		impact.raise("redownload")
	}
	if change.EntryReplaced {
		impact.warn("入口节点或入口身份更换：无前置的用户需重新下载一次配置，旧入口在过渡期内继续服务（强制绑定前置机时，旧直连入口保持停用）；带前置的用户需在会员页「更新自备前置机」")
	}
}

// relayApplyRouteEdit applies an edit of an existing route to its rules and
// returns the impact. It changes State; a preview runs it in a read-only
// transaction whose changes are dropped.
func (a *App) relayApplyRouteEdit(s *State, old Route, route Route, opts relayRouteEditOptions) (relayImpact, error) {
	impact := newRelayImpact()
	agentIDs := append(relayRouteAgents(old), relayRouteAgents(route)...)
	var rules []UserRule
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		if rule.RouteID == route.ID {
			rules = append(rules, rule)
		}
	}
	// Hash the normalized edit, not clock readings or display-only fields.
	plannedRoute := route
	plannedRoute.Online, plannedRoute.Availability, plannedRoute.LegacyEntryBillingRuleCount = false, "", 0
	plan := struct {
		Route                     Route
		Billing, Cancel, Parallel bool
		Grace                     int
	}{plannedRoute, opts.ApplyBillingToExisting, opts.CancelPendingMigration, opts.ParallelProtocol, opts.GraceHours}
	impact.PreviewFingerprint = relayFingerprint(s, "route:"+route.ID, old.Version, rules, agentIDs, opts.Now, plan)
	usedBefore := map[string]int{}
	for _, id := range agentIDs {
		usedBefore[id] = relayAgentCatalogUsage(s, id)
	}
	frontChanged := old.AllowAnyFrontSource != route.AllowAnyFrontSource
	hopChanged := old.AllowAnyHopSource != route.AllowAnyHopSource
	topology := !reflect.DeepEqual(relayTopologyComparable(old), relayTopologyComparable(route))
	billing := old.TrafficMode != route.TrafficMode || old.TrafficMultiplierPermille != route.TrafficMultiplierPermille
	tightenLevel := routeLevel(route.Level) > routeLevel(old.Level)
	requireFront := route.RequireFront && !old.RequireFront
	disableRoute := old.Enabled && !route.Enabled
	planned := map[string]int{}
	commands := map[string]int{}
	var migrated []string
	for _, rule := range rules {
		if rule.HasFront {
			impact.FrontedRuleCount++
		}
		if rule.State != "revoking" {
			u := s.Users[rule.UserID]
			if relayCanPause(rule) && (disableRoute || tightenLevel && userCanUseRoute(u, old) && !userCanUseRoute(u, route) || requireFront && !rule.HasFront && rule.State != "awaiting_front") {
				impact.PausedByPolicyCount++
			}
			if billing && opts.ApplyBillingToExisting {
				for _, seg := range relayRuleAllSegments(rule) {
					if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID); ok && agent.AccountingDegraded {
						return impact, errors.New("关联规则经过计量已降级的节点「" + relayAgentLabel(agent) + "」，不能同步更新存量计费：" + relayRuleAssociation(s, rule))
					}
				}
				if relayRecoveryRequired(s, rule) {
					return impact, errors.New("关联规则正在恢复核对，不能同步更新存量计费：" + relayRuleAssociation(s, rule))
				}
				// Same runtime hash, new billing period: every node takes it
				// as a metadata update, without restarting its forwarder.
				rule.TrafficMode, rule.TrafficMultiplierPermille = route.TrafficMode, route.TrafficMultiplierPermille
				rule.Version++
				relayRuleEachLiveSegment(&rule, opts.Now, func(seg *RelaySegment) {
					seg.Runtime.Version = rule.Version
					seg.FrontSourcesPending = true
				})
				if rule.State == "active" {
					rule.State = "pending"
				}
				impact.BillingRuleCount++
				impact.raise("metadata")
			}
			// A pending entry replacement must be replanned against the
			// new front requirement, even if the layout did not change again.
			m := rule.Migration
			pending := m != nil && m.Stage != "tightening_acl"
			blockedFront := pending && route.RequireFront && !rule.HasFront && (requireFront || opts.CancelPendingMigration)
			if blockedFront && !opts.CancelPendingMigration {
				return impact, errors.New("关联规则尚未切流，开启前置要求会阻塞切换。请等待完成，或勾选「取消未切流的切换」后按新入口重新规划：" + relayRuleAssociation(s, rule))
			}
			retry := route.Enabled && old.AdmissionsClosed == route.AdmissionsClosed && relayRuleTopologyDiverged(rule, route)
			if topology || blockedFront || retry {
				if m := rule.Migration; m != nil && opts.CancelPendingMigration && m.Stage != "tightening_acl" {
					if !m.ACLRestoreRecorded {
						impact.warn("旧版切换缺少完整的原始白名单记录，请核对来源设置")
					}
					relayAbandonMigration(&rule, opts.Now, "superseded", true)
				}
				change, err := a.relayPlanRuleChange(s, rule, route, relayPlanOptions{GraceHours: opts.GraceHours, ParallelProtocol: opts.ParallelProtocol, OldRoute: &old, Now: opts.Now})
				if err != nil {
					return impact, err
				}
				if err := relayChangeGate(s, change, opts.Now); err != nil {
					return impact, fmt.Errorf("%v：%s", err, relayRuleAssociation(s, rule))
				}
				if err := relayCheckAgentCatalogs(s, change.NewDeploys); err != nil {
					return impact, err
				}
				for id, n := range change.NewDeploys {
					planned[id] += n
				}
				relayRecordChange(s, &impact, change, opts.Now)
				relayCountChangeCommands(change, commands)
				if change.Kind == "migration" {
					migrated = append(migrated, rule.UserID+":"+rule.RouteID)
				}
				rule = change.Rule
			} else if frontChanged || hopChanged {
				if err := updateRelayRuleSources(s, &rule, route, frontChanged, hopChanged); err != nil {
					return impact, err
				}
			}
		}
		rule.RouteName = route.Name
		if err := SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, rule); err != nil {
			return impact, err
		}
	}
	if impact.PausedByPolicyCount > 0 {
		impact.raise("pause")
		if disableRoute {
			impact.warn("关闭隧道将暂停现有中转，重新启用后符合条件的规则会自动恢复")
		}
		if requireFront {
			impact.warn("开启「要求自备前置机」后，没有前置机的规则会被暂停；用户可在会员页「绑定自备前置机」恢复，或删除后重建")
		}
		if tightenLevel {
			impact.warn("提高线路等级后，等级不足用户的规则会被暂停，恢复等级或放宽线路后自动恢复")
		}
	}
	if billing && !opts.ApplyBillingToExisting && len(rules) > 0 {
		impact.warn("计费方式或倍率仅对之后新建的规则生效；已有规则保持创建时的费率快照（如需同步存量，请勾选「同步更新已有规则计费」）")
	}
	ids := slices.Clone(relayRouteAgents(route))
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", id)
		level := "ok"
		total := usedBefore[id] + planned[id]
		if total >= relayAgentCatalogHardStop {
			level = "blocked"
		} else if total >= relayAgentCatalogWarn {
			level = "warning"
			impact.warn(fmt.Sprintf("节点「%s」配置与撤销记录将达 %d 条，接近单节点 %d 条上限", relayAgentLabel(agent), total, relayAgentCatalogLimit))
		}
		impact.NodeCapacity = append(impact.NodeCapacity, relayNodeCapacity{AgentID: id, Name: relayAgentLabel(agent), Used: usedBefore[id], Planned: planned[id], Limit: relayAgentCatalogLimit, Level: level})
	}
	for _, rule := range rules {
		if impact.BillingRuleCount > 0 && opts.ApplyBillingToExisting && rule.State != "revoking" {
			// segments: active-only (a billing update reaches the running segments)
			for _, seg := range rule.Segments {
				commands[seg.AgentID]++
			}
		}
	}
	impact.EstimatedSeconds = relayEstimateSeconds(impact, commands)
	if err := relayScaleMigrationDeadlines(s, migrated, impact.EstimatedSeconds); err != nil {
		return impact, err
	}
	impact.RequiresConfirm = impact.AffectedRuleCount > 0 || impact.PausedByPolicyCount > 0 || impact.BillingRuleCount > 0
	return impact, nil
}

// relayRouteEditInput is the body of a route save or preview.
type relayRouteEditInput struct {
	Route
	// The shallower fields win in encoding/json. A nil pointer means an
	// older editor omitted the switch, which leaves it as saved.
	AllowAnyFrontSource *bool `json:"allowAnyFrontSource"`
	AllowAnyHopSource   *bool `json:"allowAnyHopSource"`
	// Online change controls (relay_route_change.go).
	PreviewFingerprint     string `json:"previewFingerprint,omitempty"`
	ConfirmImpact          bool   `json:"confirmImpact,omitempty"`
	ApplyBillingToExisting bool   `json:"applyBillingToExisting,omitempty"`
	GraceHours             *int   `json:"graceHours,omitempty"`
	ParallelProtocol       bool   `json:"parallelProtocol,omitempty"`
	CancelPendingMigration bool   `json:"cancelPendingMigration,omitempty"`
}

func (in relayRouteEditInput) options(now int64) relayRouteEditOptions {
	grace := relayEntryGraceDefault
	if in.GraceHours != nil {
		grace = min(max(*in.GraceHours, 0), relayEntryGraceMax)
	}
	return relayRouteEditOptions{ApplyBillingToExisting: in.ApplyBillingToExisting, CancelPendingMigration: in.CancelPendingMigration, GraceHours: grace, ParallelProtocol: in.ParallelProtocol, Now: now}
}

// relayPrepareRouteEdit normalizes an edit against the saved route, the way
// a save applies it: omitted switches and line description stay as saved.
func relayPrepareRouteEdit(s *State, in relayRouteEditInput, id string, lineInfoSent bool) (Route, Route, error) {
	route := in.Route
	route.ID = id
	if in.AllowAnyFrontSource != nil {
		route.AllowAnyFrontSource = *in.AllowAnyFrontSource
	}
	if in.AllowAnyHopSource != nil {
		route.AllowAnyHopSource = *in.AllowAnyHopSource
	}
	if route.Level < 0 || route.Level > 3 {
		return Route{}, Route{}, errors.New("线路等级须为 L1、L2 或 L3")
	}
	route.Level = routeLevel(route.Level)
	if err := normalizeRelayRoute(s, &route); err != nil {
		return Route{}, Route{}, err
	}
	if err := relayValidateRoute(s, route); err != nil {
		return Route{}, Route{}, err
	}
	old, ok := LoadDoc[Route](s, "routes", id)
	if !ok {
		return Route{}, Route{}, errors.New("线路不存在")
	}
	if err := normalizeRelayRoute(s, &old); err != nil {
		return Route{}, Route{}, err
	}
	if in.AllowAnyFrontSource == nil {
		route.AllowAnyFrontSource = old.AllowAnyFrontSource
	}
	if in.AllowAnyHopSource == nil {
		route.AllowAnyHopSource = old.AllowAnyHopSource
	}
	if !lineInfoSent {
		route.LineInfo = old.LineInfo
	}
	// A kept value cannot reopen hops on a route now forwarding a port.
	route.AllowAnyHopSource = route.AllowAnyHopSource && route.Type != "port_forward"
	route.Version, route.Order = old.Version+1, old.Order
	return old, route, nil
}

// relayPreviewRoute reports what saving an edit would do, changing nothing.
func (a *App) relayPreviewRoute(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var in relayRouteEditInput
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	lineInfoSent := in.LineInfo != nil
	var err error
	if in.LineInfo, err = normalizeRouteLineInfo(in.LineInfo); err != nil {
		commerceError(w, 400, err)
		return
	}
	impact := newRelayImpact()
	err = a.Store.View(func(s *State) error {
		old, route, err := relayPrepareRouteEdit(s, in, r.PathValue("id"), lineInfoSent)
		if err != nil {
			impact.Blockers = append(impact.Blockers, err.Error())
			impact.ImpactLevel = "blocked"
			return nil
		}
		result, err := a.relayApplyRouteEdit(s, old, route, in.options(time.Now().UnixMilli()))
		if err != nil {
			result.Blockers = append(result.Blockers, err.Error())
			result.ImpactLevel = "blocked"
		}
		impact = result
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, impact)
}

func relayCanPause(r UserRule) bool {
	return r.State == "active" || r.State == "pending" || r.State == "awaiting_front"
}

// relayConfirmImpact refuses a save that disturbs rules without a matching,
// confirmed preview.
func relayConfirmImpact(impact relayImpact, confirm bool, fingerprint string) error {
	if fingerprint != "" && fingerprint != impact.PreviewFingerprint {
		return errors.New("预览后配置、选项或关联状态已变化，请重新预览并确认")
	}
	if !impact.RequiresConfirm {
		return nil
	}
	if !confirm || fingerprint == "" {
		if n := max(impact.AffectedRuleCount, impact.PausedByPolicyCount, impact.BillingRuleCount); n > 0 {
			return fmt.Errorf("此变更影响 %d 条用户中转，请先预览影响并确认后再保存", n)
		}
		return errors.New("此变更存在中断风险，请先预览影响并确认后再保存")
	}
	return nil
}
