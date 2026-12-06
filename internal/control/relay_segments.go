package control

import (
	"fmt"
	"strings"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// A rule's segments are not only its running topology. A topology change
// prepares new segments before traffic moves to them and keeps the segments
// it leaves until their nodes confirm the revoke. Every one of them holds a
// port and a retained catalogue record on its node, so resource, protection,
// recovery and evidence checks must see all of them: relayRuleAllSegments.
// Code that acts on the running topology alone may range over rule.Segments,
// and says why in a "segments: active-only (...)" comment
// (relay_segments_guard_test.go enforces it).

// SegmentRef names one segment: the node and the v2 rule identity it runs
// under there. A node can hold two segments of one rule while its role
// changes, so a node ID alone is ambiguous.
type SegmentRef struct {
	AgentID  string `json:"agentId"`
	DeployID string `json:"deployId"`
}

// UpstreamCutoverWait is one upstream segment that must confirm, at or after
// RequiredGeneration, that it no longer forwards to a leaving segment. Zero
// means the cutover command has not been issued yet and never counts as met.
type UpstreamCutoverWait struct {
	AgentID            string `json:"agentId"`
	DeployID           string `json:"deployId"`
	RequiredGeneration int64  `json:"requiredGeneration"`
}

// ACLHold is a kept segment whose source list was widened for a topology
// change; it narrows to FinalSources once its upstreams have cut over, or
// returns to OriginalSources if the change is cancelled.
type ACLHold struct {
	Target          SegmentRef            `json:"target"`
	FinalSources    []string              `json:"finalSources"`
	OriginalSources []string              `json:"originalSources"`
	WaitUpstreams   []UpstreamCutoverWait `json:"waitUpstreams"`
}

// RetiringSegment left the running topology and keeps its port until its
// node confirms the revoke. Before GraceUntil it still serves (an old entry
// during an entry change) and follows the rule's policy like a running one.
type RetiringSegment struct {
	RelaySegment
	RetiredAt     int64                 `json:"retiredAt"`
	Reason        string                `json:"reason"`
	WaitUpstreams []UpstreamCutoverWait `json:"waitUpstreams,omitempty"`
	GraceUntil    int64                 `json:"graceUntil,omitempty"`
	ForceRevoke   bool                  `json:"forceRevoke,omitempty"`
}

// RuleMigration is a topology change in progress. PendingSegments holds only
// new segments: kept segments stay in rule.Segments with their command and
// ACK history, and are changed in place when traffic moves.
type RuleMigration struct {
	ID                string         `json:"id"`
	TargetRouteVer    int64          `json:"targetRouteVer"`
	Mode              string         `json:"mode"`
	Stage             string         `json:"stage"`
	StartedAt         int64          `json:"startedAt"`
	DeadlineAt        int64          `json:"deadlineAt"`
	Stalled           bool           `json:"stalled,omitempty"`
	PendingSegments   []RelaySegment `json:"pendingSegments,omitempty"`
	TargetOrder       []SegmentRef   `json:"targetOrder,omitempty"`
	ACLHolds          []ACLHold      `json:"aclHolds,omitempty"`
	ExitProbeVerified bool           `json:"exitProbeVerified,omitempty"`
}

// effectiveRuleID is the v2 rule identity the segment runs under on its
// node: its own DeployID, or the business rule ID for every segment created
// before DeployIDs existed.
func (seg RelaySegment) effectiveRuleID(businessRuleID string) string {
	if seg.DeployID != "" {
		return seg.DeployID
	}
	return businessRuleID
}

// relaySegmentRevoked is the only proof that releases a leaving segment's
// port: a confirmed revoke. A confirmed pause is not enough, because a paused
// rule can resume on the same identity.
func relaySegmentRevoked(seg RelaySegment) bool {
	return seg.ProtocolVersion == relayruntime.ProtocolV2 && seg.LastCommandAction == "revoke" && seg.StopConfirmed && seg.ConfigGeneration > 0 && seg.AppliedGeneration == seg.ConfigGeneration && seg.AckState == "stopped"
}

// relayRuleAllSegments lists every segment the rule may still hold on a node:
// running, being prepared and leaving. The lists never share a segment, so a
// duplicate here is a data error that integrity checks must still see.
func relayRuleAllSegments(rule UserRule) []RelaySegment {
	pending := 0
	if rule.Migration != nil {
		pending = len(rule.Migration.PendingSegments)
	}
	out := make([]RelaySegment, 0, len(rule.Segments)+pending+len(rule.RetiringSegments))
	out = append(out, rule.Segments...)
	if rule.Migration != nil {
		out = append(out, rule.Migration.PendingSegments...)
	}
	for _, retiring := range rule.RetiringSegments {
		out = append(out, retiring.RelaySegment)
	}
	return out
}

// relayRuleEachSegment visits every segment of the rule in place.
func relayRuleEachSegment(rule *UserRule, visit func(*RelaySegment)) {
	// segments: active-only (the running list is one of the three visited here)
	for i := range rule.Segments {
		visit(&rule.Segments[i])
	}
	if rule.Migration != nil {
		for i := range rule.Migration.PendingSegments {
			visit(&rule.Migration.PendingSegments[i])
		}
	}
	for i := range rule.RetiringSegments {
		visit(&rule.RetiringSegments[i].RelaySegment)
	}
}

// relayRuleEachLiveSegment visits the segments that run under the rule's
// current policy: the running topology, segments being prepared, and leaving
// segments still inside a grace period. A rate, entitlement or version change
// reaches all of them, so none keeps serving on stale terms.
func relayRuleEachLiveSegment(rule *UserRule, now int64, visit func(*RelaySegment)) {
	// segments: active-only (the running list is one of the lists visited here)
	for i := range rule.Segments {
		visit(&rule.Segments[i])
	}
	if rule.Migration != nil {
		for i := range rule.Migration.PendingSegments {
			visit(&rule.Migration.PendingSegments[i])
		}
	}
	for i := range rule.RetiringSegments {
		if rule.RetiringSegments[i].GraceUntil > now {
			visit(&rule.RetiringSegments[i].RelaySegment)
		}
	}
}

// relayRuleOwnsV2ID reports whether a v2 rule identity reported by a node
// belongs to this rule.
func relayRuleOwnsV2ID(rule UserRule, id string) bool {
	if rule.ID == id {
		return true
	}
	for _, seg := range relayRuleAllSegments(rule) {
		if seg.effectiveRuleID(rule.ID) == id {
			return true
		}
	}
	return false
}

// A node keeps at most 4096 configuration and revoke records and never
// deletes a tombstone to make room (docs/relay-recovery.md); a full catalogue
// silently holds back new rules. New identities stop well before that.
const (
	relayAgentCatalogLimit    = 4096
	relayAgentCatalogHardStop = 4000
	relayAgentCatalogWarn     = 3200
)

// relayAgentCatalogUsage counts the rule identities a node holds or is about
// to hold: every identity it was ever sent, and every segment on it, issued
// or not. A command key is "<agentID>:<ruleID>".
func relayAgentCatalogUsage(s *State, agentID string) int {
	ids := map[string]bool{}
	prefix := agentID + ":"
	for key := range s.Docs["relay_v2_commands"] {
		if strings.HasPrefix(key, prefix) {
			ids[key[len(prefix):]] = true
		}
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		for _, seg := range relayRuleAllSegments(rule) {
			if seg.AgentID == agentID {
				ids[seg.effectiveRuleID(rule.ID)] = true
			}
		}
	}
	return len(ids)
}

// relayCheckAgentCatalogs refuses new identities on any node that would reach
// the hard stop. planned maps a node to the identities about to be added.
func relayCheckAgentCatalogs(s *State, planned map[string]int) error {
	for agentID, added := range planned {
		if added <= 0 {
			continue
		}
		used := relayAgentCatalogUsage(s, agentID)
		if used+added >= relayAgentCatalogHardStop {
			name := agentID
			if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", agentID); ok {
				name = relayAgentLabel(agent)
			}
			return fmt.Errorf("节点「%s」的配置与撤销记录已有 %d 条，接近单节点 %d 条上限（不会自动清理），暂不能再增加新配置；请先退役旧节点身份并按受控维护流程处理", name, used, relayAgentCatalogLimit)
		}
	}
	return nil
}
