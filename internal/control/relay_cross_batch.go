package control

import (
	"errors"
	"slices"
	"sort"
)

const (
	relayBatchCollection = "relay_cross_migrations"
	relayBatchHistory    = "relay_cross_migration_history"
	relayBatchLimit      = 500
)

// Store only identifiers, options and the initial decisions. Read live
// progress from those exact pairs, never from today's membership of a route.
type RelayCrossMigrationBatch struct {
	ID            string                    `json:"id"`
	SourceRouteID string                    `json:"sourceRouteId"`
	TargetRouteID string                    `json:"targetRouteId"`
	GraceHours    int                       `json:"graceHours"`
	RuleIDs       []string                  `json:"ruleIds,omitempty"`
	CreatedAt     int64                     `json:"createdAt"`
	Items         []relayCrossMigrationItem `json:"items,omitempty"`
	Skipped       []relayCrossMigrationItem `json:"skipped,omitempty"`
	Failed        []relayCrossMigrationItem `json:"failed,omitempty"`
}

var errRelayBatchConflict = errors.New("批次号已绑定原迁移参数，更换目标线路、过渡时长或规则范围请使用新批次号")

func (batch RelayCrossMigrationBatch) report(s *State, idx *relayRuleIndex, now int64) relayCrossMigrationReport {
	report := newRelayCrossMigrationReport(batch.ID)
	report.Skipped = append(report.Skipped, batch.Skipped...)
	report.Failed = append(report.Failed, batch.Failed...)
	for _, item := range batch.Items {
		src := idx.byID[item.RuleID]
		if src == nil {
			if archived, ok := LoadDoc[UserRule](s, "relay_rule_archive", item.RuleID); ok && archived.State == "revoked" && archived.CrossMigrationID == batch.ID && archived.MigratedToRuleID == item.TargetRuleID {
				report.Completed = append(report.Completed, item)
				continue
			}
		}
		if src == nil || src.CrossMigrationID != batch.ID || src.MigratedToRuleID != item.TargetRuleID {
			item.Reason = "原迁移关系已解除"
			report.Failed = append(report.Failed, item)
			continue
		}
		relayCrossMigrationStatus(s, &report, src, idx.byID[item.TargetRuleID], now)
	}
	return report
}

// Pre-upgrade pairs have no snapshot. Only reconstruct provable pairs,
// refusing conflicting or ambiguous retries rather than creating new rules.
func (batch *RelayCrossMigrationBatch) replay(s *State, idx *relayRuleIndex) (bool, error) {
	if _, used := s.Docs[relayBatchHistory][commerceHash(batch.ID)]; used {
		return false, errors.New("该批次已结束且明细已清理，请使用新批次号")
	}
	if _, exists := s.Docs[relayBatchCollection][batch.ID]; exists {
		old, ok := LoadDoc[RelayCrossMigrationBatch](s, relayBatchCollection, batch.ID)
		if !ok || old.ID != batch.ID || old.SourceRouteID != batch.SourceRouteID || old.TargetRouteID != batch.TargetRouteID || old.GraceHours != batch.GraceHours || !slices.Equal(old.RuleIDs, batch.RuleIDs) {
			return false, errRelayBatchConflict
		}
		*batch = old
		return true, nil
	}
	for i := range idx.rules {
		r := &idx.rules[i]
		if r.CrossMigrationID != batch.ID {
			continue
		}
		if r.MigratedToRuleID == "" {
			if r.RouteID != batch.TargetRouteID || idx.byID[r.MigratedFromRuleID] == nil {
				return false, errRelayBatchConflict
			}
			continue
		}
		dst := idx.byID[r.MigratedToRuleID]
		if r.RouteID != batch.SourceRouteID || r.SourceGraceHours != batch.GraceHours || !relayCrossPair(r, dst) || dst.RouteID != batch.TargetRouteID || len(batch.RuleIDs) > 0 && !slices.Contains(batch.RuleIDs, r.ID) {
			return false, errRelayBatchConflict
		}
		batch.Items = append(batch.Items, relayCrossMigrationItem{RuleID: r.ID, TargetRuleID: dst.ID})
	}
	if len(batch.Items) == 0 {
		// Before snapshots, a completed pair can survive only in the business
		// archive. It proves use of the ID, not the original selection.
		for id := range s.Docs["relay_rule_archive"] {
			archived, ok := LoadDoc[UserRule](s, "relay_rule_archive", id)
			if ok && archived.BusinessRuleID == "" && archived.CrossMigrationID == batch.ID {
				return false, errors.New("旧迁移批次已归档，无法确认原范围，请使用新批次号")
			}
		}
		return false, nil
	}
	return true, batch.save(s, idx)
}

func (batch RelayCrossMigrationBatch) save(s *State, idx *relayRuleIndex) error {
	if len(s.Docs[relayBatchCollection]) >= relayBatchLimit {
		prior := ListDocs[RelayCrossMigrationBatch](s, relayBatchCollection)
		sort.SliceStable(prior, func(i, j int) bool { return prior[i].CreatedAt < prior[j].CreatedAt })
		for _, old := range prior {
			if len(s.Docs[relayBatchCollection]) < relayBatchLimit {
				break
			}
			active := false
			for _, item := range old.Items {
				if src := idx.byID[item.RuleID]; src != nil && src.CrossMigrationID == old.ID && src.MigratedToRuleID == item.TargetRuleID {
					active = true
					break
				}
			}
			if active {
				continue
			}
			// A compact used-ID marker prevents even a very late retry from
			// migrating a new user's rule after the snapshot has been pruned.
			if err := SaveDoc(s, relayBatchHistory, commerceHash(old.ID), true); err != nil {
				return err
			}
			DeleteDoc(s, relayBatchCollection, old.ID)
		}
	}
	return SaveDoc(s, relayBatchCollection, batch.ID, batch)
}
