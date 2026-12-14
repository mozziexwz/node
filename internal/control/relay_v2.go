package control

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// These collections are part of the recovery boundary. Restoring an older
// database must freeze them, not clear node occupancy or accept a new epoch as
// an implicit command to replace the last configuration held by a node.
type RelayV2Control struct {
	Epoch            string `json:"epoch"`
	RecoveryRequired bool   `json:"recoveryRequired"`
}
type RelayV2Catalog struct {
	AgentID        string `json:"agentId"`
	ControlEpoch   string `json:"controlEpoch"`
	Revision       int64  `json:"revision"`
	DispatchCursor int64  `json:"dispatchCursor"`
	ReconcileState string `json:"reconcileState,omitempty"`
	InstanceID     string `json:"instanceId,omitempty"`
	Sequence       int64  `json:"sequence,omitempty"`
}
type RelayV2Command struct {
	AgentID         string `json:"agentId"`
	CommandID       string `json:"commandId"`
	RuleID          string `json:"ruleId"`
	Generation      int64  `json:"generation"`
	Revision        int64  `json:"revision"`
	Action          string `json:"action"`
	RuntimeHash     string `json:"runtimeHash,omitempty"`
	BillingPeriodID string `json:"billingPeriodId,omitempty"`
	Reason          string `json:"reason,omitempty"`
	SealedRule      string `json:"sealedRule,omitempty"`
	AckState        string `json:"ackState,omitempty"`
	AppliedAt       int64  `json:"appliedAt,omitempty"`
}

func relayRuleUsesV2(s *State, rule UserRule) bool {
	for _, seg := range relayRuleAllSegments(rule) {
		if seg.ProtocolVersion == relayruntime.ProtocolV2 {
			return true
		}
		if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID); ok && agent.ProtocolVersion == relayruntime.ProtocolV2 {
			return true
		}
	}
	return false
}
func relayRecoveryRequired(s *State, rule UserRule) bool {
	if rule.ReconcileState == "recovery_required" {
		return true
	}
	for _, seg := range relayRuleAllSegments(rule) {
		agent, _ := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
		if agent.ReconcileState == "recovery_required" || relayRuleUsesV2(s, rule) && relayAgentRecoveryRequired(s, agent) {
			return true
		}
	}
	return false
}

func relayAgentRecoveryRequired(s *State, agent RelayAgent) bool {
	control, _ := LoadDoc[RelayV2Control](s, "relay_v2_control", "default")
	return agent.ReconcileState == "recovery_required" || control.RecoveryRequired && (agent.EnrollmentEpoch == "" || agent.EnrollmentEpoch != control.Epoch)
}
func relaySegmentStopped(seg RelaySegment, now int64) bool {
	if seg.ProtocolVersion == relayruntime.ProtocolV2 {
		return seg.StopConfirmed && (seg.LastCommandAction == "pause" || seg.LastCommandAction == "revoke") && seg.AppliedGeneration == seg.ConfigGeneration && seg.AckState == "stopped"
	}
	// Historical lease timestamps are evidence only, never proof of stop.
	return false
}
func relayRuleRevoked(rule UserRule, now int64) bool {
	if rule.FrontStatus == "check_customer_vps" {
		return false
	}
	// A rule is gone only when every segment it still holds anywhere,
	// including those leaving or being prepared, has confirmed its revoke.
	for _, seg := range relayRuleAllSegments(rule) {
		if !relaySegmentStopped(seg, now) || seg.ProtocolVersion == relayruntime.ProtocolV2 && seg.LastCommandAction != "revoke" {
			return false
		}
	}
	return true
}
func relayUserV2Pending(s *State, userID string, now int64) bool {
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		if rule.UserID == userID && (relayRecoveryRequired(s, rule) || !relayRuleRevoked(rule, now)) {
			return true
		}
	}
	return false
}

