package control

import (
	"errors"
	"net/netip"
	"slices"
)

// relayRouteStages is the layer layout every rule of a route is built from:
// the entry, then, for a tunnel, its middle hops and the exit candidates.
// Segments are created layer by layer, candidates in route order.
func relayRouteStages(route Route) []RouteStage {
	stages := []RouteStage{{AgentIDs: []string{route.EntryAgentID}, Protocol: "tcp", Strategy: "round"}}
	if route.Type != "port_forward" && (len(route.Hops) > 0 || len(route.Exit.AgentIDs) != 1 || route.Exit.AgentIDs[0] != route.EntryAgentID) {
		stages = append(stages, route.Hops...)
		stages = append(stages, route.Exit)
	}
	return stages
}

// relayFrontAllowedSources is the entry ACL of a rule behind a customer front.
// Some lines (IX, NAT gateways) rewrite the front's address before it reaches
// the entry; such a route admits any source there, like an entry without a
// front. Hops after the entry follow relayStageAllowedSources, and the Agent's
// own GOST admits only its local guard.
func relayFrontAllowedSources(front string, allowAny bool) []string {
	if allowAny {
		return []string{}
	}
	return []string{front}
}

// relayStageAllowedSources is the ACL of a hop after the entry: the registered
// addresses of every candidate in the previous layer. A route whose previous
// layers leave through rotating egress IPs or a dynamic NAT pool admits any
// source there instead; its rules are billed at the exit, which every path to
// the target crosses, so an open hop cannot carry unbilled traffic.
func relayStageAllowedSources(s *State, stages []RouteStage, stage int, allowAny bool) []string {
	sources := []string{}
	if allowAny {
		return sources
	}
	for _, previousID := range stages[stage-1].AgentIDs {
		previous, _ := LoadDoc[RelayAgent](s, "relay_agents", previousID)
		sources = append(sources, relayNodeAddresses(previous)...)
	}
	return sources
}

// relayRuleStages maps each segment of a rule to its layer in the route.
func relayRuleStages(rule UserRule, stages []RouteStage) ([]int, bool) {
	out := make([]int, 0, len(rule.Segments))
	for stage, layer := range stages {
		for _, id := range layer.AgentIDs {
			if len(out) == len(rule.Segments) || rule.Segments[len(out)].AgentID != id {
				return nil, false
			}
			out = append(out, stage)
		}
	}
	return out, len(out) == len(rule.Segments)
}

// relayRuleBilledAtExit reports whether only the rule's exit layer bills, as
// every rule created since the billing point moved there does. Rules from
// before bill at their entry and keep doing so: an Agent running a segment
// under an unchanged RuntimeHash would take its process's whole cumulative
// count as new usage if that segment started billing in place.
func relayRuleBilledAtExit(rule UserRule, layers []int, exit int) bool {
	// segments: active-only (layers maps the running topology)
	for i, seg := range rule.Segments {
		if seg.Runtime.Billing != (layers[i] == exit) {
			return false
		}
	}
	return true
}

// relaySameSources compares two ACLs as RuntimeHash does: order is irrelevant
// and nil equals empty.
func relaySameSources(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// relayRuleFrontHost is the rule's registered front IP, verbatim, so restoring
// it reproduces the policy the Agent already ran. Rules created before
// FrontHost existed hold it as their client-facing entry once deployed, and as
// the only entry source while the front is still being deployed.
func relayRuleFrontHost(rule UserRule, seg RelaySegment) (string, error) {
	front := rule.FrontHost
	if front == "" && rule.HasFront {
		front = rule.EntryAddress
	}
	if front == "" && len(seg.Runtime.AllowedSources) > 0 {
		front = seg.Runtime.AllowedSources[0]
	}
	if ip, err := netip.ParseAddr(front); err != nil || ip.Zone() != "" {
		return "", errors.New("前置机登记 IP 无效")
	}
	return front, nil
}

// updateRelayRuleSources applies a route's source switches to one rule: the
// front switch to the entry of a fronted rule, the hop switch to every segment
// after the entry. Only segments whose ACL changes are re-issued; each keeps
// its rule ID and port and restarts with its next sync, and the rule is not
// active again before those ACKs.
func updateRelayRuleSources(s *State, rule *UserRule, route Route, front, hops bool) error {
	stages := relayRouteStages(route)
	exit := len(stages) - 1
	front = front && (rule.HasFront || rule.State == "awaiting_front")
	hops = hops && exit > 0
	if rule.State == "revoking" || len(rule.Segments) == 0 || !front && !hops {
		return nil
	}
	if rule.Migration != nil {
		return errors.New("关联规则正在切换节点，请在切换完成后再更新源 IP 设置：" + relayRuleAssociation(s, *rule))
	}
	if rule.FrontOp != nil {
		return errors.New("关联规则的客户前置机正在部署，请等待完成或失败后再更新源 IP 设置：" + relayRuleAssociation(s, *rule))
	}
	if rule.Segments[0].AgentID != route.EntryAgentID {
		return errors.New("关联规则的入口与线路入口不一致，请先处理关联用户配置：" + relayRuleAssociation(s, *rule))
	}
	layers, ok := relayRuleStages(*rule, stages)
	if !ok && hops {
		return errors.New("关联规则的节点与线路分层不一致，请先处理关联用户配置：" + relayRuleAssociation(s, *rule))
	}
	if !ok {
		// Only the entry is rewritten; leave every other segment as it is.
		layers = make([]int, len(rule.Segments))
		for i := 1; i < len(layers); i++ {
			layers[i] = -1
		}
	}
	if hops && route.AllowAnyHopSource && !relayRuleBilledAtExit(*rule, layers, exit) {
		return errors.New("关联的历史多跳规则仍按入口计费，为防止绕过计费或切换计费点重复扣费，请先清理并重建关联规则后再开启跳间不限源 IP：" + relayRuleAssociation(s, *rule))
	}
	sources := make([][]string, len(rule.Segments))
	changed := false
	// segments: active-only (source switches apply to the running topology; a migration was refused above)
	for i := range rule.Segments {
		seg := &rule.Segments[i]
		sources[i] = seg.Runtime.AllowedSources
		if layers[i] == 0 && front {
			// Record the front before an open ACL drops the only copy of it.
			host, err := relayRuleFrontHost(*rule, *seg)
			if err == nil {
				rule.FrontHost = host
			} else if !route.AllowAnyFrontSource {
				return errors.New("无法找回关联规则的前置机 IP，不能恢复仅放行前置机：" + relayRuleAssociation(s, *rule))
			}
			sources[i] = relayFrontAllowedSources(host, route.AllowAnyFrontSource)
		} else if layers[i] > 0 && hops {
			sources[i] = relayStageAllowedSources(s, stages, layers[i], route.AllowAnyHopSource)
		}
		changed = changed || !relaySameSources(seg.Runtime.AllowedSources, sources[i])
	}
	if !changed {
		return nil
	}
	if relayRecoveryRequired(s, *rule) {
		return errors.New("关联规则正在恢复核对，请在恢复后更新源 IP 设置：" + relayRuleAssociation(s, *rule))
	}
	// segments: active-only (applies the sources computed for the running topology above)
	for i := range rule.Segments {
		seg := &rule.Segments[i]
		if !relaySameSources(seg.Runtime.AllowedSources, sources[i]) {
			// A ready ACK for the previous policy cannot confirm this edit.
			seg.Runtime.AllowedSources = sources[i]
			seg.FrontSourcesPending = true
		}
	}
	if rule.State == "active" {
		rule.State = "pending"
	}
	return nil
}
