package control

import (
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"

	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

// Online topology changes. A route edit is applied to each of its rules by
// relayPlanRuleChange, which compares the rule's running segments with the
// layout the route now asks for:
//
//   - A node that keeps its role (entry or not) and billing keeps its
//     segment: same v2 identity, port and command history. Only its
//     forwarding targets, admitted sources and pinned TLS peers change.
//   - Every other node gets a new segment under a new v2 identity (DeployID)
//     and a new port; a segment no longer in the layout leaves.
//
// With no segment added or removed the change is applied in place. Otherwise
// it becomes a RuleMigration: new segments start first, kept segments that
// must admit a new upstream are widened, then one cutover switches the
// running topology, and leaving segments are revoked only once every upstream
// that could still send them traffic has confirmed the switch.

const (
	relayMigrationDeadlineMS = int64(15 * 60 * 1000)
	relayEntryGraceDefault   = 48
	relayEntryGraceMax       = 72
	relayProbeFailureLimit   = 3
)

// relaySegmentLayers groups the running segments into the layers they were
// built from, entry first. Every candidate of a layer forwards to every
// candidate of the next, in order, so a layer's size is the target count of
// the layer before it; the last layer forwards to the member's target.
func relaySegmentLayers(segments []RelaySegment) ([][]int, error) {
	if len(segments) == 0 {
		return nil, errors.New("规则没有运行中的中转段")
	}
	layers := [][]int{{0}}
	next := 1
	for next < len(segments) {
		previous := layers[len(layers)-1]
		size := len(segments[previous[0]].Runtime.Targets)
		if size < 1 || next+size > len(segments) {
			return nil, errors.New("规则的中转段与分层不一致")
		}
		for _, i := range previous {
			if len(segments[i].Runtime.Targets) != size {
				return nil, errors.New("规则的中转段与分层不一致")
			}
		}
		layer := make([]int, 0, size)
		for i := next; i < next+size; i++ {
			layer = append(layer, i)
		}
		layers = append(layers, layer)
		next += size
	}
	return layers, nil
}

// relayRuleEntryBilled reports a rule from before billing moved to the exit:
// its entry bills, and keeps billing for the rule's life.
func relayRuleEntryBilled(segments []RelaySegment, layers [][]int) bool {
	return len(layers) > 1 && segments[0].Runtime.Billing
}

// relaySlotBilling is where a layout bills: the entry for an entry-billed
// rule, otherwise the exit layer.
func relaySlotBilling(entryBilled bool, layer, last int) bool {
	if entryBilled {
		return layer == 0
	}
	return layer == last
}

// relayEntrySources is the entry ACL a rule's layout uses: its customer front
// when it has one, otherwise any source.
func relayEntrySources(rule UserRule, route Route) ([]string, error) {
	if !rule.HasFront {
		return []string{}, nil
	}
	host, err := relayRuleFrontHost(rule, rule.Segments[0])
	if err != nil && !route.AllowAnyFrontSource {
		return nil, errors.New("无法找回关联规则的前置机 IP：" + rule.ID)
	}
	return relayFrontAllowedSources(host, route.AllowAnyFrontSource), nil
}

// relayLayoutFields is the topology part of one segment's runtime.
type relayLayoutFields struct {
	Targets        []string
	AllowedSources []string
	Strategy       string
	Protocol       string
	TargetTLS      []relayruntime.TLSClient
}

func relayFieldsOf(seg RelaySegment) relayLayoutFields {
	return relayLayoutFields{seg.Runtime.Targets, seg.Runtime.AllowedSources, seg.Runtime.Strategy, seg.Runtime.Protocol, seg.Runtime.TargetTLS}
}

func relaySameFields(a, b relayLayoutFields) bool {
	return slices.Equal(a.Targets, b.Targets) && relaySameSources(a.AllowedSources, b.AllowedSources) && a.Strategy == b.Strategy && a.Protocol == b.Protocol && reflect.DeepEqual(relayNilTLS(a.TargetTLS), relayNilTLS(b.TargetTLS))
}

func relayNilTLS(v []relayruntime.TLSClient) []relayruntime.TLSClient {
	if len(v) == 0 {
		return nil
	}
	return v
}

// relayLayoutTopology computes the topology fields of every segment of a
// layout from the route: layer i forwards to each segment of layer i+1 at
// its node's connection address and port, pinning its TLS identity when that
// layer speaks TLS; the last layer forwards to finalTargets. A layer after
// the entry admits the registered addresses of the layer before it.
func relayLayoutTopology(s *State, rule UserRule, route Route, stages []RouteStage, layout [][]*RelaySegment, finalTargets, entrySources []string) (map[*RelaySegment]relayLayoutFields, error) {
	out := map[*RelaySegment]relayLayoutFields{}
	last := len(layout) - 1
	for i, layer := range layout {
		fields := relayLayoutFields{Strategy: "round", Protocol: stages[i].Protocol, Targets: []string{}}
		if i == last {
			fields.Targets = append(fields.Targets, finalTargets...)
		} else {
			fields.Strategy = stages[i+1].Strategy
			for _, next := range layout[i+1] {
				agent, ok := LoadDoc[RelayAgent](s, "relay_agents", next.AgentID)
				if !ok {
					return nil, errors.New("线路节点不存在")
				}
				address, err := relayConnectionAddress(agent, route.AddressPreference, stages[i+1].ConnectIP)
				if err != nil {
					return nil, err
				}
				fields.Targets = append(fields.Targets, net.JoinHostPort(address, strconv.Itoa(next.Runtime.ListenPort)))
				if stages[i+1].Protocol == "tls" {
					serverName, err := relayTLSPinnedServerName(*next, rule.ID)
					if err != nil {
						return nil, err
					}
					fields.TargetTLS = append(fields.TargetTLS, relayruntime.TLSClient{CA: next.Runtime.TLSCertificate, ServerName: serverName})
				}
			}
		}
		if i == 0 {
			fields.AllowedSources = append([]string{}, entrySources...)
		} else {
			fields.AllowedSources = relayStageAllowedSources(s, stages, i, route.AllowAnyHopSource)
		}
		for _, seg := range layer {
			copied := fields
			copied.Targets = slices.Clone(fields.Targets)
			copied.AllowedSources = slices.Clone(fields.AllowedSources)
			copied.TargetTLS = slices.Clone(fields.TargetTLS)
			out[seg] = copied
		}
	}
	return out, nil
}

func relaySetFields(seg *RelaySegment, f relayLayoutFields, sources bool) {
	seg.Runtime.Targets, seg.Runtime.Strategy, seg.Runtime.Protocol, seg.Runtime.TargetTLS = f.Targets, f.Strategy, f.Protocol, relayNilTLS(f.TargetTLS)
	if sources {
		seg.Runtime.AllowedSources = f.AllowedSources
	}
}

// relayUnionSources is a ∪ b, a's order first.
func relayUnionSources(a, b []string) []string {
	out := slices.Clone(a)
	for _, v := range b {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// relaySourcesCover reports whether ACL a admits everything b admits. An
// empty list admits any source.
func relaySourcesCover(a, b []string) bool {
	if len(a) == 0 {
		return true
	}
	if len(b) == 0 {
		return false
	}
	for _, v := range b {
		if !slices.Contains(a, v) {
			return false
		}
	}
	return true
}

// relayPlanOptions are the administrator's choices for one change.
type relayPlanOptions struct {
	// GraceHours keeps a replaced entry serving (0–72).
	GraceHours int
	// ParallelProtocol takes a TLS⇄TCP change through new identities and a
	// cutover, instead of switching the protocol in place.
	ParallelProtocol bool
	// OldRoute is the route before the change, for entry address baselines.
	OldRoute        *Route
	oldFrontTargets map[string]string
	Now             int64
}

// relayRuleChange is the outcome of planning one rule.
type relayRuleChange struct {
	Rule           UserRule
	Kind           string // none | in_place | migration
	NewSegments    int
	Removed        int
	Changed        int
	EntryReplaced  bool
	ExitReplaced   bool
	ProtocolSwitch bool
	ACLWidened     int
	ConfigRewrite  bool // the member must download again
	FrontRedeploy  bool // the member must update their front
	NewDeploys     map[string]int
	UpsertAgents   []string // nodes that must accept a new running configuration
	NewAgents      []string // nodes receiving a new segment
	Mode           string
}

func relayMigrationBlocksFront(rule UserRule) bool {
	m := rule.Migration
	if m == nil {
		return false
	}
	if m.Stage != "tightening_acl" || len(rule.Segments) == 0 {
		return true
	}
	entry := relaySegmentRefOf(rule, rule.Segments[0])
	for _, hold := range m.ACLHolds {
		if hold.Target == entry {
			return true
		}
	}
	return false
}

// A cancelled cutover leaves the route ahead of its individual rule.
func relayRuleTopologyDiverged(rule UserRule, route Route) bool {
	if rule.State == "revoking" || len(rule.Segments) == 0 || rule.Migration != nil || rule.FrontOp != nil || rule.State == "awaiting_front" {
		return false
	}
	stages := relayRouteStages(route)
	layers, ok := relayRuleStages(rule, stages)
	if !ok {
		return true
	}
	// segments: active-only (compare the currently serving layout with the stored route)
	for i, seg := range rule.Segments {
		layer := layers[i]
		if seg.Runtime.Protocol != stages[layer].Protocol || layer+1 < len(stages) && (seg.Runtime.Strategy != stages[layer+1].Strategy || len(seg.Runtime.Targets) != len(stages[layer+1].AgentIDs)) {
			return true
		}
	}
	return false
}

// relayPlanRuleChange plans moving one rule onto the route's layout and
// applies what can be applied at once: in place, or by starting a
// migration. The returned rule is to be saved by the caller.
func (a *App) relayPlanRuleChange(s *State, rule UserRule, route Route, opts relayPlanOptions) (relayRuleChange, error) {
	change := relayRuleChange{Rule: rule, Kind: "none", NewDeploys: map[string]int{}}
	if rule.State == "revoking" || len(rule.Segments) == 0 {
		return change, nil
	}
	association := relayRuleAssociation(s, rule)
	if relayRecoveryRequired(s, rule) {
		return change, errors.New("关联规则正在恢复核对，暂不能变更：" + association)
	}
	if rule.Migration != nil {
		return change, errors.New("关联规则仍在切换节点，请等待完成，或勾选「取消未切流的切换」后重新保存：" + association)
	}
	if rule.FrontOp != nil || rule.State == "awaiting_front" {
		return change, errors.New("关联规则的客户前置机正在部署，请等待完成后再修改：" + association)
	}
	layers, err := relaySegmentLayers(rule.Segments)
	if err != nil {
		return change, fmt.Errorf("%v，请先处理关联用户配置：%s", err, association)
	}
	stages := relayRouteStages(route)
	last := len(stages) - 1
	entryBilled := relayRuleEntryBilled(rule.Segments, layers)
	if entryBilled && route.AllowAnyHopSource && last > 0 {
		return change, errors.New("关联的历史多跳规则仍按入口计费，为防止绕过计费或切换计费点重复扣费，请先清理并重建关联规则后再开启跳间不限源 IP：" + association)
	}
	oldLayer := map[int]int{}
	byAgent := map[string]int{}
	for li, layer := range layers {
		for _, idx := range layer {
			oldLayer[idx] = li
			byAgent[rule.Segments[idx].AgentID] = idx
		}
	}
	type slot struct {
		layer   int
		agentID string
		billing bool
		kept    int
	}
	classify := func(parallel bool) ([][]slot, map[int]bool) {
		out := make([][]slot, len(stages))
		kept := map[int]bool{}
		for i, stage := range stages {
			for _, id := range stage.AgentIDs {
				sl := slot{layer: i, agentID: id, billing: relaySlotBilling(entryBilled, i, last), kept: -1}
				if idx, ok := byAgent[id]; ok && !kept[idx] {
					old := rule.Segments[idx]
					sameRole := (oldLayer[idx] == 0) == (i == 0)
					sameProtocol := old.Runtime.Protocol == stage.Protocol
					if old.Runtime.Billing == sl.billing && sameRole && (sameProtocol || !parallel) {
						sl.kept = idx
						kept[idx] = true
					}
				}
				out[i] = append(out[i], sl)
			}
		}
		return out, kept
	}
	slots, kept := classify(opts.ParallelProtocol)
	countNew := func(slots [][]slot) int {
		n := 0
		for _, layer := range slots {
			for _, sl := range layer {
				if sl.kept < 0 {
					n++
				}
			}
		}
		return n
	}
	migration := countNew(slots) > 0 || len(kept) != len(rule.Segments)
	if migration && !opts.ParallelProtocol {
		// A cutover moves traffic onto prepared segments; a segment whose own
		// protocol changes is prepared as a new one rather than switched in place.
		slots, kept = classify(true)
	}
	// Reusing listeners in opposite order creates a cycle while only
	// some agents have applied the new targets. Parallel new ports are safe.
	highest := -1
	for _, layer := range slots {
		next := highest
		for _, sl := range layer {
			if sl.kept < 0 {
				continue
			}
			if oldLayer[sl.kept] < highest {
				return change, errors.New("中间跳顺序反转可能导致中转环路，请分步调整或迁移至新线路：" + association)
			}
			next = max(next, oldLayer[sl.kept])
		}
		highest = next
	}
	change.NewSegments = countNew(slots)
	change.Removed = len(rule.Segments) - len(kept)
	if migration {
		// segments: active-only (the running segments must all speak v2 before a migration)
		for _, seg := range rule.Segments {
			if seg.ProtocolVersion != relayruntime.ProtocolV2 {
				return change, errors.New("关联规则尚未完成首次下发，请稍后再修改：" + association)
			}
		}
	}

	out := rule
	out.Segments = slices.Clone(rule.Segments)
	finalTargets := slices.Clone(rule.Segments[layers[len(layers)-1][0]].Runtime.Targets)
	entrySources, err := relayEntrySources(rule, route)
	if err != nil {
		return change, err
	}
	user := s.Users[rule.UserID]
	rate := relayRate(user, route)
	claims := map[string]int{}
	var pending []RelaySegment
	layout := make([][]*RelaySegment, len(slots))
	scratch := make([]RelaySegment, 0, len(rule.Segments)+change.NewSegments)
	// Count first so scratch never reallocates under the layout's pointers.
	for _, layer := range slots {
		for range layer {
			scratch = append(scratch, RelaySegment{})
		}
	}
	pos := 0
	isNew := map[*RelaySegment]bool{}
	oldEntry := rule.Segments[0]
	for i, layer := range slots {
		for _, sl := range layer {
			seg := &scratch[pos]
			pos++
			if sl.kept >= 0 {
				*seg = out.Segments[sl.kept]
				if seg.Runtime.Protocol != stages[i].Protocol {
					// In place only (a migration made this a new segment above).
					change.ProtocolSwitch = true
					seg.Runtime.Protocol = stages[i].Protocol
					if stages[i].Protocol == "tls" {
						if _, err := a.relayIssueSegmentTLS(seg, seg.effectiveRuleID(rule.ID)); err != nil {
							return change, err
						}
					} else {
						seg.Runtime.TLSCertificate, seg.Runtime.TLSPrivateKey, seg.SealedTLSKey = "", "", ""
					}
				}
				layout[i] = append(layout[i], seg)
				continue
			}
			agent, ok := LoadDoc[RelayAgent](s, "relay_agents", sl.agentID)
			if !ok {
				return change, errors.New("线路节点不存在")
			}
			port := 0
			if i == 0 && sl.agentID != oldEntry.AgentID && relayPortFree(s, agent, oldEntry.Runtime.ListenPort, claims) {
				// A new entry node keeps the client-facing port when it can.
				port = oldEntry.Runtime.ListenPort
			}
			if port == 0 {
				if port, err = relayReservePortWithReader(s, agent, cryptorand.Reader, claims); err != nil {
					return change, fmt.Errorf("节点「%s」%v", relayAgentLabel(agent), err)
				}
			}
			claims[sl.agentID] = port
			deploy := commerceID()
			*seg = RelaySegment{AgentID: sl.agentID, DeployID: deploy, AckState: "pending", Runtime: relayruntime.Rule{ID: deploy, Version: out.Version, ListenPort: port, Protocol: stages[i].Protocol, RateMbps: rate, Billing: sl.billing, EntitlementVersion: out.EntitlementVersion, UDP: out.UDP == "on"}}
			if stages[i].Protocol == "tls" {
				if _, err := a.relayIssueSegmentTLS(seg, deploy); err != nil {
					return change, err
				}
			}
			isNew[seg] = true
			change.NewDeploys[sl.agentID]++
			change.NewAgents = append(change.NewAgents, sl.agentID)
			if i == 0 {
				change.EntryReplaced = true
			}
			if i == last {
				change.ExitReplaced = true
			}
			layout[i] = append(layout[i], seg)
		}
	}
	fields, err := relayLayoutTopology(s, out, route, stages, layout, finalTargets, entrySources)
	if err != nil {
		return change, err
	}
	keptRefs := map[SegmentRef]int{}
	for _, layer := range slots {
		for _, sl := range layer {
			if sl.kept >= 0 {
				keptRefs[relaySegmentRefOf(rule, rule.Segments[sl.kept])] = sl.kept
			}
		}
	}

	if !migration {
		// In place: every node and identity stays; apply the new fields now.
		changed := false
		for _, layer := range layout {
			for _, seg := range layer {
				f := fields[seg]
				if !relaySameFields(relayFieldsOf(*seg), f) || seg.Runtime.Protocol != rule.Segments[keptRefs[relaySegmentRefOf(rule, *seg)]].Runtime.Protocol {
					relaySetFields(seg, f, true)
					seg.FrontSourcesPending = true
					change.Changed++
					change.UpsertAgents = append(change.UpsertAgents, seg.AgentID)
					changed = true
				}
			}
		}
		out.Segments = out.Segments[:0]
		for _, layer := range layout {
			for _, seg := range layer {
				out.Segments = append(out.Segments, *seg)
			}
		}
		if changed {
			change.Kind = "in_place"
			out.Version++
			relayRuleEachLiveSegment(&out, opts.Now, func(seg *RelaySegment) { seg.Runtime.Version = out.Version })
			if out.State == "active" {
				out.State = "pending"
			}
		}
		if err := a.relayPlanEntryAddress(s, &out, route, opts, &change); err != nil {
			return change, err
		}
		out.TLSExpiresAt = relayRecomputeTLSExpiresAt(out.Segments)
		change.Rule = out
		return change, nil
	}

	// A migration: prepare new segments, widen kept ones that must admit a
	// new upstream, and leave the rest for the cutover.
	change.Kind = "migration"
	m := &RuleMigration{ACLRestoreRecorded: true, ID: commerceID(), TargetRouteVer: route.Version, Stage: "preparing_downstream", StartedAt: opts.Now, DeadlineAt: opts.Now + relayMigrationDeadlineMS, ExitCount: len(layout[len(layout)-1])}
	for _, layer := range layout {
		for _, seg := range layer {
			if isNew[seg] {
				relaySetFields(seg, fields[seg], true)
				pending = append(pending, *seg)
				m.TargetOrder = append(m.TargetOrder, SegmentRef{AgentID: seg.AgentID, DeployID: seg.DeployID})
				continue
			}
			ref := relaySegmentRefOf(rule, *seg)
			m.TargetOrder = append(m.TargetOrder, ref)
			idx := keptRefs[ref]
			current := &out.Segments[idx]
			final := fields[seg].AllowedSources
			cur := current.Runtime.AllowedSources
			if !relaySameFields(relayFieldsOf(*current), fields[seg]) {
				change.Changed++
				change.UpsertAgents = append(change.UpsertAgents, current.AgentID)
			}
			if relaySameSources(cur, final) {
				continue
			}
			if relaySourcesCover(final, cur) {
				// No hold is needed, but cancellation must restore this ACL too.
				m.WidenedACLs = append(m.WidenedACLs, ACLRestore{Target: ref, OriginalSources: slices.Clone(cur)})
				current.Runtime.AllowedSources = slices.Clone(final)
				current.FrontSourcesPending = true
				change.ACLWidened++
				continue
			}
			widened := relayUnionSources(cur, final)
			if len(cur) == 0 {
				widened = []string{}
			}
			if !relaySameSources(widened, cur) {
				current.Runtime.AllowedSources = widened
				current.FrontSourcesPending = true
				change.ACLWidened++
			}
			m.ACLHolds = append(m.ACLHolds, ACLHold{Target: ref, FinalSources: slices.Clone(final), OriginalSources: slices.Clone(cur)})
		}
	}
	m.PendingSegments = pending
	m.Mode = "make_before_break"
	if !relayMigrationUpsertAllowedForRoute(s, route, out, opts.Now) {
		m.PolicyPaused = true
		m.Mode = "immediate"
	}
	// segments: active-only (the leaving segments are the running ones not kept)
	for _, seg := range rule.Segments {
		if _, isKept := keptRefs[relaySegmentRefOf(rule, seg)]; isKept {
			continue
		}
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
		if !ok || !agent.Enabled || agent.LastSeen <= opts.Now-relayLeaseMS {
			// Waiting for a dead path to prepare a replacement helps no one.
			m.Mode = "immediate"
		}
	}
	if change.EntryReplaced {
		m.GraceHours = min(max(opts.GraceHours, 0), relayEntryGraceMax)
		var entry *RelaySegment
		for i := range pending {
			if pending[i].AgentID == layout[0][0].AgentID && pending[i].DeployID == layout[0][0].DeployID {
				entry = &pending[i]
			}
		}
		if entry == nil {
			return change, errors.New("新入口段缺失")
		}
		m.EntryAddress, m.EntryPort = route.EntryAddress, entry.Runtime.ListenPort
		if out.HasFront {
			host, e := relayRuleFrontHost(out, oldEntry)
			if e != nil {
				return change, fmt.Errorf("请先核对前置机地址：%s", association)
			}
			if _, e = relayFrontForward(s, route, route.EntryAddress, host); e != nil {
				return change, fmt.Errorf("%v：%s", e, association)
			}
			change.FrontRedeploy = true
		} else if out.SealedConfig != "" {
			sealed, err := a.relayResealConfig(out.SealedConfig, route.EntryAddress, entry.Runtime.ListenPort, out.UDP == "on")
			if err != nil {
				return change, err
			}
			m.SealedConfig = sealed
			change.ConfigRewrite = true
		}
	}
	if !change.EntryReplaced {
		if err := a.relayPlanEntryAddress(s, &out, route, opts, &change); err != nil {
			return change, err
		}
	}
	change.Mode = m.Mode
	out.Migration = m
	change.Rule = out
	return change, nil
}

// relayResealConfig points a sealed client configuration at host:port,
// keeping the target and credentials, and its UDP binding when udp is set.
func (a *App) relayResealConfig(sealed, host string, port int, udp bool) (string, error) {
	raw, err := a.Open(sealed)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	config, err := executor.RewriteClientConfig(raw, host, port)
	if err != nil {
		return "", err
	}
	if udp {
		withUDP, err := executor.WithUDPBinding(config)
		clear(config)
		if err != nil {
			return "", err
		}
		config = withUDP
	}
	defer clear(config)
	return a.Seal(config)
}

// relayPlanEntryAddress follows a new entry address on an unchanged entry
// node: the node listens on every address, so only what the member was given
// changes. A rule without a front gets a configuration with the new address
// and the same port; a fronted rule is asked to update its front when the
// address its front forwards to changes.
func (a *App) relayPlanEntryAddress(s *State, rule *UserRule, route Route, opts relayPlanOptions, change *relayRuleChange) error {
	if rule.HasFront {
		old := opts.OldRoute
		entryChanged := opts.oldFrontTargets != nil || old != nil && (old.EntryAgentID != route.EntryAgentID ||
			old.EntryAddress != route.EntryAddress || !slices.Equal(old.EntryAddresses, route.EntryAddresses) ||
			relayFrontUsesNodeAddresses(*old) != relayFrontUsesNodeAddresses(route))
		host, err := relayRuleFrontHost(*rule, rule.Segments[0])
		if err != nil {
			if entryChanged {
				rule.FrontReprovisionNeeded = true
				rule.EntryAddressUpdatedAt = opts.Now
				change.FrontRedeploy = true
			}
			return nil
		}
		forward, err := relayFrontForward(s, route, route.EntryAddress, host)
		if err != nil {
			return fmt.Errorf("%v：%s", err, relayRuleAssociation(s, *rule))
		}
		previous := rule.FrontTargetHost
		if previous == "" && opts.OldRoute != nil {
			// A front deployed before FrontTargetHost existed forwards to what
			// the route before this change gave it.
			if opts.oldFrontTargets != nil {
				previous = opts.oldFrontTargets[rule.ID]
			} else {
				previous, _ = relayFrontForward(s, *opts.OldRoute, opts.OldRoute.EntryAddress, host)
			}
		}
		changed := previous != "" && previous != forward
		if previous == "" && opts.OldRoute != nil {
			// Where the front forwards is unknown: any change of the entry
			// addresses may have moved it, so the member is asked to check.
			changed = entryChanged
		}
		if changed {
			rule.FrontReprovisionNeeded = true
			rule.EntryAddressUpdatedAt = opts.Now
			change.FrontRedeploy = true
		}
		return nil
	}
	if rule.EntryAddress == route.EntryAddress || route.EntryAddress == "" {
		return nil
	}
	if rule.SealedConfig != "" {
		sealed, err := a.relayResealConfig(rule.SealedConfig, route.EntryAddress, rule.EntryPort, rule.UDP == "on")
		if err != nil {
			return err
		}
		rule.SealedConfig = sealed
	}
	rule.EntryAddress = route.EntryAddress
	rule.EntryAddressUpdatedAt = opts.Now
	change.ConfigRewrite = true
	return nil
}

// relayMigrationReady reports whether every prepared segment and every
// widened kept segment runs its new configuration. A kept segment widened
// outright (its new sources cover the old ones) has no ACL hold, so every
// kept segment with a configuration not yet issued or not yet applied is
// waited for too: traffic must not reach it before it admits the new
// upstreams.
func relayMigrationReady(s *State, rule UserRule, now int64) bool {
	m := rule.Migration
	for _, seg := range m.PendingSegments {
		if !relaySegmentReady(s, seg, now) {
			return false
		}
	}
	for _, hold := range m.ACLHolds {
		seg := relayRuleFindSegment(&rule, hold.Target)
		if seg == nil || !relaySegmentReady(s, *seg, now) {
			return false
		}
	}
	for _, ref := range m.TargetOrder {
		seg := relayRuleFindSegment(&rule, ref)
		if seg == nil || relayMigrationPending(m, ref) {
			continue
		}
		if (seg.FrontSourcesPending || seg.AckState == "pending" || seg.AppliedGeneration < seg.ConfigGeneration) && !relaySegmentReady(s, *seg, now) {
			return false
		}
	}
	return true
}

// relayMigrationPending reports whether ref names a segment the migration
// prepares (rather than one it keeps).
func relayMigrationPending(m *RuleMigration, ref SegmentRef) bool {
	for _, seg := range m.PendingSegments {
		if seg.AgentID == ref.AgentID && seg.DeployID == ref.DeployID {
			return true
		}
	}
	return false
}

// relayMigrationNeedsProbe returns the next new exit to check against the
// member's target before traffic moves to it: every new exit of the pool
// whose node can run the check, one at a time, until each has passed.
func relayMigrationNeedsProbe(s *State, rule UserRule, now int64) (RelaySegment, string, bool) {
	m := rule.Migration
	if m.Mode != "make_before_break" || m.ExitProbeVerified || len(m.TargetOrder) == 0 {
		return RelaySegment{}, "", false
	}
	exits := min(max(m.ExitCount, 1), len(m.TargetOrder))
	for _, ref := range m.TargetOrder[len(m.TargetOrder)-exits:] {
		if slices.Contains(m.VerifiedExits, ref) {
			continue
		}
		for _, seg := range m.PendingSegments {
			if seg.AgentID != ref.AgentID || seg.DeployID != ref.DeployID {
				continue
			}
			agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
			targets := relayVerifyTargets(UserRule{TargetPort: rule.TargetPort, Segments: []RelaySegment{seg}})
			if ok && relayTargetProbeCapable(agent, now) && len(targets) > 0 {
				return seg, targets[0], true
			}
		}
	}
	return RelaySegment{}, "", false
}

// relayMigrationUpsertAllowed: traffic only moves forward for a rule that may
// run. A paused or blocked rule holds its migration until it may run again,
// unless the migration was planned for a stopped rule (Mode immediate).
func relayMigrationUpsertAllowed(s *State, rule UserRule, now int64) bool {
	route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
	return ok && relayMigrationUpsertAllowedForRoute(s, route, rule, now)
}
func relayMigrationUpsertAllowedForRoute(s *State, route Route, rule UserRule, now int64) bool {
	if rule.State != "active" && rule.State != "pending" {
		return false
	}
	agent, ok := LoadDoc[RelayAgent](s, "relay_agents", rule.Segments[0].AgentID)
	if !ok {
		return false
	}
	agent.Enabled = true
	action, _ := relayV2DesiredForRoute(s, agent, route, true, rule, now)
	return action == "upsert"
}

// relayAdvanceMigration moves a rule's topology change forward and archives
// leaving segments whose revoke is confirmed. It runs on every cleanup.
func relayAdvanceMigration(s *State, rule *UserRule, now int64) error {
	if len(rule.RetiringSegments) > 0 {
		left := make([]RetiringSegment, 0, len(rule.RetiringSegments))
		for _, r := range rule.RetiringSegments {
			if relaySegmentRevoked(r.RelaySegment) {
				// Revoke confirmed: keep its proof and release its port.
				if err := mergeRelayRuleArchive(s, r.effectiveRuleID(rule.ID), *rule, []RelaySegment{r.RelaySegment}); err != nil {
					return err
				}
				continue
			}
			left = append(left, r)
		}
		rule.RetiringSegments = left
		if len(left) == 0 {
			rule.RetiringSegments = nil
		}
	}
	m := rule.Migration
	if m == nil {
		return nil
	}
	if rule.State == "revoking" {
		relayAbandonMigration(rule, now, "rule_revoked", false)
		return nil
	}
	switch m.Stage {
	case "preparing_downstream":
		// Policy may have been relaxed between planning and the first sync.
		if m.PolicyPaused && relayMigrationUpsertAllowed(s, *rule, now) {
			m.Mode, m.PolicyPaused = "make_before_break", false
		}
		if m.Mode != "immediate" {
			if !relayMigrationReady(s, *rule, now) || !relayMigrationUpsertAllowed(s, *rule, now) {
				m.Stalled = m.Stalled || now > m.DeadlineAt
				return nil
			}
			if _, _, probe := relayMigrationNeedsProbe(s, *rule, now); probe {
				m.Stage, m.DeadlineAt, m.Stalled = "verifying_new_exit", now+m.deadlineSpan(), false
				return nil
			}
		}
		return relayMigrationCutover(s, rule, now)
	case "verifying_new_exit":
		if !relayMigrationReady(s, *rule, now) || !relayMigrationUpsertAllowed(s, *rule, now) {
			m.Stalled = m.Stalled || now > m.DeadlineAt
			return nil
		}
		// A node that can no longer run the check (an older program) is not
		// held back by it, as one that never could was not.
		if _, _, probe := relayMigrationNeedsProbe(s, *rule, now); m.ExitProbeVerified || !probe {
			return relayMigrationCutover(s, rule, now)
		}
		m.Stalled = m.Stalled || now > m.DeadlineAt || m.ProbeFailures >= relayProbeFailureLimit
		return nil
	case "tightening_acl":
		left := make([]ACLHold, 0, len(m.ACLHolds))
		for _, hold := range m.ACLHolds {
			if !relayWaitsSatisfied(*rule, hold.WaitUpstreams, hold.WaitRetired, now) {
				left = append(left, hold)
				continue
			}
			if seg := relayRuleFindSegment(rule, hold.Target); seg != nil && !relaySameSources(seg.Runtime.AllowedSources, hold.FinalSources) {
				seg.Runtime.AllowedSources = slices.Clone(hold.FinalSources)
				seg.FrontSourcesPending = true
				if rule.State == "active" {
					rule.State = "pending"
				}
			}
		}
		m.ACLHolds = left
		if len(left) == 0 {
			rule.Migration = nil
		}
	}
	return nil
}

// relayAbandonMigration ends a change before its cutover: prepared segments
// leave at once (they never carried traffic) and, when restore is set, kept
// segments widened for it return to their original sources.
func relayAbandonMigration(rule *UserRule, now int64, reason string, restore bool) {
	m := rule.Migration
	if m == nil {
		return
	}
	for _, seg := range m.PendingSegments {
		rule.RetiringSegments = append(rule.RetiringSegments, RetiringSegment{RelaySegment: seg, RetiredAt: now, Reason: reason, ForceRevoke: true})
	}
	if restore {
		restoreACL := func(ref SegmentRef, original []string) {
			if seg := relayRuleFindSegment(rule, ref); seg != nil && !relaySameSources(seg.Runtime.AllowedSources, original) {
				seg.Runtime.AllowedSources = append([]string{}, original...)
				seg.FrontSourcesPending = true
				if rule.State == "active" {
					rule.State = "pending"
				}
			}
		}
		for _, hold := range m.ACLHolds {
			restoreACL(hold.Target, hold.OriginalSources)
		}
		for _, acl := range m.WidenedACLs {
			restoreACL(acl.Target, acl.OriginalSources)
		}
	}
	rule.Migration = nil
	rule.TLSExpiresAt = relayRecomputeTLSExpiresAt(rule.Segments)
}

// relayCutoverWait is what "U has switched" means: U applied a command issued
// after the cutover, running (with the new targets) or confirmed stopped.
func relayCutoverWait(s *State, rule UserRule, seg RelaySegment) UpstreamCutoverWait {
	ruleID := seg.effectiveRuleID(rule.ID)
	generation := seg.ConfigGeneration
	if command, ok := LoadDoc[RelayV2Command](s, "relay_v2_commands", seg.AgentID+":"+ruleID); ok && command.Generation > generation {
		generation = command.Generation
	}
	return UpstreamCutoverWait{AgentID: seg.AgentID, DeployID: ruleID, RequiredGeneration: generation + 1}
}

// relayWaitsSatisfied reports whether every upstream has switched and every
// still-serving leaving segment is gone. A deleted rule carries no traffic to
// protect, whereas a paused rule may resume inside a retiring entry's grace
// period and must still wait for WaitRetired before narrowing or revoking.
func relayWaitsSatisfied(rule UserRule, waits []UpstreamCutoverWait, retired []SegmentRef, now int64) bool {
	if rule.State == "revoking" {
		return true
	}
	for _, w := range waits {
		seg := relayRuleFindSegment(&rule, SegmentRef{AgentID: w.AgentID, DeployID: w.DeployID})
		if seg == nil {
			continue // it left the rule since; it sends nothing anymore
		}
		if relaySegmentStopped(*seg, now) {
			// Confirmed stopped: it sends nothing, and it can only start again
			// with a command issued after the cutover. A segment already
			// stopped before the cutover may never get a newer command.
			continue
		}
		if w.RequiredGeneration <= 0 || seg.AppliedGeneration < w.RequiredGeneration {
			return false
		}
		if !(seg.AckState == "ready" && seg.LastCommandAction == "upsert" || seg.StopConfirmed && seg.AckState == "stopped") {
			return false
		}
	}
	for _, ref := range retired {
		for _, r := range rule.RetiringSegments {
			if r.AgentID == ref.AgentID && r.effectiveRuleID(rule.ID) == ref.DeployID && !relaySegmentRevoked(r.RelaySegment) {
				return false
			}
		}
	}
	return true
}

// relayRetiringAction is the command a leaving segment gets: the rule's
// policy while it may still carry traffic, then revoke once nothing can send
// it any (or the rule is being deleted).
func relayRetiringAction(s *State, agent RelayAgent, rule UserRule, r RetiringSegment, now int64) (string, string) {
	action, reason := relayV2Desired(s, agent, rule, now)
	if action == "revoke" {
		return action, reason
	}
	if r.ForceRevoke {
		return "revoke", "topology_retired"
	}
	if r.GraceUntil > now {
		return action, reason
	}
	if relayWaitsSatisfied(rule, r.WaitUpstreams, r.WaitRetired, now) {
		return "revoke", "topology_retired"
	}
	return action, reason
}

// relayMigrationCutover switches the running topology: kept segments take
// their new fields in place with their command history, prepared segments
// join in TargetOrder, and left segments start leaving behind exact barriers.
func relayMigrationCutover(s *State, rule *UserRule, now int64) error {
	m := rule.Migration
	stall := func(message string) error {
		m.Stalled, m.ProbeMessage = true, message
		return nil
	}
	route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
	if !ok || normalizeRelayRoute(s, &route) != nil {
		return stall("线路不存在或无效")
	}
	stages := relayRouteStages(route)
	oldLayers, err := relaySegmentLayers(rule.Segments)
	if err != nil {
		return stall(err.Error())
	}
	segs := make([]RelaySegment, 0, len(m.TargetOrder))
	keptRef := map[SegmentRef]bool{}
	for _, ref := range m.TargetOrder {
		found := false
		// segments: active-only (kept segments are looked up in the running topology)
		for _, seg := range rule.Segments {
			if relaySegmentRefOf(*rule, seg) == ref {
				segs, found = append(segs, seg), true
				keptRef[ref] = true
				break
			}
		}
		if !found {
			for _, seg := range m.PendingSegments {
				if seg.AgentID == ref.AgentID && seg.DeployID == ref.DeployID {
					segs, found = append(segs, seg), true
					break
				}
			}
		}
		if !found {
			return stall("切换目标段缺失")
		}
	}
	layout := make([][]*RelaySegment, len(stages))
	pos := 0
	for i, stage := range stages {
		for _, id := range stage.AgentIDs {
			if pos >= len(segs) || segs[pos].AgentID != id {
				return stall("线路在切换期间再次变化，请取消后重新保存")
			}
			layout[i] = append(layout[i], &segs[pos])
			pos++
		}
	}
	if pos != len(segs) {
		return stall("线路在切换期间再次变化，请取消后重新保存")
	}
	entrySources, err := relayEntrySources(*rule, route)
	if err != nil {
		return stall(err.Error())
	}
	finalTargets := slices.Clone(rule.Segments[oldLayers[len(oldLayers)-1][0]].Runtime.Targets)
	fields, err := relayLayoutTopology(s, *rule, route, stages, layout, finalTargets, entrySources)
	if err != nil {
		return stall(err.Error())
	}
	held := map[SegmentRef]bool{}
	for _, hold := range m.ACLHolds {
		held[hold.Target] = true
	}
	changed := map[SegmentRef]bool{}
	for i := range segs {
		seg := &segs[i]
		ref := relaySegmentRefOf(*rule, *seg)
		before := relayFieldsOf(*seg)
		f := fields[seg]
		if held[ref] {
			// It narrows only once its old upstreams have switched.
			f.AllowedSources = seg.Runtime.AllowedSources
		}
		if !relaySameFields(before, f) {
			relaySetFields(seg, f, true)
			seg.FrontSourcesPending = true
			if keptRef[ref] {
				changed[ref] = true
			}
		}
	}

	// Barriers. An old upstream U of a leaving or narrowing segment stops
	// sending to it when: U is kept and has applied a command issued after
	// this cutover; U is a leaving old entry and its revoke is confirmed
	// (after its grace period, if any); otherwise (U leaves too) when U's own
	// upstreams have.
	oldLayerOf := map[int]int{}
	for li, layer := range oldLayers {
		for _, idx := range layer {
			oldLayerOf[idx] = li
		}
	}
	graceUntil := int64(0)
	if m.GraceHours > 0 {
		graceUntil = now + int64(m.GraceHours)*3600*1000
	}
	type waits struct {
		upstreams []UpstreamCutoverWait
		retired   []SegmentRef
	}
	var waitsFor func(idx int) waits
	waitsFor = func(idx int) waits {
		seg := rule.Segments[idx]
		ref := relaySegmentRefOf(*rule, seg)
		if keptRef[ref] {
			if !changed[ref] {
				return waits{}
			}
			return waits{upstreams: []UpstreamCutoverWait{relayCutoverWait(s, *rule, seg)}}
		}
		if oldLayerOf[idx] == 0 {
			// A leaving entry may still take clients until its own revoke is
			// confirmed, grace period or not: what it forwards to waits for that.
			return waits{retired: []SegmentRef{ref}}
		}
		var out waits
		for _, up := range oldLayers[oldLayerOf[idx]-1] {
			w := waitsFor(up)
			out.upstreams = append(out.upstreams, w.upstreams...)
			out.retired = append(out.retired, w.retired...)
		}
		return out
	}
	dedupe := func(w waits) waits {
		var out waits
		for _, u := range w.upstreams {
			if !slices.Contains(out.upstreams, u) {
				out.upstreams = append(out.upstreams, u)
			}
		}
		for _, r := range w.retired {
			if !slices.Contains(out.retired, r) {
				out.retired = append(out.retired, r)
			}
		}
		return out
	}
	var retiring []RetiringSegment
	// segments: active-only (the leaving segments are the running ones not kept)
	for idx, seg := range rule.Segments {
		ref := relaySegmentRefOf(*rule, seg)
		if keptRef[ref] {
			continue
		}
		r := RetiringSegment{RelaySegment: seg, RetiredAt: now, Reason: "topology_changed"}
		if oldLayerOf[idx] == 0 {
			r.GraceUntil = graceUntil
		} else {
			var w waits
			for _, up := range oldLayers[oldLayerOf[idx]-1] {
				next := waitsFor(up)
				w.upstreams = append(w.upstreams, next.upstreams...)
				w.retired = append(w.retired, next.retired...)
			}
			w = dedupe(w)
			r.WaitUpstreams, r.WaitRetired = w.upstreams, w.retired
		}
		retiring = append(retiring, r)
	}
	newLayerOf := map[SegmentRef]int{}
	for li, layer := range layout {
		for _, seg := range layer {
			newLayerOf[relaySegmentRefOf(*rule, *seg)] = li
		}
	}
	for i := range m.ACLHolds {
		hold := &m.ACLHolds[i]
		var oldIdx = -1
		// segments: active-only (locates the held segment in the old running topology)
		for idx, seg := range rule.Segments {
			if relaySegmentRefOf(*rule, seg) == hold.Target {
				oldIdx = idx
			}
		}
		if oldIdx < 0 || oldLayerOf[oldIdx] == 0 {
			continue
		}
		newUp := map[SegmentRef]bool{}
		if li := newLayerOf[hold.Target]; li > 0 {
			for _, seg := range layout[li-1] {
				newUp[relaySegmentRefOf(*rule, *seg)] = true
			}
		}
		var w waits
		for _, up := range oldLayers[oldLayerOf[oldIdx]-1] {
			if newUp[relaySegmentRefOf(*rule, rule.Segments[up])] {
				continue
			}
			next := waitsFor(up)
			w.upstreams = append(w.upstreams, next.upstreams...)
			w.retired = append(w.retired, next.retired...)
		}
		w = dedupe(w)
		hold.WaitUpstreams, hold.WaitRetired = w.upstreams, w.retired
	}

	rule.Segments = segs
	rule.TLSExpiresAt = relayRecomputeTLSExpiresAt(rule.Segments)
	rule.RetiringSegments = append(rule.RetiringSegments, retiring...)
	rule.Version++
	// segments: active-only (stamps the new running topology with the new version)
	for i := range rule.Segments {
		rule.Segments[i].Runtime.Version = rule.Version
	}
	if m.EntryPort > 0 {
		if rule.HasFront {
			rule.FrontReprovisionNeeded = true
			rule.EntryAddressUpdatedAt = now
		} else {
			if m.SealedConfig != "" {
				rule.SealedConfig = m.SealedConfig
			}
			rule.EntryAddress, rule.EntryPort, rule.EntryAddressUpdatedAt = m.EntryAddress, m.EntryPort, now
		}
	}
	if rule.State == "active" {
		rule.State = "pending"
	}
	m.WidenedACLs = nil
	m.PendingSegments, m.SealedConfig, m.Stalled, m.ProbeMessage = nil, "", false, ""
	if len(m.ACLHolds) == 0 {
		rule.Migration = nil
		return nil
	}
	m.Stage = "tightening_acl"
	return nil
}
