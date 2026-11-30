package control

import (
	"errors"
	"net/netip"
	"slices"
)

// relayFrontAllowedSources is the entry ACL of a rule behind a customer front.
// Some lines (IX, NAT gateways) rewrite the front's address before it reaches
// the entry; such a route admits any source there, like an entry without a
// front. Downstream hops always admit only the previous hop, and the Agent's
// own GOST only its local guard.
func relayFrontAllowedSources(front string, allowAny bool) []string {
	if allowAny {
		return []string{}
	}
	return []string{front}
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

// updateRelayFrontSources applies the route's front source switch to the entry
// hop of one fronted rule. The entry keeps its rule ID and port; it restarts
// with its next sync, and the rule is not active again before that ACK.
func updateRelayFrontSources(s *State, rule *UserRule, route Route) error {
	if rule.State == "revoking" || !rule.HasFront && rule.State != "awaiting_front" || len(rule.Segments) == 0 {
		return nil
	}
	seg := &rule.Segments[0]
	if seg.AgentID != route.EntryAgentID {
		return errors.New("关联规则的入口与线路入口不一致，请先处理关联用户配置：" + relayRuleAssociation(s, *rule))
	}
	// Record the front before an open ACL drops the only copy of it.
	front, err := relayRuleFrontHost(*rule, *seg)
	if err == nil {
		rule.FrontHost = front
	} else if !route.AllowAnyFrontSource {
		return errors.New("无法找回关联规则的前置机 IP，不能恢复仅放行前置机：" + relayRuleAssociation(s, *rule))
	}
	sources := relayFrontAllowedSources(front, route.AllowAnyFrontSource)
	if slices.Equal(seg.Runtime.AllowedSources, sources) {
		return nil
	}
	if relayRecoveryRequired(s, *rule) {
		return errors.New("关联规则正在恢复核对，请在恢复后更新前置入口源 IP 设置：" + relayRuleAssociation(s, *rule))
	}
	seg.Runtime.AllowedSources = sources
	seg.FrontSourcesPending = true
	if rule.State == "active" {
		rule.State = "pending"
	}
	return nil
}