func relayV2Capabilities(capabilities []string) bool {
	if len(capabilities) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, item := range capabilities {
		if len(item) > 64 || seen[item] {
			return false
		}
		seen[item] = true
	}
	for _, item := range relayruntime.V2Capabilities {
		if !seen[item] {
			return false
		}
	}
	return true
}
func relayV2Identifier(value string) bool {
	if len(value) < 16 || len(value) > 100 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
func relayV2AckMatches(command RelayV2Command, ack relayruntime.V2Ack) bool {
	return ack.CommandID == command.CommandID && ack.RuleID == command.RuleID && ack.Generation == command.Generation && ack.RuntimeHash == command.RuntimeHash
}
func relayV2KnownAck(s *State, agent RelayAgent, ack relayruntime.V2Ack) bool {
	if ack.FirewallStatus != "" && ack.FirewallStatus != "ready" && ack.FirewallStatus != "pending" && ack.FirewallStatus != "error" {
		return false
	}
	if ack.State == "ready" && (ack.FirewallStatus == "pending" || ack.FirewallStatus == "error") {
		return false
	}
	command, ok := LoadDoc[RelayV2Command](s, "relay_v2_command_history", ack.CommandID)
	if !ok || command.AgentID != agent.ID || !relayV2AckMatches(command, ack) {
		return false
	}
	switch ack.State {
	case "persisted", "failed":
		return true
	case "ready":
		return command.Action == "upsert"
	case "stopping", "stopped":
		return command.Action == "pause" || command.Action == "revoke" || command.Action == "upsert"
	default:
		return false
	}
}
func relayV2ApplyAck(s *State, agent RelayAgent, ack relayruntime.V2Ack, now int64) error {
	return relayV2ApplyAcks(s, agent, []relayruntime.V2Ack{ack}, now)
}

// Several deployments on the same node can belong to one business rule.
// Use the same mutable owner for all its ACKs in this transaction.
func relayV2ApplyAcks(s *State, agent RelayAgent, acks []relayruntime.V2Ack, now int64) error {
	if len(acks) == 0 {
		return nil
	}
	rules := ListDocs[UserRule](s, "user_rules")
	owners := make(map[string]*UserRule, len(acks))
	for i := range rules {
		r := &rules[i]
		relayRuleEachSegment(r, func(seg *RelaySegment) {
			if seg.AgentID == agent.ID {
				owners[seg.effectiveRuleID(r.ID)] = r
			}
		})
	}
	for _, ack := range acks {
		if err := relayV2ApplyIndexedAck(s, agent, ack, now, owners[ack.RuleID]); err != nil {
			return err
		}
	}
	return nil
}
func relayV2ApplyIndexedAck(s *State, agent RelayAgent, ack relayruntime.V2Ack, now int64, rule *UserRule) error {
	key := agent.ID + ":" + ack.RuleID
	command, ok := LoadDoc[RelayV2Command](s, "relay_v2_commands", key)
	if !ok || !relayV2AckMatches(command, ack) {
		return nil
	} // known superseded intent
	// A persisted/failed retry cannot erase a terminal matching stop proof.
	if command.AckState == "stopped" && ack.State != "stopped" && (command.Action == "pause" || command.Action == "revoke") {
		return nil
	}
	command.AckState = ack.State
	if ack.State == "ready" || ack.State == "stopped" {
		command.AppliedAt = now
	}
	if err := SaveDoc(s, "relay_v2_commands", key, command); err != nil {
		return err
	}
	if rule != nil {
		relayRuleEachSegment(rule, func(seg *RelaySegment) {
			if seg.AgentID != agent.ID || seg.effectiveRuleID(rule.ID) != ack.RuleID || seg.LastCommandID != command.CommandID || seg.ConfigGeneration != ack.Generation {
				return
			}
			seg.AckState, seg.RuntimeState, seg.AckAt, seg.RuntimeObservedAt = ack.State, ack.State, now, now
			seg.FirewallStatus = ack.FirewallStatus
			if ack.State == "ready" {
				seg.AppliedGeneration, seg.EverReady = ack.Generation, true
			}
			if ack.State == "stopped" && (command.Action == "pause" || command.Action == "revoke") {
				seg.AppliedGeneration, seg.StopConfirmed = ack.Generation, true
			}
		})
		return SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, rule)
	}
	return nil // a retained tombstone can be re-ACKed after archival
}

