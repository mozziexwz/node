package control

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// Online changes of a node's public addresses. A node referenced by running
// rules keeps every segment, port and identity; what follows its addresses
// is recomputed for every rule of every route using it, in place:
//
//   - the targets its upstreams dial (its connection address),
//   - the ACLs of the hops after it (its registered addresses),
//   - the entry address members connect to, on routes that follow the
//     entry node's addresses.
//
// Replacing an address in one save would switch its downstream ACLs before
// the node's own outbound address moves, so a node that is an upstream on a
// route admitting only registered addresses is guided through two steps:
// add the new address, move the node's outbound address, remove the old one.

// relayAgentEditInput is the body of a node save or preview.
type relayAgentEditInput struct {
	RelayAgent
	PreviewFingerprint     string `json:"previewFingerprint,omitempty"`
	ConfirmImpact          bool   `json:"confirmImpact,omitempty"`
	ForceSingleStepReplace bool   `json:"forceSingleStepReplace,omitempty"`
}

// relayValidateAgentInput checks the fields an administrator edits.
func relayValidateAgentInput(in *RelayAgent) error {
	if in.Name == "" || len(in.Name) > 100 {
		return errors.New("请输入Agent名称")
	}
	if err := executor.PublicIP(in.Address); err != nil {
		return err
	}
	if err := normalizeRelayAddresses(in); err != nil {
		return err
	}
	in.RequireFront = false
	return validatePortRanges(in.PortRanges)
}

// relayAgentKeepState carries over what an edit never changes: credentials,
// enrollment, observed state and accounting.
func relayAgentKeepState(in *RelayAgent, old RelayAgent) {
	in.Archived = old.Archived
	in.TokenHash = old.TokenHash
	in.EnrollmentEpoch = old.EnrollmentEpoch
	in.EnrollmentAttemptID, in.EnrollmentRetryHash, in.EnrollmentRetryUntil, in.EnrollmentSealedToken = old.EnrollmentAttemptID, old.EnrollmentRetryHash, old.EnrollmentRetryUntil, old.EnrollmentSealedToken
	in.EnrollmentHash = old.EnrollmentHash
	in.EnrollmentExpires = old.EnrollmentExpires
	in.LastSeen = old.LastSeen
	in.Version = old.Version
	in.BootID = old.BootID
	in.ProtocolVersion, in.OfflinePolicy, in.Capabilities = old.ProtocolVersion, old.OfflinePolicy, old.Capabilities
	in.KeepLastConfirmed, in.ReconcileState, in.ControlStatus, in.AccountingDegraded = old.KeepLastConfirmed, old.ReconcileState, old.ControlStatus, old.AccountingDegraded
	// An administrator's own enable or disable replaces the restore's.
	in.RestoreFrozen = old.RestoreFrozen && in.Enabled == old.Enabled
	in.Order = old.Order
	in.Capability = "relay"
	in.Online = false
}

// relayAgentHeldPorts lists the ports the node's segments hold: every segment
// of a live rule, and archived ones not yet confirmed stopped.
func relayAgentHeldPorts(s *State, agentID string, now int64) map[int]bool {
	ports := map[int]bool{}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		for _, seg := range relayRuleAllSegments(rule) {
			if seg.AgentID == agentID {
				ports[seg.Runtime.ListenPort] = true
			}
		}
	}
	for _, rule := range ListDocs[UserRule](s, "relay_rule_archive") {
		if rule.State == "revoked" && relayRuleRevoked(rule, now) {
			continue
		}
		for _, seg := range relayRuleAllSegments(rule) {
			if seg.AgentID == agentID {
				ports[seg.Runtime.ListenPort] = true
			}
		}
	}
	return ports
}

func relaySharesAddress(a, b RelayAgent) bool {
	for _, address := range relayNodeAddresses(a) {
		if relayNodeHasAddress(b, address) {
			return true
		}
	}
	return false
}

