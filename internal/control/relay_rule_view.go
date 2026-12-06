package control

// What a rule's page shows of the online changes it is going through.

// RelayCrossMigrationView is a rule's side of a move to another route.
type RelayCrossMigrationView struct {
	// Role is "source" (the rule being replaced) or "target" (its new rule).
	Role             string `json:"role"`
	OtherRouteID     string `json:"otherRouteId,omitempty"`
	OtherRouteName   string `json:"otherRouteName,omitempty"`
	DownloadReadyAt  int64  `json:"downloadReadyAt,omitempty"`
	SourceGraceUntil int64  `json:"sourceGraceUntil,omitempty"`
}

// relayChangeView adds a rule's topology change, front operation, grace
// period and route move to its view. Members see where they stand; node
// identities, addresses and diagnostics stay administrator-only.
func relayChangeView(s *State, out *RelayRuleView, rule UserRule, admin bool, now int64) {
	out.ConfigUpdatedAt = rule.EntryAddressUpdatedAt
	if m := rule.Migration; m != nil {
		out.Migrating, out.MigrationStage = true, m.Stage
		if admin {
			out.MigrationStalled = m.Stalled || now > m.DeadlineAt
			out.MigrationMessage = m.ProbeMessage
		}
	}
	for _, r := range rule.RetiringSegments {
		if !relaySegmentRevoked(r.RelaySegment) {
			if admin {
				out.RetiringPending++
			}
			if r.GraceUntil > now {
				out.GraceUntil = max(out.GraceUntil, r.GraceUntil)
			}
		}
	}
	if op := rule.FrontOp; op != nil {
		out.FrontOpKind, out.FrontOpStage = op.Kind, "waiting_entry"
		if op.DispatchedAt > 0 {
			out.FrontOpStage = "deploying"
		}
	}
	var view *RelayCrossMigrationView
	switch {
	case rule.MigratedToRuleID != "":
		view = &RelayCrossMigrationView{Role: "source", DownloadReadyAt: rule.DownloadReadyAt, SourceGraceUntil: rule.SourceGraceUntil}
		if _, other, ok := relayRuleByID(s, rule.MigratedToRuleID); ok {
			view.OtherRouteID, view.OtherRouteName = other.RouteID, other.RouteName
		}
	case rule.MigratedFromRuleID != "":
		view = &RelayCrossMigrationView{Role: "target", DownloadReadyAt: rule.DownloadReadyAt}
		if _, other, ok := relayRuleByID(s, rule.MigratedFromRuleID); ok && other.MigratedToRuleID == rule.ID && other.State != "revoking" {
			view.OtherRouteID, view.OtherRouteName, view.SourceGraceUntil = other.RouteID, other.RouteName, other.SourceGraceUntil
		} else {
			view = nil // the old rule is gone: nothing left to explain
		}
	}
	out.CrossMigration = view
}
