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
// change; it narrows to FinalSources once its old upstreams can no longer
// send to it, or returns to OriginalSources if the change is cancelled.
type ACLHold struct {
	Target          SegmentRef            `json:"target"`
	FinalSources    []string              `json:"finalSources"`
	OriginalSources []string              `json:"originalSources"`
	WaitUpstreams   []UpstreamCutoverWait `json:"waitUpstreams,omitempty"`
	// WaitRetired are leaving segments that still serve (an old entry in its
	// grace period) and must be revoked first.
	WaitRetired []SegmentRef `json:"waitRetired,omitempty"`
}

// RetiringSegment left the running topology and keeps its port until its
// node confirms the revoke. Until the revoke is issued it may still carry
// traffic (an upstream not yet cut over, or an old entry in its grace
// period), so it follows the rule's policy like a running segment.
type RetiringSegment struct {
	RelaySegment
	RetiredAt     int64                 `json:"retiredAt"`
	Reason        string                `json:"reason"`
	WaitUpstreams []UpstreamCutoverWait `json:"waitUpstreams,omitempty"`
	WaitRetired   []SegmentRef          `json:"waitRetired,omitempty"`
	GraceUntil    int64                 `json:"graceUntil,omitempty"`
	ForceRevoke   bool                  `json:"forceRevoke,omitempty"`
}

// ACLRestore records an outright widening without a post-cutover hold.
type ACLRestore struct {
	Target          SegmentRef `json:"target"`
	OriginalSources []string   `json:"originalSources"`
}

// RuleMigration is a topology change in progress. PendingSegments holds only
// new segments: kept segments stay in rule.Segments with their command and
// ACK history, and are changed in place when traffic moves.
type RuleMigration struct {
	ID                 string         `json:"id"`
	TargetRouteVer     int64          `json:"targetRouteVer"`
	Mode               string         `json:"mode"`
	Stage              string         `json:"stage"`
	StartedAt          int64          `json:"startedAt"`
	DeadlineAt         int64          `json:"deadlineAt"`
	Stalled            bool           `json:"stalled,omitempty"`
	PendingSegments    []RelaySegment `json:"pendingSegments,omitempty"`
	TargetOrder        []SegmentRef   `json:"targetOrder,omitempty"`
	ACLRestoreRecorded bool           `json:"aclRestoreRecorded,omitempty"`
	WidenedACLs        []ACLRestore   `json:"widenedAcls,omitempty"`
	PolicyPaused       bool           `json:"policyPaused,omitempty"`
	ACLHolds           []ACLHold      `json:"aclHolds,omitempty"`
	ExitProbeVerified  bool           `json:"exitProbeVerified,omitempty"`
	// GraceHours keeps a replaced entry serving after the cutover, so
	// configurations already downloaded keep working for that long.
	GraceHours int `json:"graceHours,omitempty"`
	// A new entry changes what the member's configuration points at: the
	// cutover installs SealedConfig (prepared at planning, the target and
	// credentials unchanged) with EntryAddress and EntryPort.
	SealedConfig string `json:"sealedConfig,omitempty"`
	EntryAddress string `json:"entryAddress,omitempty"`
	EntryPort    int    `json:"entryPort,omitempty"`
	// ProbeFailures counts failed checks of the new exit (Stage
	// verifying_new_exit); a failure stalls the change, the old path running.
	ProbeFailures int    `json:"probeFailures,omitempty"`
	ProbeMessage  string `json:"probeMessage,omitempty"`
	// ExitCount is how many of the last TargetOrder entries are exits; every
	// new one able to run the check is checked, each listed in VerifiedExits
	// once it passed.
	ExitCount     int          `json:"exitCount,omitempty"`
	VerifiedExits []SegmentRef `json:"verifiedExits,omitempty"`
	// DeadlineMS is how long a stage may take before the change counts as
	// stalled, scaled to the batch it was saved with (relayMigrationDeadlineMS
	// at least).
	DeadlineMS int64 `json:"deadlineMs,omitempty"`
}

// deadlineSpan is how long one stage of m may take.
func (m *RuleMigration) deadlineSpan() int64 {
	return max(relayMigrationDeadlineMS, m.DeadlineMS)
}

// RuleFrontOp is a customer front being attached to an existing rule
// ("attach") or replaced ("reprovision"). The SSH credentials stay in the
// worker's memory; TaskID is the front task once dispatched.
type RuleFrontOp struct {
	ID                 string   `json:"id"`
	Kind               string   `json:"kind"`
	FrontHost          string   `json:"frontHost"`
	TargetHost         string   `json:"targetHost"`
	TargetPort         int      `json:"targetPort"`
	TaskID             string   `json:"taskId,omitempty"`
	StartedAt          int64    `json:"startedAt"`
	DispatchedAt       int64    `json:"dispatchedAt,omitempty"`
	PrevState          string   `json:"prevState"`
	PrevAllowedSources []string `json:"prevAllowedSources,omitempty"`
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
// segments whose revoke has not been issued, since those may still carry
// traffic (an old entry in its grace period, or a segment whose upstream has
// not cut over yet). A rate, entitlement or version change reaches all of
// them, so none keeps serving on stale terms. now is kept for callers that
// may later bound the visit by time.
func relayRuleEachLiveSegment(rule *UserRule, now int64, visit func(*RelaySegment)) {
	_ = now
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
		if rule.RetiringSegments[i].LastCommandAction != "revoke" {
			visit(&rule.RetiringSegments[i].RelaySegment)
		}
	}
}

// relaySegmentRefOf names a segment by node and v2 identity.
func relaySegmentRefOf(rule UserRule, seg RelaySegment) SegmentRef {
	return SegmentRef{AgentID: seg.AgentID, DeployID: seg.effectiveRuleID(rule.ID)}
}

// relayRuleFindSegment finds a running or prepared segment by reference.
func relayRuleFindSegment(rule *UserRule, ref SegmentRef) *RelaySegment {
	var found *RelaySegment
	relayRuleEachSegment(rule, func(seg *RelaySegment) {
		if found == nil && seg.AgentID == ref.AgentID && seg.effectiveRuleID(rule.ID) == ref.DeployID {
			found = seg
		}
	})
	return found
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
	return relayCheckCatalogUsage(s, planned, nil)
}

func relayCheckCatalogUsage(s *State, planned, usage map[string]int) error {
	for agentID, added := range planned {
		if added <= 0 {
			continue
		}
		used, cached := usage[agentID]
		if !cached {
			used = relayAgentCatalogUsage(s, agentID)
			if usage != nil {
				usage[agentID] = used
			}
		}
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