// relayApplyAgentEdit saves a node edit and applies its address change to the
// routes and rules using the node. It changes State; a preview runs it in a
// read-only transaction whose changes are dropped.
func (a *App) relayApplyAgentEdit(s *State, old, next RelayAgent, in relayAgentEditInput, now int64) (relayImpact, error) {
	impact := newRelayImpact()
	forcedSwap := false
	commands := map[string]int{}
	var routes []Route
	using := map[string]bool{}
	for _, route := range ListDocs[Route](s, "routes") {
		if slices.Contains(relayRouteAgents(route), next.ID) {
			routes = append(routes, route)
			using[route.ID] = true
		}
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].ID < routes[j].ID })
	var rules []UserRule
	agentIDs := []string{next.ID}
	for _, route := range routes {
		agentIDs = append(agentIDs, relayRouteAgents(route)...)
	}
	var affected []UserRule
	allRules := ListDocs[UserRule](s, "user_rules")
	for _, rule := range allRules {
		live := false
		relayRuleEachLiveSegment(&rule, now, func(seg *RelaySegment) { live = live || seg.AgentID == next.ID })
		if old.Enabled && !next.Enabled && live && relayCanPause(rule) {
			impact.PausedByPolicyCount++
		}
		if live || using[rule.RouteID] {
			affected = append(affected, rule)
		}
		if using[rule.RouteID] {
			rules = append(rules, rule)
		}
	}
	if impact.PausedByPolicyCount > 0 {
		impact.raise("pause")
		impact.warn("停用节点会暂停该节点上的中转段，包括过渡期旧入口。重新启用后符合条件的规则会自动恢复")
		impact.RequiresConfirm = true
	}
	plan := struct {
		Name, Address  string
		Addresses      []string
		Ports          []PortRange
		Enabled, Force bool
	}{next.Name, next.Address, next.Addresses, next.PortRanges, next.Enabled, in.ForceSingleStepReplace}
	impact.PreviewFingerprint = relayFingerprint(s, "agent:"+next.ID, 0, affected, agentIDs, now, plan)
	before, after := relayNodeAddresses(old), relayNodeAddresses(next)
	if slices.Equal(before, after) {
		return impact, SaveDoc(s, "relay_agents", next.ID, next)
	}
	var removed, added []string
	for _, address := range before {
		if !slices.Contains(after, address) {
			removed = append(removed, address)
		}
	}
	for _, address := range after {
		if !slices.Contains(before, address) {
			added = append(added, address)
		}
	}
	referenced := len(rules) > 0
	for _, rule := range allRules {
		if using[rule.RouteID] || rule.State == "revoking" {
			continue
		}
		// segments: active-only (a running segment outside its route's layout cannot be recomputed)
		for _, seg := range rule.Segments {
			if seg.AgentID == next.ID {
				return impact, errors.New("关联规则的节点与线路不一致，请先处理关联用户配置：" + relayRuleAssociation(s, rule))
			}
		}
	}

	// A new shared address: both nodes listen on it, so no port may be held
	// on both.
	held := relayAgentHeldPorts(s, next.ID, now)
	for _, other := range ListDocs[RelayAgent](s, "relay_agents") {
		if other.ID == next.ID || !relaySharesAddress(next, other) || relaySharesAddress(old, other) {
			continue
		}
		var clash []string
		for port := range relayAgentHeldPorts(s, other.ID, now) {
			if held[port] {
				clash = append(clash, strconv.Itoa(port))
			}
		}
		if len(clash) > 0 {
			sort.Strings(clash)
			return impact, fmt.Errorf("新地址与节点「%s」共用，两节点同时占用端口 %s，会互相冲突；请先迁走其中一方的规则", relayAgentLabel(other), strings.Join(clash, "、"))
		}
	}

	var pinned, upstreamOf []string
	for _, route := range routes {
		for _, stage := range append(append([]RouteStage{}, route.Hops...), route.Exit) {
			if slices.Contains(stage.AgentIDs, next.ID) && slices.Contains(removed, stage.ConnectIP) {
				pinned = append(pinned, fmt.Sprintf("隧道「%s」指定连接 IP %s", route.Name, stage.ConnectIP))
			}
		}
		if route.EntryAgentID == next.ID && !route.EntryAuto {
			for _, address := range route.EntryAddresses {
				if slices.Contains(removed, address) {
					pinned = append(pinned, fmt.Sprintf("隧道「%s」入口地址 %s", route.Name, address))
				}
			}
		}
		stages := relayRouteStages(route)
		for _, stage := range stages[:len(stages)-1] {
			if slices.Contains(stage.AgentIDs, next.ID) && !route.AllowAnyHopSource {
				upstreamOf = append(upstreamOf, route.Name)
				break
			}
		}
	}
	if len(pinned) > 0 {
		return impact, errors.New("要删除的地址仍被引用，请先修改：" + strings.Join(pinned, "；"))
	}
	if referenced && len(removed) > 0 && len(added) > 0 && len(upstreamOf) > 0 {
		if !in.ForceSingleStepReplace {
			return impact, fmt.Errorf("此节点是隧道「%s」的上一跳，下游只放行其登记地址。请分两步更换：①先追加新 IP 并保存，等下游确认；②在节点系统内切换出站地址；③再删除旧 IP。确需一次替换请勾选「强制单步替换」", strings.Join(upstreamOf, "」「"))
		}
		impact.warn("强制单步替换地址：下游白名单将直接切换为新地址，节点出站地址切换前其中转流量会被下游拒绝，存在中断窗口")
		// The preview shows this; only a confirmed save may do it.
		forcedSwap = true
	}
	if len(added) > 0 && referenced {
		impact.warn("上游节点可能改连此节点的新地址；请确认新地址已在节点系统内生效后再保存")
	}

	// Recompute every route and rule on the saved node.
	normalized := make([]Route, len(routes))
	for i, route := range routes {
		normalized[i] = route
		if err := normalizeRelayRoute(s, &normalized[i]); err != nil {
			return impact, fmt.Errorf("隧道「%s」：%v", route.Name, err)
		}
	}
	oldFrontTargets := map[string]string{}
	for _, r := range rules {
		if !r.HasFront || r.FrontTargetHost != "" || len(r.Segments) == 0 {
			continue
		}
		host, e := relayRuleFrontHost(r, r.Segments[0])
		if e != nil {
			continue
		}
		for _, route := range normalized {
			if r.RouteID == route.ID {
				oldFrontTargets[r.ID], _ = relayFrontForward(s, route, route.EntryAddress, host)
				break
			}
		}
	}
	if err := SaveDoc(s, "relay_agents", next.ID, next); err != nil {
		return impact, err
	}
	for i, route := range routes {
		oldRoute := normalized[i]
		updated := route
		if err := normalizeRelayRoute(s, &updated); err != nil {
			return impact, fmt.Errorf("隧道「%s」：%v", route.Name, err)
		}
		if err := relayValidateRoute(s, updated); err != nil {
			return impact, fmt.Errorf("隧道「%s」：%v", route.Name, err)
		}
		if updated.EntryAddress != oldRoute.EntryAddress || !slices.Equal(updated.EntryAddresses, oldRoute.EntryAddresses) {
			updated.Version = route.Version + 1
			if err := SaveDoc(s, "routes", updated.ID, updated); err != nil {
				return impact, err
			}
		}
		var priorTargets map[string]string
		if updated.EntryAgentID == next.ID && (relayFrontUsesNodeAddresses(oldRoute) || relayFrontUsesNodeAddresses(updated)) {
			priorTargets = oldFrontTargets
		}
		for _, rule := range rules {
			if rule.RouteID != route.ID {
				continue
			}
			change, err := a.relayPlanRuleChange(s, rule, updated, relayPlanOptions{OldRoute: &oldRoute, Now: now, oldFrontTargets: priorTargets})
			if err != nil {
				return impact, err
			}
			if change.Kind == "migration" {
				return impact, errors.New("关联规则的节点与线路分层不一致，请先处理关联用户配置：" + relayRuleAssociation(s, rule))
			}
			if err := relayChangeGate(s, change, now); err != nil {
				return impact, fmt.Errorf("%v：%s", err, relayRuleAssociation(s, rule))
			}
			relayRecordChange(s, &impact, change, now)
			relayCountChangeCommands(change, commands)
			if err := SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, change.Rule); err != nil {
				return impact, err
			}
		}
	}
	impact.EstimatedSeconds = relayEstimateSeconds(impact, commands)
	impact.RequiresConfirm = impact.AffectedRuleCount > 0 || impact.PausedByPolicyCount > 0 || forcedSwap
	return impact, nil
}

