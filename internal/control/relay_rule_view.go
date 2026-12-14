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
func relayChangeView(s *State, out *RelayRuleView, rule UserRule, admin bool, now int64, idx *relayRuleIndex) {
	out.ConfigUpdatedAt = rule.EntryAddressUpdatedAt
	if m := rule.Migration; m != nil {
		out.Migrating, out.MigrationStage = true, m.Stage
		out.MigrationBlocksFront = relayMigrationBlocksFront(rule) && !(m.Mode == "immediate" && m.Stage == "preparing_downstream")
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
	if rule.MigratedToRuleID == "" && rule.MigratedFromRuleID == "" {
		return
	}
	if idx == nil {
		idx = newRelayRuleIndex(s)
	}
	source, target := &rule, idx.byID[rule.MigratedToRuleID]
	other, role := target, "source"
	if rule.MigratedToRuleID == "" {
		source, target = idx.byID[rule.MigratedFromRuleID], &rule
		if source == nil || source.State == "revoking" {
			return
		}
		other, role = source, "target"
	}
	if !relayCrossPair(source, target) || target.State == "revoking" {
		return
	}
	view := &RelayCrossMigrationView{Role: role, OtherRouteID: other.RouteID, OtherRouteName: other.RouteName}
	if target.DownloadReadyAt > 0 && relayCrossMigrationTargetUsable(s, source, target, now) {
		view.DownloadReadyAt, view.SourceGraceUntil = target.DownloadReadyAt, source.SourceGraceUntil
	}
	out.CrossMigration = view
}
