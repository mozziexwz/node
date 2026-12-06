package control

import (
	"slices"
)

// relay_rule_archive keeps the stop proof of every v2 identity a rule ever
// ran, keyed by that identity: the business rule ID for segments created
// with the rule, a segment's DeployID for one added by a topology change.
// Retirement (relay_retirement.go) finds the archive of each revoke by the
// command's rule ID and expects exactly one matching segment per node.

// relayArchiveRecord is the archive document of one identity: the rule's
// sanitized fields, its ID replaced by the identity, State "revoked", and no
// configuration, topology change or front operation.
func relayArchiveRecord(rule UserRule, id string) UserRule {
	archived := relaySanitizedRule(rule)
	archived.ID, archived.State, archived.SealedConfig = id, "revoked", ""
	archived.Migration, archived.RetiringSegments, archived.FrontOp = nil, nil, nil
	archived.Segments = nil
	archived.BusinessRuleID = ""
	if id != rule.ID {
		// Usage is counted on the business rule; a record kept for a
		// segment's own identity names that rule instead.
		archived.BusinessRuleID = rule.ID
		archived.TrafficBytes, archived.InputBytes, archived.OutputBytes = 0, 0, 0
	}
	return archived
}

// mergeRelayRuleArchive adds stopped segments to the archive of identity id.
// An existing record keeps its segments: a node that left earlier must not
// lose its stop proof when another segment of the same identity is archived.
// A segment already recorded for the same node and runtime ID is replaced by
// the newer proof.
func mergeRelayRuleArchive(s *State, id string, rule UserRule, segments []RelaySegment) error {
	archived := relayArchiveRecord(rule, id)
	if old, ok := LoadDoc[UserRule](s, "relay_rule_archive", id); ok {
		archived.Segments = append(archived.Segments, old.Segments...)
		if id != rule.ID {
			archived.TrafficBytes, archived.InputBytes, archived.OutputBytes = old.TrafficBytes, old.InputBytes, old.OutputBytes
		}
	}
	for _, seg := range sanitizeRelaySegments(segments) {
		replaced := false
		// segments: active-only (an archive record holds only stopped segments in this list)
		for i := range archived.Segments {
			if archived.Segments[i].AgentID == seg.AgentID && archived.Segments[i].Runtime.ID == seg.Runtime.ID {
				archived.Segments[i], replaced = seg, true
			}
		}
		if !replaced {
			archived.Segments = append(archived.Segments, seg)
		}
	}
	return SaveDoc(s, "relay_rule_archive", id, archived)
}

// archiveRevokedRule writes a deleted rule's final archive: its segments
// grouped by the identity each ran as, every group merged into its own
// record. The business record is always written, segments or not, so the
// rule's usage stays on record.
func archiveRevokedRule(s *State, rule UserRule) error {
	groups := map[string][]RelaySegment{rule.ID: nil}
	for _, seg := range relayRuleAllSegments(rule) {
		id := seg.effectiveRuleID(rule.ID)
		groups[id] = append(groups[id], seg)
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := mergeRelayRuleArchive(s, id, rule, groups[id]); err != nil {
			return err
		}
	}
	return nil
}