// A fresh process cannot inherit an older process's live-ready observation.
// Keep the same durable command and generation; the new instance must report
// its own readiness. Explicit, matching stop tombstones remain terminal.
func relayV2NewInstance(s *State, agentID string) error {
	for key, raw := range s.Docs["relay_v2_commands"] {
		var command RelayV2Command
		if json.Unmarshal(raw, &command) != nil || command.AgentID != agentID || command.Action != "upsert" || command.AckState != "ready" {
			continue
		}
		command.AckState = "persisted"
		if err := SaveDoc(s, "relay_v2_commands", key, command); err != nil {
			return err
		}
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		changed := false
		relayRuleEachSegment(&rule, func(seg *RelaySegment) {
			if seg.AgentID == agentID && seg.LastCommandAction == "upsert" && seg.AckState == "ready" {
				seg.AckState, seg.RuntimeState, seg.RuntimeObservedAt = "persisted", "unknown", 0
				changed = true
			}
		})
		if changed {
			if err := SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, rule); err != nil {
				return err
			}
		}
	}
	return nil
}

func relayV2Desired(s *State, agent RelayAgent, rule UserRule, now int64) (string, string) {
	route, exists := LoadDoc[Route](s, "routes", rule.RouteID)
	return relayV2DesiredForRoute(s, agent, route, exists, rule, now)
}
func relayV2DesiredForRoute(s *State, agent RelayAgent, route Route, exists bool, rule UserRule, now int64) (string, string) {
	u := s.Users[rule.UserID]
	if rule.State == "revoking" || u == nil || u.ExpiresAt <= now {
		return "revoke", "expired_or_revoked"
	}
	if !agent.Enabled {
		return "pause", "node_disabled"
	}
	if !exists || !route.Enabled {
		return "pause", "route_disabled"
	}
	if !userCanUseRoute(u, route) {
		return "pause", "entitlement_level"
	}
	requiredFront, _ := relayEffective(s, route)
	// A front being attached runs the rule, its entry admitting only the
	// new front (relay_front_reprovision.go).
	attaching := rule.FrontOp != nil && rule.FrontOp.Kind == "attach"
	if requiredFront && !rule.HasFront && rule.State != "awaiting_front" && !attaching {
		return "pause", "front_unavailable"
	}
	if rule.State == "paused" {
		return "pause", "paused"
	}
	if rule.State == "failed" {
		return "pause", "deployment_failed"
	}
	if u.Status != "active" {
		return "pause", "account_suspended"
	}
	if u.TrafficUsed >= u.TrafficTotal {
		return "pause", "quota_exhausted"
	}
	return "upsert", "authorized"
}

func (a *App) relayV2Issue(s *State, catalog *RelayV2Catalog, agent RelayAgent, rule *UserRule, index int, action, reason string) error {
	return a.relayV2IssueSegment(s, catalog, agent, rule, &rule.Segments[index], action, reason)
}