// relayPreviewAgent reports what saving a node edit would do, changing nothing.
func (a *App) relayPreviewAgent(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var in relayAgentEditInput
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	impact := newRelayImpact()
	block := func(err error) {
		impact.Blockers = append(impact.Blockers, err.Error())
		impact.ImpactLevel = "blocked"
	}
	if err := relayValidateAgentInput(&in.RelayAgent); err != nil {
		block(err)
		WriteJSON(w, 200, impact)
		return
	}
	next := in.RelayAgent
	next.ID = r.PathValue("id")
	err := a.Store.View(func(s *State) error {
		old, err := relayCheckAgentEdit(s, &next)
		if err != nil {
			block(err)
			return nil
		}
		result, err := a.relayApplyAgentEdit(s, old, next, in, time.Now().UnixMilli())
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

// relayCheckAgentEdit loads the node an edit changes and refuses an edit it
// cannot take, then carries its kept state into next.
func relayCheckAgentEdit(s *State, next *RelayAgent) (RelayAgent, error) {
	for _, other := range ListDocs[RelayAgent](s, "relay_agents") {
		if other.ID == next.ID {
			continue
		}
		// An extra IP may be an explicitly configured shared upstream VIP,
		// but a primary management address cannot name two relay identities.
		if relayNodeHasAddress(other, next.Address) || relayNodeHasAddress(*next, other.Address) {
			return RelayAgent{}, errors.New("此公网 IP 已登记为节点“" + other.Name + "”，请检查原节点，不要重复创建身份")
		}
	}
	if _, retired := s.Docs[relayRetirementCollection][next.ID]; retired {
		return RelayAgent{}, errRelayRetirement
	}
	old, ok := LoadDoc[RelayAgent](s, "relay_agents", next.ID)
	if !ok {
		return RelayAgent{}, errors.New("Agent不存在")
	}
	if old.Archived {
		return RelayAgent{}, errors.New("此节点已封存，请先恢复显示；恢复显示不自动恢复管理连接")
	}
	if old.ReconcileState == "recovery_required" && (next.Enabled != old.Enabled || !reflect.DeepEqual(next.PortRanges, old.PortRanges) || !reflect.DeepEqual(relayNodeAddresses(*next), relayNodeAddresses(old))) {
		return RelayAgent{}, errors.New("此节点需要重新关联，目前只允许修改名称；公网地址、启用状态和端口须先核对")
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		for _, seg := range relayRuleAllSegments(rule) {
			if seg.AgentID == next.ID && !relayPortAllowed(next.PortRanges, seg.Runtime.ListenPort) {
				return RelayAgent{}, errors.New("范围修改排除了正在使用的端口，请先删除关联规则")
			}
		}
	}
	relayAgentKeepState(next, old)
	return old, nil
}