// relayV2IssueSegment issues the command for one segment of the rule, under
// the v2 identity the segment runs as on its node (effectiveRuleID).
func (a *App) relayV2IssueSegment(s *State, catalog *RelayV2Catalog, agent RelayAgent, rule *UserRule, seg *RelaySegment, action, reason string) error {
	ruleID := seg.effectiveRuleID(rule.ID)
	key := agent.ID + ":" + ruleID
	previous, exists := LoadDoc[RelayV2Command](s, "relay_v2_commands", key)
	if exists && previous.Action == "revoke" {
		return nil
	} // globally unique ID is terminal
	command := RelayV2Command{AgentID: agent.ID, RuleID: ruleID, Action: action, Reason: reason, RuntimeHash: previous.RuntimeHash}
	var wireRule relayruntime.Rule
	if action == "upsert" {
		wireRule = seg.Runtime
		wireRule.LeaseUntil = 0
		if wireRule.Protocol == "tls" {
			plain, err := a.Open(seg.SealedTLSKey)
			if err != nil {
				return errors.New("invalid sealed TLS identity")
			}
			wireRule.TLSPrivateKey = string(plain)
		}
		hash, err := relayruntime.RuntimeHash(wireRule)
		if err != nil {
			return err
		}
		command.RuntimeHash = hash
		period, err := grantRelayBillingV2(s, agent.ID, *rule, wireRule)
		if err != nil {
			return err
		}
		command.BillingPeriodID = period
	}
	// A segment stored before v2.18.0 has no IssuedVersion (0): its issued
	// version is unknown, so it is reissued once rather than assumed current.
	// The runtime hash is unchanged, so the node applies it as metadata.
	sameVersion := action != "upsert" || seg.IssuedVersion == wireRule.Version
	if exists && previous.Action == action && previous.RuntimeHash == command.RuntimeHash && previous.BillingPeriodID == command.BillingPeriodID && sameVersion {
		if action == "upsert" {
			// A second edit may have restored the already-issued policy.
			seg.FrontSourcesPending = false
		}
		return nil
	}
	if catalog.Revision == math.MaxInt64 || previous.Generation == math.MaxInt64 {
		return errors.New("command generation exhausted")
	}
	command.CommandID, command.Generation, command.Revision = commerceID(), previous.Generation+1, catalog.Revision+1
	if action == "upsert" {
		raw, err := json.Marshal(wireRule)
		if err != nil {
			return err
		}
		sealed, err := a.Seal(raw)
		if err != nil {
			return err
		}
		command.SealedRule = sealed
	}
	if err := SaveDoc(s, "relay_v2_commands", key, command); err != nil {
		return err
	}
	history := command
	history.SealedRule = ""
	if err := SaveDoc(s, "relay_v2_command_history", command.CommandID, history); err != nil {
		return err
	}
	catalog.Revision = command.Revision
	// Resource protection begins at durable issue, even if the HTTP response
	// carrying this command is lost. It must not wait for a ready ACK.
	seg.ProtocolVersion, seg.ConfigGeneration = relayruntime.ProtocolV2, command.Generation
	seg.LastCommandID, seg.LastCommandAction, seg.RuntimeHash = command.CommandID, command.Action, command.RuntimeHash
	if action == "upsert" {
		seg.IssuedRateMbps, seg.IssuedEntitlementVersion, seg.IssuedUDP = wireRule.RateMbps, wireRule.EntitlementVersion, wireRule.UDP
		seg.IssuedVersion = wireRule.Version
		seg.FrontSourcesPending = false
	}
	seg.StopConfirmed, seg.AckState = false, "pending"
	return nil
}

func (a *App) relayV2Commands(s *State, catalog *RelayV2Catalog, agent RelayAgent) ([]relayruntime.V2Command, error) {
	rows := []RelayV2Command{}
	for _, command := range ListDocs[RelayV2Command](s, "relay_v2_commands") {
		if command.AgentID != agent.ID || command.Action == "upsert" && command.AckState == "ready" || command.Action != "upsert" && command.AckState == "stopped" {
			continue
		}
		// A node with degraded accounting holds back new running
		// configuration; resending it would only crowd out the pause and
		// revoke commands that must still reach it.
		if command.Action == "upsert" && agent.AccountingDegraded {
			continue
		}
		rows = append(rows, command)
	}
	// Rotate the bounded resend window so one failed rule cannot starve all
	// other commands, while a lost response remains retriable and idempotent.
	sort.Slice(rows, func(i, j int) bool {
		iAfter, jAfter := rows[i].Revision > catalog.DispatchCursor, rows[j].Revision > catalog.DispatchCursor
		if iAfter != jAfter {
			return iAfter
		}
		return rows[i].Revision < rows[j].Revision
	})
	if len(rows) > relayruntime.MaxV2Commands {
		rows = rows[:relayruntime.MaxV2Commands]
	}
	out := make([]relayruntime.V2Command, 0, len(rows))
	for _, row := range rows {
		command := relayruntime.V2Command{CommandID: row.CommandID, RuleID: row.RuleID, Generation: row.Generation, Action: row.Action, RuntimeHash: row.RuntimeHash, BillingPeriodID: row.BillingPeriodID, Reason: row.Reason}
		if row.Action == "upsert" {
			plain, err := a.Open(row.SealedRule)
			if err != nil {
				return nil, errors.New("invalid protected command")
			}
			var rule relayruntime.Rule
			if json.Unmarshal(plain, &rule) != nil {
				return nil, errors.New("invalid protected rule")
			}
			command.Rule = &rule
		}
		out = append(out, command)
		catalog.DispatchCursor = row.Revision
	}
	return out, nil
}

func decodeRelayV2(r *http.Request, in *relayruntime.V2SyncRequest) error {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return errors.New("请求必须使用 application/json")
	}
	const limit = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || len(raw) > limit {
		return errors.New("v2 同步请求超过 2 MiB 上限或无法读取")
	}
	if !backupPauseDecode(raw, in) {
		return errors.New("请求 JSON 格式或字段无效")
	}
	return nil
}

func (a *App) relaySyncAgentV2(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-MSBOOST-Relay-Firewall", "1")
	var in relayruntime.V2SyncRequest
	if err := decodeRelayV2(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	if in.ProtocolVersion != relayruntime.ProtocolV2 || !relayV2Identifier(in.AgentID) || !relayV2Identifier(in.AgentInstanceID) || !relayV2Identifier(in.RequestID) || in.Sequence <= 0 || in.AppliedRevision < 0 || len(in.Acks) > 4096 || len(in.Traffic) > relayruntime.MaxV2Traffic || len(in.TargetProbeResults) > relayruntime.MaxTargetProbes || !relayV2Capabilities(in.Capabilities) {
		commerceError(w, 400, errors.New("invalid v2 sync envelope"))
		return
	}
	// Unknown tokens are rejected from memory before the serialized store is
	// touched; relayAgentIdentity below remains the authoritative check.
	token, ok := bearerToken(r)
	if !ok || len(token) < 40 {
		a.agentAuthFailed(r)
		commerceError(w, 401, errors.New("relay authentication failed"))
		return
	}
	hash := commerceHash(token)
	if err := a.agentCredential(r, func(i *credentialIndex) bool {
		id, ok := i.relay[hash]
		return ok && id != "" && id == in.AgentID
	}); err != nil {
		agentAuthFail(w, err, "relay authentication failed")
		return
	}
	now := time.Now().UnixMilli()
	out := relayruntime.V2SyncResponse{ProtocolVersion: relayruntime.ProtocolV2, AgentID: in.AgentID, RequestID: in.RequestID, PreviousRevision: in.AppliedRevision, OfflinePolicy: relayruntime.KeepLast, Status: "ready", Commands: []relayruntime.V2Command{}, TrafficAcks: []relayruntime.V2TrafficAck{}}
	authFailure := false
	probeAllowed := false
	upgradePending := false
	err := a.Store.Update(func(s *State) error {
		agent, err := a.relayAgentIdentity(s, r)
		if err != nil || agent.ID != in.AgentID {
			authFailure = true
			return errors.New("relay authentication failed")
		}
		if handled, err := relayRecoverySync(s, &agent, in, &out, now); handled || err != nil {
			return err
		}
		control, found := LoadDoc[RelayV2Control](s, "relay_v2_control", "default")
		if !found {
			control = RelayV2Control{Epoch: commerceID()}
			if err := SaveDoc(s, "relay_v2_control", "default", control); err != nil {
				return err
			}
		}
		catalog, exists := LoadDoc[RelayV2Catalog](s, "relay_v2_catalogs", agent.ID)
		if !exists {
			catalog = RelayV2Catalog{AgentID: agent.ID, ControlEpoch: control.Epoch}
		}
		out.ControlEpoch, out.Revision = control.Epoch, catalog.Revision
		bootstrap := in.ControlEpoch == "" && catalog.Revision == 0 && !agent.KeepLastConfirmed && len(in.Acks) == 0 && in.AppliedRevision == 0
		conflict := relayAgentRecoveryRequired(s, agent) || catalog.ReconcileState == "recovery_required" || catalog.ControlEpoch != control.Epoch || (!bootstrap && in.ControlEpoch != control.Epoch) || in.AppliedRevision > catalog.Revision
		newInstance := catalog.InstanceID != "" && catalog.InstanceID != in.AgentInstanceID
		_, retired := s.Docs["relay_v2_retired_instances"][agent.ID+":"+in.AgentInstanceID]
		if retired {
			conflict = true
		}
		freshObservation := catalog.InstanceID != in.AgentInstanceID || in.Sequence > catalog.Sequence
		seen := map[string]bool{}
		for _, ack := range in.Acks {
			if seen[ack.RuleID] || !relayV2KnownAck(s, agent, ack) {
				conflict = true
			}
			seen[ack.RuleID] = true
		}
		agent.ProtocolVersion, agent.OfflinePolicy, agent.Capabilities = relayruntime.ProtocolV2, relayruntime.KeepLast, append([]string(nil), in.Capabilities...)
		if !conflict && freshObservation {
			if newInstance {
				agent.Version = ""
			}
			if version := r.Header.Get("X-MSBOOST-Agent-Version"); len(version) <= 64 && version != "" && !strings.ContainsAny(version, "\x00\r\n\t ") {
				agent.Version = version
			}
			clearRelayEnrollmentRetry(&agent)
			if newInstance {
				if err := SaveDoc(s, "relay_v2_retired_instances", agent.ID+":"+catalog.InstanceID, true); err != nil {
					return err
				}
				if err := relayV2NewInstance(s, agent.ID); err != nil {
					return err
				}
			}
			catalog.InstanceID, catalog.Sequence = in.AgentInstanceID, in.Sequence
			agent.LastSeen, agent.BootID = now, in.AgentInstanceID
			// One-way: a degradation this side found in a sample, or one the
			// node reported earlier, is not cleared by a later healthy report.
			// Only retiring the node or a fresh reset (a new node record)
			// starts clean.
			agent.AccountingDegraded = agent.AccountingDegraded || in.AccountingDegraded
			agent.ControlStatus = "online"
		}
		var trafficKeys map[string]string
		if len(in.Traffic) != 0 {
			trafficKeys = make(map[string]string, len(s.Docs["user_rules"]))
		}
		for key := range s.Docs["user_rules"] {
			rule, valid := LoadDoc[UserRule](s, "user_rules", key)
			if !valid {
				continue
			}
			if trafficKeys != nil {
				trafficKeys[rule.ID] = key
			}
			changed := false
			relayRuleEachSegment(&rule, func(seg *RelaySegment) {
				if seg.AgentID == agent.ID && seg.ProtocolVersion != relayruntime.ProtocolV2 {
					seg.ProtocolVersion = relayruntime.ProtocolV2
					seg.StopConfirmed = false
					changed = true
				}
			})
			if changed {
				if err := SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, rule); err != nil {
					return err
				}
			}
		}
		if conflict {
			out.Status = "recovery_required"
			agent.ReconcileState, catalog.ReconcileState, agent.KeepLastConfirmed = "recovery_required", "recovery_required", false
		} else if !bootstrap {
			// Each invalid sample is isolated by the accounting function before
			// mutation. Successful ACKs leave this handler only after COMMIT.
			for _, sample := range in.Traffic {
				ack, err := applyRelayTrafficV2Indexed(s, agent, sample, now, trafficKeys)
				if err != nil {
					agent.AccountingDegraded = true
					continue
				}
				out.TrafficAcks = append(out.TrafficAcks, ack)
			}
			if freshObservation {
				if err := relayV2ApplyAcks(s, agent, in.Acks, now); err != nil {
					return err
				}
			}
			// Persist capability before cleanup, so previously unissued segments
			// on an opted-in node cannot still be freed by a v1 wall-clock path.
			if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
				return err
			}
			if err := relayCleanup(s, now); err != nil {
				return err
			}
			for _, rule := range ListDocs[UserRule](s, "user_rules") {
				if relayRecoveryRequired(s, rule) {
					continue
				}
				action, reason := relayV2Desired(s, agent, rule, now)
				// segments: active-only (issues the running topology's intent)
				for i, seg := range rule.Segments {
					if seg.AgentID != agent.ID {
						continue
					}
					if action == "upsert" && agent.AccountingDegraded {
						continue
					}
					// A new entry opens only once every downstream segment is
					// ready. This is the entry by position, not by billing: rules
					// since the billing point moved bill at the exit.
					if action == "upsert" && i == 0 && !seg.EverReady {
						ready := true
						// segments: active-only (an entry opens onto the running downstream)
						for j, downstream := range rule.Segments {
							if j > 0 && !relaySegmentReady(s, downstream, now) {
								ready = false
							}
						}
						if !ready {
							continue
						}
					}
					if err := a.relayV2Issue(s, &catalog, agent, &rule, i, action, reason); err != nil {
						rule.Segments[i].ConfigError = true
						continue
					}
					rule.Segments[i].ConfigError = false
				}
				// Segments a topology change is preparing run under the rule's
				// policy from the start; leaving ones keep it until nothing can
				// send them traffic, then are revoked (relayRetiringAction).
				if rule.Migration != nil {
					for i := range rule.Migration.PendingSegments {
						seg := &rule.Migration.PendingSegments[i]
						if seg.AgentID != agent.ID || action == "upsert" && agent.AccountingDegraded {
							continue
						}
						seg.ConfigError = a.relayV2IssueSegment(s, &catalog, agent, &rule, seg, action, reason) != nil
					}
				}
				for i := range rule.RetiringSegments {
					leaving := &rule.RetiringSegments[i]
					if leaving.AgentID != agent.ID {
						continue
					}
					leavingAction, leavingReason := relayRetiringAction(s, agent, rule, *leaving, now)
					if leavingAction == "upsert" && agent.AccountingDegraded {
						continue
					}
					leaving.ConfigError = a.relayV2IssueSegment(s, &catalog, agent, &rule, &leaving.RelaySegment, leavingAction, leavingReason) != nil
				}
				configError := false
				for _, seg := range relayRuleAllSegments(rule) {
					configError = configError || seg.ConfigError
				}
				if configError {
					rule.ReconcileState = "config_error"
				} else if rule.ReconcileState == "config_error" {
					rule.ReconcileState = ""
				}
				allReady := len(rule.Segments) > 0
				// segments: active-only (a rule is active once its running topology is ready)
				for _, seg := range rule.Segments {
					allReady = allReady && relaySegmentReady(s, seg, now)
				}
				if allReady && rule.State == "pending" {
					rule.State = "active"
				}
				if err := SaveDoc(s, "user_rules", rule.UserID+":"+rule.RouteID, rule); err != nil {
					return err
				}
			}
			out.Commands, err = a.relayV2Commands(s, &catalog, agent)
			if err != nil {
				return err
			}
			agent.KeepLastConfirmed = true
			for _, rule := range ListDocs[UserRule](s, "user_rules") {
				for _, seg := range relayRuleAllSegments(rule) {
					if seg.AgentID == agent.ID && (seg.ProtocolVersion != relayruntime.ProtocolV2 || seg.ConfigGeneration <= 0 || seg.AppliedGeneration != seg.ConfigGeneration || seg.AckState != "ready" && seg.AckState != "stopped") {
						agent.KeepLastConfirmed = false
					}
				}
			}
			agent.ReconcileState = "in_sync"
			if len(out.Commands) > 0 {
				agent.ReconcileState = "pending"
			}
		}
		out.Revision = catalog.Revision
		probeAllowed = out.Status == "ready" && agent.ReconcileState != "recovery_required"
		if probeAllowed {
			probeAllowed = false
			for _, capability := range in.Capabilities {
				if capability == relayruntime.TargetProbeCapability {
					probeAllowed = true
					break
				}
			}
		}
		if err := SaveDoc(s, "relay_v2_catalogs", agent.ID, catalog); err != nil {
			return err
		}
		upgradePending = agentHasBlockingUpgrade(s, "relay", agent.ID, now)
		return SaveDoc(s, "relay_agents", agent.ID, agent)
	})
	if err != nil {
		if authFailure {
			a.agentAuthFailed(r)
			commerceError(w, 401, errors.New("relay authentication failed"))
		} else {
			commerceError(w, 503, errors.New("控制面同步未提交，保留最后配置并重试"))
		}
		return
	}
	if probeAllowed {
		a.relayDiagnostics.exchange(in.AgentID, in.TargetProbeResults, &out)
	}
	w.Header().Set(agentUpgradeHeader, "1")
	if upgradePending {
		w.Header().Set(agentUpgradePendingHeader, "1")
	}
	WriteJSON(w, 200, out)
}
