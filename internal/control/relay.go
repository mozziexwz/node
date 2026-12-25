package control

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mozziexwz/node/internal/executor"
	"github.com/mozziexwz/node/internal/relayruntime"
)

const relayLeaseMS = int64(45000)

type PortRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}
type RelayAgent struct {
	ID                 string      `json:"id"`
	Name               string      `json:"name"`
	Address            string      `json:"address"`
	Addresses          []string    `json:"addresses,omitempty"`
	Enabled            bool        `json:"enabled"`
	Archived           bool        `json:"archived,omitempty"`
	RequireFront       bool        `json:"requireFront"`
	PortRanges         []PortRange `json:"portRanges"`
	Capability         string      `json:"capability"`
	EnrollmentHash     string      `json:"enrollmentHash,omitempty"`
	EnrollmentExpires  int64       `json:"enrollmentExpires,omitempty"`
	TokenHash          string      `json:"tokenHash,omitempty"`
	LastSeen           int64       `json:"lastSeen"`
	Version            string      `json:"version"`
	BootID             string      `json:"bootId,omitempty"`
	Online             bool        `json:"online"`
	ProtocolVersion    int         `json:"protocolVersion,omitempty"`
	OfflinePolicy      string      `json:"offlinePolicy,omitempty"`
	Capabilities       []string    `json:"capabilities,omitempty"`
	KeepLastConfirmed  bool        `json:"keepLastConfirmed,omitempty"`
	ReconcileState     string      `json:"reconcileState,omitempty"`
	ControlStatus      string      `json:"controlStatus,omitempty"`
	AccountingDegraded bool        `json:"accountingDegraded,omitempty"`
	// RestoreFrozen marks an Agent that was enabled before a restore
	// disabled it for recovery, as opposed to one an administrator turned
	// off. Finalizing that Agent's recovery enables it again.
	RestoreFrozen         bool   `json:"restoreFrozen,omitempty"`
	EnrollmentEpoch       string `json:"enrollmentEpoch,omitempty"`
	EnrollmentAttemptID   string `json:"enrollmentAttemptId,omitempty"`
	EnrollmentRetryHash   string `json:"enrollmentRetryHash,omitempty"`
	EnrollmentRetryUntil  int64  `json:"enrollmentRetryUntil,omitempty"`
	EnrollmentSealedToken string `json:"enrollmentSealedToken,omitempty"`
	Order                 int    `json:"order,omitempty"`
}
type RouteStage struct {
	AgentIDs  []string `json:"agentIds"`
	Protocol  string   `json:"protocol"`
	Strategy  string   `json:"strategy"`
	ConnectIP string   `json:"connectIp,omitempty"`
}
type Route struct {
	ID                        string       `json:"id"`
	Name                      string       `json:"name"`
	EntryAgentID              string       `json:"entryAgentId"`
	EntryAddress              string       `json:"entryAddress"`
	Hops                      []RouteStage `json:"hops"`
	Exit                      RouteStage   `json:"exit"`
	RequireFront              bool         `json:"requireFront"`
	Enabled                   bool         `json:"enabled"`
	AdmissionsClosed          bool         `json:"admissionsClosed"`
	Version                   int64        `json:"version"`
	Online                    bool         `json:"online"`
	Availability              string       `json:"availability,omitempty"`
	RateMbps                  int64        `json:"rateMbps"`
	Type                      string       `json:"type"`
	TrafficMode               string       `json:"trafficMode"`
	TrafficMultiplierPermille int64        `json:"trafficMultiplierPermille"`
	AddressPreference         string       `json:"addressPreference"`
	EntryAddresses            []string     `json:"entryAddresses,omitempty"`
	AllowAnyFrontSource       bool         `json:"allowAnyFrontSource,omitempty"` // fronted entries admit any source (IX/NAT gateways rewrite it)
	AllowAnyHopSource         bool         `json:"allowAnyHopSource,omitempty"`   // tunnel hops after the entry admit any source (multi-egress / dynamic NAT)
	EntryAuto                 bool         `json:"entryAuto"`
	Level                     int          `json:"level"`
	Order                     int          `json:"order"`
	// LineInfo is the carrier line description users see; display only.
	LineInfo *RouteLineInfo `json:"lineInfo,omitempty"`
	// Display-only count populated for admin route list responses; never persisted.
	LegacyEntryBillingRuleCount int `json:"legacyEntryBillingRuleCount,omitempty"`
}
type RelaySegment struct {
	AgentID string `json:"agentId"`
	// DeployID is the v2 rule identity of a segment added by a topology
	// change, always equal to Runtime.ID; empty for a segment running under
	// its business rule ID (see effectiveRuleID).
	DeployID                 string            `json:"deployId,omitempty"`
	Runtime                  relayruntime.Rule `json:"runtime"`
	AckState                 string            `json:"ackState"`
	AckAt                    int64             `json:"ackAt"`
	LastLease                int64             `json:"lastLease"`
	SealedTLSKey             string            `json:"sealedTlsKey,omitempty"`
	ProtocolVersion          int               `json:"protocolVersion,omitempty"`
	ConfigGeneration         int64             `json:"configGeneration,omitempty"`
	AppliedGeneration        int64             `json:"appliedGeneration,omitempty"`
	RuntimeHash              string            `json:"runtimeHash,omitempty"`
	LastCommandID            string            `json:"lastCommandId,omitempty"`
	LastCommandAction        string            `json:"lastCommandAction,omitempty"`
	StopConfirmed            bool              `json:"stopConfirmed,omitempty"`
	EverReady                bool              `json:"everReady,omitempty"`
	RuntimeObservedAt        int64             `json:"runtimeObservedAt,omitempty"`
	RuntimeState             string            `json:"runtimeState,omitempty"`
	FirewallStatus           string            `json:"firewallStatus,omitempty"`
	IssuedRateMbps           int64             `json:"issuedRateMbps,omitempty"`
	IssuedEntitlementVersion int64             `json:"issuedEntitlementVersion,omitempty"`
	// IssuedUDP is Runtime.UDP as last issued, so a hop opening UDP is not
	// ready until the Agent has applied it.
	IssuedUDP bool `json:"issuedUdp,omitempty"`
	// IssuedVersion is Runtime.Version as last issued (from v2.18.0; 0 for
	// commands issued before, which counts as unknown and is reissued once).
	// A quick pause and resume bumps the version without changing the runtime
	// hash; the new version is still issued so the stored command never lags
	// behind the rule.
	IssuedVersion int64 `json:"issuedVersion,omitempty"`
	// A ready ACK for the previous source policy cannot confirm an unissued edit.
	FrontSourcesPending bool `json:"frontSourcesPending,omitempty"`
	ConfigError         bool `json:"configError,omitempty"`
	// Display-only fields populated exclusively in admin RelayRuleView responses; never persisted.
	AgentName             string `json:"agentName,omitempty"`
	StageRole             string `json:"stageRole,omitempty"`
	Billing               bool   `json:"billing,omitempty"`
	AllowedSourcesMode    string `json:"allowedSourcesMode,omitempty"`
	AllowedSourcesSummary string `json:"allowedSourcesSummary,omitempty"`
}
type UserRule struct {
	ID                        string         `json:"id"`
	UserID                    string         `json:"userId"`
	RouteID                   string         `json:"routeId"`
	RouteName                 string         `json:"routeName"`
	TargetHash                string         `json:"targetHash"`
	TargetHost                string         `json:"targetHost"`
	TargetPort                int            `json:"targetPort"`
	Version                   int64          `json:"version"`
	State                     string         `json:"state"`
	EntryAddress              string         `json:"entryAddress,omitempty"`
	EntryPort                 int            `json:"entryPort,omitempty"`
	SealedConfig              string         `json:"sealedConfig,omitempty"`
	Segments                  []RelaySegment `json:"segments,omitempty"`
	CreatedAt                 int64          `json:"createdAt"`
	DeleteAfter               int64          `json:"deleteAfter,omitempty"`
	HasFront                  bool           `json:"hasFront"`
	FrontHost                 string         `json:"frontHost,omitempty"` // registered front IP; restores the entry ACL
	FrontTaskID               string         `json:"frontTaskId,omitempty"`
	FrontStatus               string         `json:"frontStatus,omitempty"`
	RequestID                 string         `json:"requestId"`
	TrafficBytes              int64          `json:"trafficBytes"`
	InputBytes                int64          `json:"inputBytes"`
	OutputBytes               int64          `json:"outputBytes"`
	TrafficEntitlementVersion int64          `json:"trafficEntitlementVersion"`
	EntitlementVersion        int64          `json:"entitlementVersion"`
	TrafficMode               string         `json:"trafficMode"`
	TrafficMultiplierPermille int64          `json:"trafficMultiplierPermille"`
	TLSExpiresAt              int64          `json:"tlsExpiresAt,omitempty"`
	ReconcileState            string         `json:"reconcileState,omitempty"`
	// Verify is the target verification of this rule (see relay_verify_routes.go).
	Verify *RuleVerify `json:"verify,omitempty"`
	// UDP is "pending" for a rule that opens UDP once its target passes a
	// check, then "on" (see relay_udp.go); empty for TCP only.
	UDP string `json:"udp,omitempty"`
	// FrontUDP: the customer front forwards UDP too.
	FrontUDP bool `json:"frontUdp,omitempty"`
	// Migration is a topology change in progress; RetiringSegments are the
	// segments it left that still hold ports (see relay_segments.go).
	Migration        *RuleMigration    `json:"migration,omitempty"`
	RetiringSegments []RetiringSegment `json:"retiringSegments,omitempty"`
	// BusinessRuleID is set only on an archive record kept under a segment's
	// own v2 identity (relay_rule_archive[DeployID]); it names the rule.
	BusinessRuleID string `json:"businessRuleId,omitempty"`
	// FrontOp is a customer front being attached or replaced on an existing
	// rule (relay_front_reprovision.go); FrontOpNotice is the last outcome
	// that needs the member's attention.
	FrontOp       *RuleFrontOp `json:"frontOp,omitempty"`
	FrontOpNotice string       `json:"frontOpNotice,omitempty"`
	// FrontTargetHost and FrontTargetPort are where the customer front
	// forwards to: the entry address and port it was deployed against.
	FrontTargetHost string `json:"frontTargetHost,omitempty"`
	FrontTargetPort int    `json:"frontTargetPort,omitempty"`
	// EntryAddressUpdatedAt is when the address or port in the member's
	// configuration last changed, so a new download is needed;
	// FrontReprovisionNeeded asks a fronted rule to update its front.
	EntryAddressUpdatedAt  int64 `json:"entryAddressUpdatedAt,omitempty"`
	FrontReprovisionNeeded bool  `json:"frontReprovisionNeeded,omitempty"`
	// A move to another route (relay_cross_migrate.go): the source keeps
	// running until SourceGraceUntil, counted from when the new rule could be
	// downloaded (its DownloadReadyAt).
	CrossMigrationID   string `json:"crossMigrationId,omitempty"`
	MigratedFromRuleID string `json:"migratedFromRuleId,omitempty"`
	MigratedToRuleID   string `json:"migratedToRuleId,omitempty"`
	DownloadReadyAt    int64  `json:"downloadReadyAt,omitempty"`
	SourceGraceHours   int    `json:"sourceGraceHours,omitempty"`
	SourceGraceUntil   int64  `json:"sourceGraceUntil,omitempty"`
}
type UserTarget struct {
	Hash       string `json:"hash"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	ResetUntil int64  `json:"resetUntil"`
}
type TrafficCursor struct {
	Sequence    int64 `json:"sequence"`
	InputBytes  int64 `json:"inputBytes"`
	OutputBytes int64 `json:"outputBytes"`
	Remainder   int64 `json:"remainder,omitempty"`
}

// Rates are per forwarding rule and per direction, never a shared account pool.
func relayRate(user *User, route Route) int64 {
	if user == nil {
		return 0
	}
	return max(1, min(user.RateMbps, route.RateMbps))
}

type RelayRuleView struct {
	UserRule
	UserEmail          string `json:"userEmail,omitempty"`
	EffectiveRateMbps  int64  `json:"effectiveRateMbps"`
	AppliedRateMbps    int64  `json:"appliedRateMbps"`
	SyncState          string `json:"syncState"`
	ReadySegments      int    `json:"readySegments"`
	TotalSegments      int    `json:"totalSegments"`
	StopDeadline       int64  `json:"stopDeadline,omitempty"`
	ControlStatus      string `json:"controlStatus,omitempty"`
	RuntimeStatus      string `json:"runtimeStatus,omitempty"`
	RuntimeObservedAt  int64  `json:"runtimeObservedAt,omitempty"`
	StopStatus         string `json:"stopStatus,omitempty"`
	OfflinePolicy      string `json:"offlinePolicy,omitempty"`
	KeepLastConfirmed  bool   `json:"keepLastConfirmed"`
	AccountingDegraded bool   `json:"accountingDegraded,omitempty"`
	// VerifyMode is the policy now in force; VerifyPauseAt, while a failed
	// rule is in its grace period, is when it will be paused.
	VerifyMode    string `json:"verifyMode,omitempty"`
	VerifyPauseAt int64  `json:"verifyPauseAt,omitempty"`
	// Online changes (relay_rule_view.go). ConfigUpdatedAt is when the
	// member's configuration last changed address or port: one downloaded
	// before it must be downloaded again.
	ConfigUpdatedAt      int64                    `json:"configUpdatedAt,omitempty"`
	Migrating            bool                     `json:"migrating,omitempty"`
	MigrationBlocksFront bool                     `json:"migrationBlocksFront"`
	MigrationStage       string                   `json:"migrationStage,omitempty"`
	MigrationStalled     bool                     `json:"migrationStalled,omitempty"`
	MigrationMessage     string                   `json:"migrationMessage,omitempty"`
	RetiringPending      int                      `json:"retiringPending,omitempty"`
	GraceUntil           int64                    `json:"graceUntil,omitempty"`
	FrontOpKind          string                   `json:"frontOpKind,omitempty"`
	FrontOpStage         string                   `json:"frontOpStage,omitempty"`
	CrossMigration       *RelayCrossMigrationView `json:"crossMigration,omitempty"`
}

func relaySegmentReady(s *State, seg RelaySegment, now int64) bool {
	agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
	if seg.ProtocolVersion == relayruntime.ProtocolV2 {
		return ok && seg.AckState == "ready" && seg.LastCommandAction == "upsert" && seg.ConfigGeneration > 0 && seg.AppliedGeneration == seg.ConfigGeneration && seg.IssuedRateMbps == seg.Runtime.RateMbps && seg.IssuedEntitlementVersion == seg.Runtime.EntitlementVersion && seg.IssuedUDP == seg.Runtime.UDP && !seg.FrontSourcesPending && !seg.StopConfirmed && agent.Enabled && agent.LastSeen > now-relayLeaseMS && !relayAgentRecoveryRequired(s, agent)
	}
	return false
}

func relayRuleView(s *State, rule UserRule, admin bool, now int64) RelayRuleView {
	return relayRuleViewWithIndex(s, rule, admin, now, nil)
}
func relayRuleViewWithIndex(s *State, rule UserRule, admin bool, now int64, idx *relayRuleIndex) RelayRuleView {
	u := s.Users[rule.UserID]
	route, _ := LoadDoc[Route](s, "routes", rule.RouteID)
	out := RelayRuleView{UserRule: relayPublicRule(rule), EffectiveRateMbps: relayRate(u, route), SyncState: rule.State, TotalSegments: len(rule.Segments)}
	if admin {
		out.UserRule = relaySanitizedRule(rule)
		out.TargetHash = ""
		if u != nil {
			out.UserEmail = u.Email
		}
		relayEnrichAdminSegments(s, &out.UserRule, rule, route)
	}
	policyCurrent := rule.EntitlementVersion == entitlementVersion(s, rule.UserID)
	stopped := true
	// segments: active-only (readiness and stop state describe the running topology)
	for _, seg := range rule.Segments {
		current := seg.Runtime.RateMbps == out.EffectiveRateMbps && seg.Runtime.Version == rule.Version
		policyCurrent = policyCurrent && current
		if current && relaySegmentReady(s, seg, now) {
			out.ReadySegments++
		}
		if !relaySegmentStopped(seg, now) {
			stopped = false
			out.StopDeadline = max(out.StopDeadline, seg.LastLease)
		}
	}
	if !policyCurrent {
		out.ReadySegments = 0
	}
	switch rule.State {
	case "active", "pending":
		if !relayEntitled(u, now) || !route.Enabled || !userCanUseRoute(u, route) {
			out.SyncState = "unavailable"
		} else if !policyCurrent || out.TotalSegments == 0 || out.ReadySegments != out.TotalSegments {
			out.SyncState, out.State = "syncing", "pending"
		} else {
			out.SyncState = "active"
			out.AppliedRateMbps = out.EffectiveRateMbps
		}
	case "paused":
		if !stopped {
			out.SyncState = "pausing"
		}
	case "revoking":
		out.StopDeadline = rule.DeleteAfter
	}
	out.OfflinePolicy = "unconfirmed"
	if relayRuleUsesV2(s, rule) {
		out.OfflinePolicy, out.KeepLastConfirmed = "keep_last", len(rule.Segments) > 0
		allReportedRunning := len(rule.Segments) > 0
		out.ControlStatus, out.RuntimeStatus = "online", "unknown"
		// segments: active-only (control and runtime status describe the running topology)
		for _, seg := range rule.Segments {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
			if agent.LastSeen <= now-relayLeaseMS {
				out.ControlStatus = "offline"
			}
			out.RuntimeObservedAt = max(out.RuntimeObservedAt, seg.RuntimeObservedAt)
			out.AccountingDegraded = out.AccountingDegraded || agent.AccountingDegraded
			runtimeState := seg.RuntimeState
			if runtimeState == "" {
				runtimeState = seg.AckState
			}
			allReportedRunning = allReportedRunning && runtimeState == "ready"
			if seg.ProtocolVersion != relayruntime.ProtocolV2 {
				out.OfflinePolicy = "mixed"
			}
			currentAck := seg.AckState == "stopped" || seg.AckState == "ready" && !seg.FrontSourcesPending
			out.KeepLastConfirmed = out.KeepLastConfirmed && seg.ProtocolVersion == relayruntime.ProtocolV2 && seg.ConfigGeneration > 0 && seg.AppliedGeneration == seg.ConfigGeneration && currentAck && agent.KeepLastConfirmed
		}
		if allReportedRunning {
			out.RuntimeStatus = "last_reported_running"
		} else {
			out.RuntimeStatus = "partial_unknown"
		}
		if stopped {
			out.RuntimeStatus, out.StopStatus = "last_reported_stopped", "confirmed"
		} else if rule.State == "paused" || rule.State == "revoking" {
			out.StopStatus = "pending"
		}
		out.StopDeadline = 0
		if relayRecoveryRequired(s, rule) {
			out.ReconcileState, out.SyncState = "recovery_required", "recovery_required"
			out.KeepLastConfirmed = false
		}
	}
	if rule.ReconcileState == "config_error" {
		out.SyncState, out.AppliedRateMbps = "config_error", 0
	}
	if rule.State == "active" || rule.State == "pending" || rule.State == "awaiting_front" {
		// segments: active-only (a firewall warning concerns a listener the member uses)
		for _, seg := range rule.Segments {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
			if agent.LastSeen > now-relayLeaseMS && (out.SyncState == "active" || out.SyncState == "syncing" || out.SyncState == "awaiting_front") && (seg.FirewallStatus == "error" || seg.FirewallStatus == "pending") {
				out.SyncState, out.AppliedRateMbps = "firewall_pending", 0
			}
		}
	}
	relayVerifyView(s, &out, rule, admin)
	relayChangeView(s, &out, rule, admin, now, idx)
	return out
}

// Invalidate every hop together, before accepting ACKs for the previous policy.
// Called by both cleanup and sync, including paused/failed rules that may resume.
func relayRefreshPolicy(s *State, rule *UserRule) {
	u := s.Users[rule.UserID]
	route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
	if !ok || u == nil || rule.State == "revoking" || len(rule.Segments) == 0 {
		return
	}
	if relayRecoveryRequired(s, *rule) {
		return
	}
	rate, entitlement := relayRate(u, route), entitlementVersion(s, rule.UserID)
	changed := rule.EntitlementVersion != entitlement
	now := time.Now().UnixMilli()
	// Segments being prepared and an old entry inside its grace period serve
	// on the same terms as the running topology.
	relayRuleEachLiveSegment(rule, now, func(seg *RelaySegment) {
		changed = changed || seg.Runtime.RateMbps != rate
	})
	if !changed {
		return
	}
	rule.Version++
	rule.EntitlementVersion = entitlement
	relayRuleEachLiveSegment(rule, now, func(seg *RelaySegment) {
		seg.Runtime.Version, seg.Runtime.RateMbps, seg.Runtime.EntitlementVersion = rule.Version, rate, entitlement
		if seg.ProtocolVersion != relayruntime.ProtocolV2 {
			seg.AckState, seg.AckAt = "pending", 0
		}
	})
	if rule.State == "active" || rule.State == "pending" {
		rule.State = "pending"
	}
}

func relayRuleAssociation(s *State, rule UserRule) string {
	email := rule.UserID
	if u := s.Users[rule.UserID]; u != nil {
		email = u.Email
	}
	return fmt.Sprintf("%s / %s（规则 %s，%s）", email, rule.RouteName, rule.ID, rule.State)
}

func validatePortRanges(ranges []PortRange) error {
	if len(ranges) == 0 || len(ranges) > 50 {
		return errors.New("请设置1–50个可用端口区间")
	}
	copyRanges := append([]PortRange{}, ranges...)
	sort.Slice(copyRanges, func(i, j int) bool { return copyRanges[i].Start < copyRanges[j].Start })
	for i, r := range copyRanges {
		if r.Start < 1 || r.End > 65535 || r.Start > r.End {
			return errors.New("端口范围须为1–65535且起点不大于终点")
		}
		if i > 0 && r.Start <= copyRanges[i-1].End {
			return errors.New("端口范围不能重叠")
		}
	}
	return nil
}
func relayPortAllowed(ranges []PortRange, port int) bool {
	for _, r := range ranges {
		if port >= r.Start && port <= r.End {
			return true
		}
	}
	return false
}
func relayRouteAgents(route Route) []string {
	out := []string{route.EntryAgentID}
	for _, hop := range route.Hops {
		out = append(out, hop.AgentIDs...)
	}
	out = append(out, route.Exit.AgentIDs...)
	return out
}
func relayEffective(s *State, route Route) (bool, bool) {
	required, online := route.RequireFront, true
	now := time.Now().UnixMilli()
	for _, id := range relayRouteAgents(route) {
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		if !ok || !agent.Enabled || agent.LastSeen < now-relayLeaseMS || relayAgentRecoveryRequired(s, agent) {
			online = false
		}
	}
	return required, online
}

// Only newly issued rules require the new feature. Existing rules on older
// Agents continue to sync unchanged until an explicitly scheduled upgrade.
func relayRouteSocksGuardReady(s *State, route Route) bool {
	return relayAgentsCapable(s, relayRouteAgents(route), relayruntime.SocksGuardCapability)
}

// relayAgentsCapable: every listed Agent exists and reported the capability.
func relayAgentsCapable(s *State, ids []string, capability string) bool {
	for _, id := range ids {
		agent, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		if !ok || !slices.Contains(agent.Capabilities, capability) {
			return false
		}
	}
	return true
}
func relayValidateRoute(s *State, route Route) error {
	if route.Name == "" || len(route.Name) > 100 || route.EntryAgentID == "" || len(route.Hops) > 8 || route.RateMbps < 1 || route.RateMbps > 100000 || route.Level < 1 || route.Level > 3 {
		return errors.New("线路名称、入口、速率、等级或跳数无效")
	}
	if err := relayAddress(route.EntryAddress); err != nil {
		return err
	}
	stages := append(append([]RouteStage{}, route.Hops...), route.Exit)
	if route.Type == "port_forward" {
		stages = nil
	}
	seen := map[string]bool{route.EntryAgentID: true}
	if _, ok := LoadDoc[RelayAgent](s, "relay_agents", route.EntryAgentID); !ok {
		return errors.New("入口Agent不存在")
	}
	for index, stage := range stages {
		if len(stage.AgentIDs) < 1 || len(stage.AgentIDs) > 8 {
			return errors.New("每跳须选择1–8个Agent")
		}
		if stage.Protocol != "tcp" && stage.Protocol != "tls" {
			return errors.New("跳间协议只支持 TCP 或 TLS")
		}
		if stage.Strategy != "round" && stage.Strategy != "rand" && stage.Strategy != "fifo" {
			return errors.New("负载策略须为round/rand/fifo")
		}
		for _, id := range stage.AgentIDs {
			ag, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
			if !ok || ag.Capability != "relay" {
				return errors.New("仅可选择relay能力Agent")
			}
			single := route.Type != "tunnel" && len(route.Hops) == 0 && index == 0 && len(stage.AgentIDs) == 1 && id == route.EntryAgentID
			if seen[id] && !single {
				return errors.New("线路不能包含重复节点或环路")
			}
			seen[id] = true
			if stage.ConnectIP != "" && !relayNodeHasAddress(ag, stage.ConnectIP) {
				return errors.New("显式连接IP必须是所有候选节点共同拥有的已配置地址")
			}
			connect, err := relayConnectionAddress(ag, route.AddressPreference, stage.ConnectIP)
			if err != nil {
				return err
			}
			if err := relayHopFamilyCheck(s, route, stages, index, ag, connect); err != nil {
				return err
			}
		}
	}
	return nil
}

// relayHopFamilyCheck refuses a hop whose previous layer cannot be admitted
// by it. A hop admits only the registered addresses of the previous layer
// (relayStageAllowedSources), so a previous node with registered addresses
// but none in the family of this hop's connection address would connect from
// an address the hop refuses. A route that admits any source at its hops
// does not depend on registered addresses and is not checked.
func relayHopFamilyCheck(s *State, route Route, stages []RouteStage, index int, next RelayAgent, connect string) error {
	ip := net.ParseIP(connect)
	if route.AllowAnyHopSource || ip == nil {
		return nil
	}
	v4 := ip.To4() != nil
	family := "IPv6"
	if v4 {
		family = "IPv4"
	}
	upstream := []string{route.EntryAgentID}
	if index > 0 {
		upstream = stages[index-1].AgentIDs
	}
	for _, id := range upstream {
		if id == next.ID {
			continue
		}
		previous, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		if !ok {
			continue
		}
		registered, matching := false, false
		for _, address := range relayNodeAddresses(previous) {
			if a := net.ParseIP(address); a != nil {
				registered = true
				matching = matching || (a.To4() != nil) == v4
			}
		}
		if registered && !matching {
			return fmt.Errorf("节点「%s」没有登记 %s 地址，下一跳「%s」按 %s 地址连接时会拒绝它的来源：请为上一跳登记同协议族的公网地址、调整连接地址偏好或显式连接 IP，或开启「跳间不限制下游源 IP」", relayAgentLabel(previous), family, relayAgentLabel(next), family)
		}
	}
	return nil
}

func relayAgentLabel(agent RelayAgent) string {
	if agent.Name != "" {
		return agent.Name
	}
	return agent.ID
}
func relayAddress(address string) error {
	if ip := net.ParseIP(address); ip != nil {
		return executor.PublicIP(address)
	}
	if strings.ContainsAny(address, "/:@ \\?#\r\n") || len(address) > 253 || !strings.Contains(address, ".") {
		return errors.New("入口须为公网IP或合法域名")
	}
	for _, label := range strings.Split(address, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("域名格式无效")
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return errors.New("域名格式无效")
			}
		}
	}
	return nil
}

// relayPublicRule is a member's view of their own rule. It is built field by
// field, so a field added to UserRule stays out of member responses until it
// is deliberately listed here: no entry address or port, segments, topology
// change, sealed configuration, target hash or front address.
func relayPublicRule(rule UserRule) UserRule {
	if rule.Verify != nil {
		c := *rule.Verify
		c.PassedConfig, c.RequestGeneration = "", 0
		rule.Verify = &c
	}
	return UserRule{
		ID: rule.ID, UserID: rule.UserID, RouteID: rule.RouteID, RouteName: rule.RouteName,
		TargetHost: rule.TargetHost, TargetPort: rule.TargetPort,
		Version: rule.Version, State: rule.State, CreatedAt: rule.CreatedAt, DeleteAfter: rule.DeleteAfter,
		// FrontTaskID is the member's own front task, which their page opens.
		HasFront: rule.HasFront, FrontTaskID: rule.FrontTaskID, FrontStatus: rule.FrontStatus, RequestID: rule.RequestID,
		TrafficBytes: rule.TrafficBytes, InputBytes: rule.InputBytes, OutputBytes: rule.OutputBytes,
		TrafficEntitlementVersion: rule.TrafficEntitlementVersion, EntitlementVersion: rule.EntitlementVersion,
		TrafficMode: rule.TrafficMode, TrafficMultiplierPermille: rule.TrafficMultiplierPermille,
		TLSExpiresAt: rule.TLSExpiresAt, ReconcileState: rule.ReconcileState,
		Verify: rule.Verify, UDP: rule.UDP, FrontUDP: rule.FrontUDP,
		FrontOpNotice: rule.FrontOpNotice, FrontReprovisionNeeded: rule.FrontReprovisionNeeded,
	}
}

// relaySanitizedRule is the administrator's view: every segment list keeps
// its diagnostics but loses targets, source lists and TLS material.
func relaySanitizedRule(rule UserRule) UserRule {
	rule.SealedConfig = ""
	rule.Segments = sanitizeRelaySegments(rule.Segments)
	if rule.Migration != nil {
		migration := *rule.Migration
		migration.WidenedACLs = nil
		migration.PendingSegments = sanitizeRelaySegments(migration.PendingSegments)
		migration.SealedConfig = ""
		holds := make([]ACLHold, len(migration.ACLHolds))
		for i, hold := range migration.ACLHolds {
			hold.FinalSources, hold.OriginalSources = nil, nil
			holds[i] = hold
		}
		migration.ACLHolds = holds
		rule.Migration = &migration
	}
	if rule.FrontOp != nil {
		op := *rule.FrontOp
		op.PrevAllowedSources = nil
		rule.FrontOp = &op
	}
	if rule.RetiringSegments != nil {
		retiring := append([]RetiringSegment(nil), rule.RetiringSegments...)
		for i := range retiring {
			sanitizeRelaySegment(&retiring[i].RelaySegment)
		}
		rule.RetiringSegments = retiring
	}
	return rule
}

func sanitizeRelaySegments(segments []RelaySegment) []RelaySegment {
	if segments == nil {
		return nil
	}
	out := append([]RelaySegment(nil), segments...)
	for i := range out {
		sanitizeRelaySegment(&out[i])
	}
	return out
}

func sanitizeRelaySegment(seg *RelaySegment) {
	seg.Runtime.Targets = nil
	seg.Runtime.AllowedSources = nil
	seg.Runtime.TLSCertificate = ""
	seg.Runtime.TLSPrivateKey = ""
	seg.Runtime.TargetTLS = nil
	seg.SealedTLSKey = ""
}
func relayReservePort(s *State, agent RelayAgent) (int, error) {
	return relayReservePortWithReader(s, agent, cryptorand.Reader)
}

func relayReservePortWithReader(s *State, agent RelayAgent, random io.Reader, pending ...map[string]int) (int, error) {
	return relayChoosePort(agent, random, relayUsedPorts(s, agent, pending...), nil)
}

func relayChoosePort(agent RelayAgent, random io.Reader, used, pending map[int]bool) (int, error) {
	available := make([]int, 0)
	for _, pr := range agent.PortRanges {
		for p := pr.Start; p <= pr.End; p++ {
			if !used[p] && !pending[p] {
				available = append(available, p)
			}
		}
	}
	if len(available) == 0 {
		return 0, errors.New("Agent端口池已耗尽")
	}
	index, err := cryptorand.Int(random, big.NewInt(int64(len(available))))
	if err != nil {
		return 0, errors.New("安全随机端口分配失败")
	}
	return available[index.Int64()], nil
}

// relayPortFree reports whether port is in the node's ranges and held by no
// segment, archive or pending claim on it or on a node sharing its address.
func relayPortFree(s *State, agent RelayAgent, port int, pending ...map[string]int) bool {
	return relayPortAllowed(agent.PortRanges, port) && !relayUsedPorts(s, agent, pending...)[port]
}

// A build batch lives only inside one Store.Update. Each target node gets
// one view of all ports held on any of its addresses, including archives.
type relayBuildBatch struct {
	agents map[string]RelayAgent
	used   map[string]map[int]bool
	usage  map[string]int
}

func newRelayBuildBatch() *relayBuildBatch {
	return &relayBuildBatch{agents: map[string]RelayAgent{}, used: map[string]map[int]bool{}, usage: map[string]int{}}
}

func (b *relayBuildBatch) reserve(s *State, agent RelayAgent, claims map[string]int) (int, error) {
	if b.used[agent.ID] == nil {
		b.agents[agent.ID] = agent
		b.used[agent.ID] = relayUsedPorts(s, agent)
	}
	pending := map[int]bool{}
	for id, port := range claims {
		if relayShareAddress(agent, b.agents[id]) {
			pending[port] = true
		}
	}
	return relayChoosePort(agent, cryptorand.Reader, b.used[agent.ID], pending)
}

// Publish claims only after the entire rule was built. A rejected member
// must not consume ports or catalogue capacity needed by the next member.
func (b *relayBuildBatch) accept(claims map[string]int) {
	for id, port := range claims {
		b.usage[id]++
		for peer, agent := range b.agents {
			if relayShareAddress(b.agents[id], agent) {
				b.used[peer][port] = true
			}
		}
	}
}

func relayShareAddress(a, b RelayAgent) bool {
	if a.ID == b.ID {
		return true
	}
	for _, address := range relayNodeAddresses(a) {
		if relayNodeHasAddress(b, address) {
			return true
		}
	}
	return false
}

// relayUsedPorts lists the ports held on the node's addresses.
func relayUsedPorts(s *State, agent RelayAgent, pending ...map[string]int) map[int]bool {
	used := map[int]bool{}
	peers := map[string]bool{agent.ID: true}
	shared := func(id string) bool {
		if same, ok := peers[id]; ok {
			return same
		}
		other, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
		peers[id] = ok && relayShareAddress(agent, other)
		return peers[id]
	}
	// Earlier segments in this same transaction are not persisted yet. Include
	// their claims when distinct identities share an explicitly configured IP.
	for _, claims := range pending {
		for id, port := range claims {
			if shared(id) {
				used[port] = true
			}
		}
	}
	now := time.Now().UnixMilli()
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		for _, seg := range relayRuleAllSegments(rule) {
			if shared(seg.AgentID) {
				used[seg.Runtime.ListenPort] = true
			}
		}
	}
	// A normal archive contains exact stopped proof and releases its port. A
	// restored/recovery-retained archive without that terminal proof must remain
	// reserved until reconciliation proves the old listener is gone.
	for _, rule := range ListDocs[UserRule](s, "relay_rule_archive") {
		if rule.State == "revoked" && relayRuleRevoked(rule, now) {
			continue
		}
		for _, seg := range relayRuleAllSegments(rule) {
			if shared(seg.AgentID) {
				used[seg.Runtime.ListenPort] = true
			}
		}
	}
	return used
}

func orderedRoutes(s *State) []Route {
	routes := ListDocs[Route](s, "routes")
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Order != routes[j].Order {
			return routes[i].Order < routes[j].Order
		}
		return routes[i].ID < routes[j].ID
	})
	return routes
}

func orderedRelayAgents(s *State) []RelayAgent {
	agents := ListDocs[RelayAgent](s, "relay_agents")
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].Order != agents[j].Order {
			return agents[i].Order < agents[j].Order
		}
		if agents[i].Name != agents[j].Name {
			return agents[i].Name < agents[j].Name
		}
		return agents[i].ID < agents[j].ID
	})
	return agents
}

func routeLevel(level int) int { return entitlementLevel(level) }
func userCanUseRoute(user *User, route Route) bool {
	return user != nil && entitlementLevel(user.Level) >= routeLevel(route.Level)
}
func relayEntitled(u *User, now int64) bool {
	return u != nil && u.Status == "active" && u.ExpiresAt > now && u.TrafficUsed < u.TrafficTotal
}

func ruleTrafficEntitlementVersion(rule UserRule) int64 {
	if rule.TrafficEntitlementVersion != 0 {
		return rule.TrafficEntitlementVersion
	}
	return rule.EntitlementVersion
}

// resetUserRuleTraffic clears the counters shown for the new entitlement but
// deliberately preserves cumulative agent cursors. Keeping those baselines is
// what prevents the agent's old lifetime totals from being charged again.
func resetUserRuleTraffic(s *State, userID string, nextEntitlementVersion int64) error {
	for _, collection := range []string{"user_rules", "relay_rule_archive"} {
		for key := range s.Docs[collection] {
			rule, ok := LoadDoc[UserRule](s, collection, key)
			if !ok || rule.UserID != userID {
				continue
			}
			rule.TrafficBytes, rule.InputBytes, rule.OutputBytes = 0, 0, 0
			rule.TrafficEntitlementVersion = nextEntitlementVersion
			if err := SaveDoc(s, collection, key, rule); err != nil {
				return err
			}
		}
	}
	return nil
}
func relayRevoke(rule *UserRule, now int64, deleteConfig bool) {
	rule.State = "revoking"
	if deleteConfig {
		rule.SealedConfig = ""
	}
	// The timestamp only schedules reconsideration. Exact node stop ACKs,
	// not a historical lease deadline, decide whether resources are released.
	rule.DeleteAfter = now
}

func (a *App) RegisterRelay(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/routes", a.relayRoutes)
	mux.HandleFunc("GET /api/user/rules", a.relayUserRules)
	mux.HandleFunc("POST /api/user/routes/{route}/rules", a.relayCreateRule)
	mux.HandleFunc("PATCH /api/user/routes/{route}/rules", a.relayEditRule)
	mux.HandleFunc("DELETE /api/user/routes/{route}/rules", a.relayDeleteRule)
	mux.HandleFunc("POST /api/user/routes/{route}/attach-front", a.relayAttachFront)
	mux.HandleFunc("POST /api/user/routes/{route}/reprovision-front", a.relayReprovisionFront)
	mux.HandleFunc("POST /api/user/routes/{route}/finalize-migration", a.relayFinalizeMigrationUser)
	mux.HandleFunc("GET /api/user/routes/{route}/config", a.relayDownload)
	mux.HandleFunc("POST /api/user/routes/{route}/diagnose", a.relayDiagnose)
	mux.HandleFunc("POST /api/user/routes/{route}/verify", a.relayVerifyNow)
	mux.HandleFunc("POST /api/user/target/reset", a.relayResetTarget)
	mux.HandleFunc("GET /api/user/traffic", a.relayTraffic)
	mux.HandleFunc("GET /api/user/probe", a.relayProbeView)
	mux.HandleFunc("GET /api/admin/relay-agents", a.relayAgents)
	mux.HandleFunc("POST /api/admin/relay-agents", a.relaySaveAgent)
	mux.HandleFunc("PUT /api/admin/relay-agents/order", a.relayReorderAgents)
	mux.HandleFunc("PUT /api/admin/relay-agents/{id}", a.relaySaveAgent)
	mux.HandleFunc("POST /api/admin/relay-agents/{id}/preview-save", a.relayPreviewAgent)
	mux.HandleFunc("DELETE /api/admin/relay-agents/{id}", a.relayDeleteAgent)
	mux.HandleFunc("POST /api/admin/relay-agents/{id}/enrollment", a.relayRenewEnrollment)
	mux.HandleFunc("POST /api/admin/relay-agents/{id}/fresh-reset", a.relayFreshResetAgent)
	mux.HandleFunc("POST /api/admin/relay-agents/{id}/archive", a.relayArchiveAgent)
	mux.HandleFunc("GET /api/admin/routes", a.relayRoutes)
	mux.HandleFunc("POST /api/admin/routes", a.relaySaveRoute)
	mux.HandleFunc("PUT /api/admin/routes/order", a.relayReorderRoutes)
	mux.HandleFunc("PUT /api/admin/routes/{id}", a.relaySaveRoute)
	mux.HandleFunc("POST /api/admin/routes/{id}/preview-save", a.relayPreviewRoute)
	mux.HandleFunc("POST /api/admin/routes/{id}/migrate-rules", a.relayMigrateRules)
	mux.HandleFunc("DELETE /api/admin/routes/{id}", a.relayDeleteRoute)
	mux.HandleFunc("POST /api/admin/routes/{id}/move", a.relayMoveRoute)
	mux.HandleFunc("POST /api/admin/routes/{id}/purge-rules", a.relayPurgeRouteRules)
	mux.HandleFunc("GET /api/admin/user-rules", a.relayUserRules)
	mux.HandleFunc("GET /api/admin/relay-accounting", a.relayAccountingV2)
	mux.HandleFunc("GET /api/admin/user-rules/{id}", a.relayAdminRule)
	mux.HandleFunc("GET /api/admin/user-rules/{id}/hop-status", a.relayAdminRuleHopStatus)
	mux.HandleFunc("PATCH /api/admin/user-rules/{id}", a.relayEditRule)
	mux.HandleFunc("DELETE /api/admin/user-rules/{id}", a.relayDeleteRule)
	mux.HandleFunc("POST /api/admin/user-rules/{id}/verify", a.relayAdminVerify)
	mux.HandleFunc("POST /api/admin/user-rules/{id}/finalize-migration", a.relayFinalizeMigrationAdmin)
	for _, action := range []string{"cancel-migration", "force-cutover", "end-grace", "force-retire"} {
		mux.HandleFunc("POST /api/admin/user-rules/{id}/"+action, a.relayMigrationAction(action))
	}
	mux.HandleFunc("POST /api/relay-agent/register", a.relayRegisterAgent)
	mux.HandleFunc("POST /api/relay-agent/enrollment-check", a.relayEnrollmentCheck)
	mux.HandleFunc("POST /api/relay-agent/sync", func(w http.ResponseWriter, r *http.Request) {
		Fail(w, http.StatusGone, "此节点程序已不再受支持，请升级为 keep_last 节点后连接")
	})
	mux.HandleFunc("POST /api/relay-agent/v2/sync", a.relaySyncAgentV2)
}
func (a *App) relayRoutes(w http.ResponseWriter, r *http.Request) {
	admin := strings.Contains(r.URL.Path, "/admin/")
	var user *User
	if admin {
		if _, err := a.Admin(r); err != nil {
			commerceError(w, 403, err)
			return
		}
	} else {
		var err error
		user, err = a.User(r)
		if err != nil {
			commerceError(w, 401, err)
			return
		}
	}
	out := []Route{}
	var userRate int64
	var verifyMode string
	err := a.Store.View(func(s *State) error {
		verifyMode = relayVerifySettings(s).Donation
		if user != nil && s.Users[user.ID] != nil {
			user = s.Users[user.ID]
			userRate = user.RateMbps
		}
		routes := orderedRoutes(s)
		var legacyCounts map[string]int
		if admin {
			legacyCounts = relayLegacyBillingCountsByRoute(s, routes)
		}
		for _, route := range routes {
			if err := normalizeRelayRoute(s, &route); err != nil && !admin {
				continue
			}
			route.Level = routeLevel(route.Level)
			if admin || route.Enabled && userCanUseRoute(user, route) {
				route.RequireFront, route.Online = relayEffective(s, route)
				route.Availability = "unavailable"
				available := 0
				ids := relayRouteAgents(route)
				for _, id := range ids {
					agent, ok := LoadDoc[RelayAgent](s, "relay_agents", id)
					if ok && agent.Enabled && agent.LastSeen > time.Now().UnixMilli()-relayLeaseMS && !relayAgentRecoveryRequired(s, agent) {
						available++
					}
				}
				if route.Online {
					route.Availability = "ready"
				} else if available > 0 {
					route.Availability = "partial"
				}
				if !admin {
					route.RateMbps = relayRate(user, route)
					route.Hops = nil
					route.Exit = RouteStage{}
					route.EntryAgentID = ""
					route.EntryAddress = ""
					route.EntryAddresses = nil
					route.AllowAnyFrontSource = false
					route.AllowAnyHopSource = false
					route.LegacyEntryBillingRuleCount = 0
				} else {
					route.LegacyEntryBillingRuleCount = legacyCounts[route.ID]
				}
				out = append(out, route)
			}
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"routes": out, "verifyMode": verifyMode, "userRateMbps": userRate, "rateScope": "per_rule_per_direction", "protocols": []string{"tcp", "tls"}, "strategies": []string{"round", "rand", "fifo"}})
}
func (a *App) relayAgents(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	type relayAgentAdminView struct {
		RelayAgent
		Lifecycle               string              `json:"lifecycle"`
		CanCancelRegistration   bool                `json:"canCancelRegistration"`
		ActionHint              string              `json:"actionHint"`
		EnrollmentAllowed       bool                `json:"enrollmentAllowed"`
		EnrollmentBlockedReason string              `json:"enrollmentBlockedReason,omitempty"`
		UpgradeSupported        bool                `json:"upgradeSupported"`
		UpgradeAvailable        bool                `json:"upgradeAvailable"`
		LatestUpgrade           *AgentUpgradeRecord `json:"latestUpgrade,omitempty"`
	}
	out := []relayAgentAdminView{}
	var upgradeMeta map[string]any
	now := time.Now().UnixMilli()
	err := a.Store.View(func(s *State) error {
		for _, agent := range orderedRelayAgents(s) {
			if agent.Archived && r.URL.Query().Get("includeArchived") != "1" {
				continue
			}
			blockedReason := relayEnrollmentBlockReason(s, agent)
			_, canCancel := relayRejectedBootstrap(s, agent)
			lifecycle, hint := "待安装", "使用安装令牌在此节点 VPS 完成安装。"
			switch {
			case agent.Archived:
				lifecycle, hint = "已封存", "管理凭据已撤销，但远端中转可能继续；占用和业务记录仍保留。恢复显示后可重新关联。"
			case canCancel:
				lifecycle, hint = "首次注册未完成", "此身份从未接收中转配置，可取消失败注册后重新添加节点。"
			case relayAgentRecoveryRequired(s, agent):
				lifecycle, hint = "需要重新关联", "节点与面板状态需要核对，请使用恢复管理连接；原业务是否运行需另行检查。"
			case agent.LastSeen > now-relayLeaseMS:
				lifecycle, hint = "管理连接正常", "管理连接正常；具体中转状态请查看用户中转。"
			case agent.ProtocolVersion >= 2:
				lifecycle, hint = "管理连接中断", "原中转可能继续运行，请先检查连接，不要重复全新安装。"
			case agent.TokenHash != "":
				lifecycle, hint = "注册后等待连接", "注册已受理，正在等待节点完成配置同步。"
			}
			upgradeBlocked := agent.Archived || !agent.Enabled || relayAgentRecoveryRequired(s, agent) || agent.AccountingDegraded
			agent.RequireFront = false
			agent.TokenHash = ""
			agent.EnrollmentHash = ""
			agent.EnrollmentEpoch = ""
			clearRelayEnrollmentRetry(&agent)
			agent.Online = agent.Enabled && agent.LastSeen > now-relayLeaseMS
			agent.ControlStatus = "offline"
			if agent.LastSeen > now-relayLeaseMS {
				agent.ControlStatus = "online"
			}
			upgradeSupported, upgradeAvailable, latestUpgrade := a.computeAgentUpgradeAvailability(s, "relay", agent.ID, agent.Version, agent.Capabilities, agent.Online, upgradeBlocked, now)
			out = append(out, relayAgentAdminView{
				RelayAgent:              agent,
				Lifecycle:               lifecycle,
				CanCancelRegistration:   canCancel,
				ActionHint:              hint,
				EnrollmentAllowed:       blockedReason == "",
				EnrollmentBlockedReason: blockedReason,
				UpgradeSupported:        upgradeSupported,
				UpgradeAvailable:        upgradeAvailable,
				LatestUpgrade:           latestUpgrade,
			})
		}
		upgradeMeta = a.agentUpgradeListMetaLocked(s, "relay")
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"agents": out, "agentUpgrade": upgradeMeta})
}
func (a *App) relaySaveAgent(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var body relayAgentEditInput
	if err := Decode(r, &body); err != nil {
		commerceError(w, 400, err)
		return
	}
	in := body.RelayAgent
	if err := relayValidateAgentInput(&in); err != nil {
		commerceError(w, 400, err)
		return
	}
	in.ID = r.PathValue("id")
	enrollment := ""
	err = a.Store.Update(func(s *State) error {
		if in.ID != "" {
			old, err := relayCheckAgentEdit(s, &in)
			if err != nil {
				return err
			}
			impact, err := a.relayApplyAgentEdit(s, old, in, body, time.Now().UnixMilli())
			if err != nil {
				return err
			}
			if err := relayConfirmImpact(impact, body.ConfirmImpact, body.PreviewFingerprint); err != nil {
				return err
			}
			if old.Enabled != in.Enabled {
				if err := commerceAuditNote(s, admin.ID, "relay_agent.enabled", in.ID, strconv.FormatBool(in.Enabled)); err != nil {
					return err
				}
			}
			if !reflect.DeepEqual(relayNodeAddresses(old), relayNodeAddresses(in)) {
				return commerceAudit(s, admin.ID, "relay_agent.addresses", in.ID)
			}
			return nil
		}
		for _, other := range ListDocs[RelayAgent](s, "relay_agents") {
			// An extra IP may be an explicitly configured shared upstream VIP,
			// but a primary management address cannot name two relay identities.
			if relayNodeHasAddress(other, in.Address) || relayNodeHasAddress(in, other.Address) {
				return errors.New("此公网 IP 已登记为节点“" + other.Name + "”，请检查原节点，不要重复创建身份")
			}
		}
		in.ID = commerceID()
		in.Archived = false
		in.Order = 1
		for _, existing := range ListDocs[RelayAgent](s, "relay_agents") {
			in.Order = max(in.Order, existing.Order+1)
		}
		clearRelayEnrollmentRetry(&in)
		control, found := LoadDoc[RelayV2Control](s, "relay_v2_control", "default")
		if !found {
			control = RelayV2Control{Epoch: commerceID()}
			if err := SaveDoc(s, "relay_v2_control", "default", control); err != nil {
				return err
			}
		}
		in.EnrollmentEpoch = control.Epoch
		enrollment = commerceID() + commerceID()
		in.EnrollmentHash = commerceHash(enrollment)
		in.EnrollmentExpires = time.Now().Add(15 * time.Minute).UnixMilli()
		in.LastSeen = 0
		in.BootID, in.Version = "", ""
		in.TokenHash = ""
		in.ProtocolVersion, in.OfflinePolicy, in.Capabilities = 0, "", nil
		in.KeepLastConfirmed, in.ReconcileState, in.ControlStatus, in.AccountingDegraded = false, "", "", false
		in.RestoreFrozen = false
		in.Capability = "relay"
		in.Online = false
		return SaveDoc(s, "relay_agents", in.ID, in)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	in.TokenHash = ""
	in.EnrollmentHash = ""
	clearRelayEnrollmentRetry(&in)
	WriteJSON(w, 200, map[string]any{"agent": in, "enrollmentToken": enrollment, "installArgs": a.relayInstallationInstructions()})
}

func (a *App) relayReorderAgents(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		IDs []string `json:"ids"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, errors.New("请提供有效的排序 ID 列表"))
		return
	}
	var finalIDs []string
	err := a.Store.Update(func(s *State) error {
		ordered, ids, err := applyCustomOrder(
			orderedRelayAgents(s),
			in.IDs,
			func(agent RelayAgent) string { return agent.ID },
			func(agent *RelayAgent, order int) { agent.Order = order },
			"排序列表包含无效或已删除的节点",
		)
		if err != nil {
			return err
		}
		for _, agent := range ordered {
			if err := SaveDoc(s, "relay_agents", agent.ID, agent); err != nil {
				return err
			}
		}
		finalIDs = ids
		return nil
	})
	if err != nil {
		var inputErr orderInputError
		if errors.As(err, &inputErr) {
			commerceError(w, 400, err)
			return
		}
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true, "ids": finalIDs})
}

func (a *App) relayInstallationInstructions() map[string]any {
	return map[string]any{
		"installer": "deploy/install-agent.sh",
		"args": []string{"--capability", "relay", "--server", a.Config.PublicURL,
			"--agent", "/absolute/path/to/reviewed-msboost-agent", "--agent-sha256", "REPLACE_WITH_REVIEWED_SHA256",
			"--token-file", "/root/msboost-relay-token", "--gost-version", "3.3.3"},
		"tokenEnvironment": "MSBOOST_RELAY_ENROLLMENT_TOKEN",
		"instructions":     "先将一次性注册令牌保存到 root 所有、权限 0600 的 token-file；替换实际 Agent 路径与审核后的 SHA256，再以 sudo bash 运行 installer。不要把令牌放入命令行参数。",
	}
}

func (a *App) relayDeleteAgent(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	err := a.Store.Update(func(s *State) error {
		if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", r.PathValue("id")); ok && agent.ReconcileState == "recovery_required" {
			if _, cancelled := relayRejectedBootstrap(s, agent); !cancelled {
				return errors.New("此节点可能仍在中转；请先恢复管理连接并停止关联配置，再删除")
			}
		}
		associations := []string{}
		for _, route := range ListDocs[Route](s, "routes") {
			for _, id := range relayRouteAgents(route) {
				if id == r.PathValue("id") {
					associations = append(associations, fmt.Sprintf("线路 %s（%s）", route.Name, route.ID))
					break
				}
			}
		}
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			for _, seg := range relayRuleAllSegments(rule) {
				if seg.AgentID == r.PathValue("id") {
					associations = append(associations, relayRuleAssociation(s, rule))
					break
				}
			}
		}
		if len(associations) > 0 {
			return errors.New("节点仍有关联，请前往隧道管理 / 用户中转处理：" + strings.Join(associations, "；"))
		}
		return retireRelayAgent(s, r.PathValue("id"), time.Now().UnixMilli())
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, map[string]bool{"ok": true})
}
func (a *App) relaySaveRoute(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var in relayRouteEditInput
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	// Like the switches, an editor that omits the line description leaves it
	// as saved; one sent with no mode clears it.
	lineInfoSent := in.LineInfo != nil
	if in.LineInfo, err = normalizeRouteLineInfo(in.LineInfo); err != nil {
		commerceError(w, 400, err)
		return
	}
	var route Route
	var impact relayImpact
	err = a.Store.Update(func(s *State) error {
		now := time.Now().UnixMilli()
		if id := r.PathValue("id"); id != "" {
			old, edited, err := relayPrepareRouteEdit(s, in, id, lineInfoSent)
			if err != nil {
				return err
			}
			route = edited
			// Existing rules follow the edit online: in place, through a
			// topology migration, or as a confirmed policy change.
			impact, err = a.relayApplyRouteEdit(s, old, route, in.options(now))
			if err != nil {
				return err
			}
			if err := relayConfirmImpact(impact, in.ConfirmImpact, in.PreviewFingerprint); err != nil {
				return err
			}
			audits := []struct {
				changed bool
				action  string
			}{
				{old.Enabled != route.Enabled, "relay_route.enabled"},
				{old.AllowAnyFrontSource != route.AllowAnyFrontSource, "relay_route.front_sources"},
				{old.AllowAnyHopSource != route.AllowAnyHopSource, "relay_route.hop_sources"},
				{routeLevel(old.Level) != routeLevel(route.Level), "relay_route.level"},
				{old.RequireFront != route.RequireFront, "relay_route.require_front"},
				{old.TrafficMode != route.TrafficMode || old.TrafficMultiplierPermille != route.TrafficMultiplierPermille, "relay_route.billing"},
				{impact.BillingRuleCount > 0, "relay_route.billing_existing"},
				{old.EntryAddress != route.EntryAddress || !slices.Equal(old.EntryAddresses, route.EntryAddresses) || old.EntryAuto != route.EntryAuto, "relay_route.entry_addresses"},
				{impact.MigratingRuleCount > 0 || impact.InPlaceRuleCount > 0 || !reflect.DeepEqual(relayTopologyComparable(old), relayTopologyComparable(route)), "relay_route.topology"},
			}
			for _, audit := range audits {
				if audit.changed {
					if err := commerceAudit(s, admin.ID, audit.action, route.ID); err != nil {
						return err
					}
				}
			}
		} else {
			route = in.Route
			if in.AllowAnyFrontSource != nil {
				route.AllowAnyFrontSource = *in.AllowAnyFrontSource
			}
			if in.AllowAnyHopSource != nil {
				route.AllowAnyHopSource = *in.AllowAnyHopSource
			}
			if route.Level < 0 || route.Level > 3 {
				return errors.New("线路等级须为 L1、L2 或 L3")
			}
			route.Level = routeLevel(route.Level)
			if err := normalizeRelayRoute(s, &route); err != nil {
				return err
			}
			if err := relayValidateRoute(s, route); err != nil {
				return err
			}
			route.ID = commerceID()
			route.Version = 1
			route.Order = 1
			for _, existing := range ListDocs[Route](s, "routes") {
				route.Order = max(route.Order, existing.Order+1)
			}
			if route.AllowAnyFrontSource {
				if err := commerceAudit(s, admin.ID, "relay_route.front_sources", route.ID); err != nil {
					return err
				}
			}
			if route.AllowAnyHopSource {
				if err := commerceAudit(s, admin.ID, "relay_route.hop_sources", route.ID); err != nil {
					return err
				}
			}
		}
		route.Online = false
		route.LegacyEntryBillingRuleCount = 0
		return SaveDoc(s, "routes", route.ID, route)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, route)
}
func (a *App) relayDeleteRoute(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	err := a.Store.Update(func(s *State) error {
		associations := []string{}
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if rule.RouteID == r.PathValue("id") {
				associations = append(associations, relayRuleAssociation(s, rule))
			}
		}
		if len(associations) > 0 {
			return errors.New("线路仍被用户规则引用，请前往用户中转处理，等待相关节点安全停止并释放资源：" + strings.Join(associations, "；"))
		}
		DeleteDoc(s, "routes", r.PathValue("id"))
		return nil
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, map[string]bool{"ok": true})
}

func (a *App) relayMoveRoute(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		Direction string `json:"direction"`
	}
	if err := Decode(r, &in); err != nil || in.Direction != "up" && in.Direction != "down" {
		commerceError(w, 400, errors.New("direction 只能为 up 或 down"))
		return
	}
	var moved Route
	err := a.Store.Update(func(s *State) error {
		routes := orderedRoutes(s)
		index := -1
		for i := range routes {
			if routes[i].ID == r.PathValue("id") {
				index = i
				break
			}
		}
		if index < 0 {
			return errors.New("线路不存在")
		}
		target := index - 1
		if in.Direction == "down" {
			target = index + 1
		}
		if target < 0 || target >= len(routes) {
			return errors.New("线路已在该方向尽头")
		}
		routes[index], routes[target] = routes[target], routes[index]
		for i := range routes {
			routes[i].Order = i + 1
			if err := SaveDoc(s, "routes", routes[i].ID, routes[i]); err != nil {
				return err
			}
		}
		moved = routes[target]
		return nil
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, moved)
}

func (a *App) relayReorderRoutes(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		IDs []string `json:"ids"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, errors.New("请提供有效的排序 ID 列表"))
		return
	}
	var finalIDs []string
	err := a.Store.Update(func(s *State) error {
		ordered, ids, err := applyCustomOrder(
			orderedRoutes(s),
			in.IDs,
			func(route Route) string { return route.ID },
			func(route *Route, order int) { route.Order = order },
			"排序列表包含无效或已删除的线路",
		)
		if err != nil {
			return err
		}
		for _, route := range ordered {
			if err := SaveDoc(s, "routes", route.ID, route); err != nil {
				return err
			}
		}
		finalIDs = ids
		return nil
	})
	if err != nil {
		var inputErr orderInputError
		if errors.As(err, &inputErr) {
			commerceError(w, 400, err)
			return
		}
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true, "ids": finalIDs})
}

func (a *App) relayPurgeRouteRules(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		Confirm         bool `json:"confirm"`
		CloseAdmissions bool `json:"closeAdmissions"`
	}
	if err = Decode(r, &in); err != nil || !in.Confirm {
		commerceError(w, 400, errors.New("请明确确认撤销该线路的全部用户配置"))
		return
	}
	count, keepLast := 0, false
	err = a.Store.Update(func(s *State) error {
		route, ok := LoadDoc[Route](s, "routes", r.PathValue("id"))
		if !ok {
			return errors.New("线路不存在")
		}
		if in.CloseAdmissions {
			route.AdmissionsClosed = true
			if err := SaveDoc(s, "routes", route.ID, route); err != nil {
				return err
			}
		}
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if rule.RouteID == r.PathValue("id") && relayRecoveryRequired(s, rule) {
				return errors.New("线路包含处于恢复核对的配置，禁止批量撤销")
			}
		}
		for key := range s.Docs["user_rules"] {
			rule, ok := LoadDoc[UserRule](s, "user_rules", key)
			if !ok || rule.RouteID != r.PathValue("id") {
				continue
			}
			keepLast = keepLast || relayRuleUsesV2(s, rule)
			if rule.State != "revoking" {
				relayRevoke(&rule, time.Now().UnixMilli(), true)
			}
			rule.SealedConfig = ""
			if err := SaveDoc(s, "user_rules", key, rule); err != nil {
				return err
			}
			count++
		}
		return commerceAudit(s, admin.ID, "route.purge_rules", r.PathValue("id"))
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	message := "已记录撤销请求；请等待节点确认停止后释放资源"
	if keepLast {
		message = "已记录全部配置的停止请求；各节点确认停止后释放端口，离线节点需先恢复连接"
	}
	WriteJSON(w, 202, map[string]any{"ok": true, "count": count, "state": "revoking", "stopStatus": "pending", "message": message})
}
func (a *App) relayUserRules(w http.ResponseWriter, r *http.Request) {
	admin := strings.Contains(r.URL.Path, "/admin/")
	u, err := a.User(r)
	if admin {
		u, err = a.Admin(r)
	}
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	out := []RelayRuleView{}
	var userRate, userTrafficUsed, userTrafficTotal int64
	err = a.Store.View(func(s *State) error {
		if s.Users[u.ID] != nil {
			userRate = s.Users[u.ID].RateMbps
			userTrafficUsed = s.Users[u.ID].TrafficUsed
			userTrafficTotal = s.Users[u.ID].TrafficTotal
		}
		idx := newRelayRuleIndex(s)
		now := time.Now().UnixMilli()
		for _, rule := range idx.rules {
			if rule.UserID == u.ID || admin {
				view := relayRuleViewWithIndex(s, rule, admin, now, idx)
				if admin {
					q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
					if q != "" {
						haystack := view.UserEmail + " " + rule.UserID + " " + rule.ID + " " + rule.RouteName + " " + rule.TargetHost
						for _, seg := range relayRuleAllSegments(view.UserRule) {
							haystack += " " + seg.AgentID + " " + seg.AgentName
						}
						if !strings.Contains(strings.ToLower(haystack), q) {
							continue
						}
					}
					if state := r.URL.Query().Get("state"); state != "" && view.State != state {
						continue
					}
					if routeID := r.URL.Query().Get("routeId"); routeID != "" && rule.RouteID != routeID {
						continue
					}
					if agentID := r.URL.Query().Get("agentId"); agentID != "" {
						hasAgent := false
						for _, seg := range relayRuleAllSegments(rule) {
							if seg.AgentID == agentID {
								hasAgent = true
								break
							}
						}
						if !hasAgent {
							continue
						}
					}
				}
				out = append(out, view)
			}
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	WriteJSON(w, 200, map[string]any{
		"rules":            out,
		"userRateMbps":     userRate,
		"userTrafficUsed":  userTrafficUsed,
		"userTrafficTotal": userTrafficTotal,
		"rateScope":        "per_rule_per_direction",
	})
}

func (a *App) relayAdminRule(w http.ResponseWriter, r *http.Request) {
	if _, err := a.Admin(r); err != nil {
		commerceError(w, 403, err)
		return
	}
	var out RelayRuleView
	found := false
	err := a.Store.View(func(s *State) error {
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if rule.ID == r.PathValue("id") {
				out, found = relayRuleView(s, rule, true, time.Now().UnixMilli()), true
				break
			}
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
	} else if !found {
		commerceError(w, 404, errors.New("规则不存在或已撤销归档"))
	} else {
		WriteJSON(w, 200, out)
	}
}

func relayRequestRule(s *State, r *http.Request, actor *User, admin bool) (string, UserRule, bool) {
	if !admin {
		key := actor.ID + ":" + r.PathValue("route")
		rule, ok := LoadDoc[UserRule](s, "user_rules", key)
		return key, rule, ok
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		if rule.ID == r.PathValue("id") {
			return rule.UserID + ":" + rule.RouteID, rule, true
		}
	}
	return "", UserRule{}, false
}
func (a *App) relayCreateRule(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	var in struct {
		Config    json.RawMessage `json:"config"`
		RequestID string          `json:"requestId"`
		Front     *executor.SSH   `json:"front,omitempty"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	if err := commerceReqID(in.RequestID); err != nil {
		commerceError(w, 400, err)
		return
	}
	if in.Front != nil {
		if err := executor.ValidateSSH(*in.Front); err != nil {
			commerceError(w, 400, err)
			return
		}
		if _, ok := relayFrontProvisioners.Load(a); !ok {
			commerceError(w, 503, errors.New("前置执行服务未配置"))
			return
		}
	}
	info, err := executor.ParseClientConfig(in.Config)
	if err != nil {
		commerceError(w, 400, err)
		return
	}
	targetAddresses, err := resolveRelayTarget(r.Context(), info.TargetHost, info.TargetPort)
	if err != nil {
		commerceError(w, 400, err)
		return
	}
	normalizedHost := strings.ToLower(strings.TrimSuffix(info.TargetHost, "."))
	if ip := net.ParseIP(normalizedHost); ip != nil {
		normalizedHost = ip.String()
	}
	identityBytes, _ := json.Marshal([]any{normalizedHost, info.TargetPort, "tcp", info.Username, info.Password})
	targetHash := commerceHash(string(identityBytes))
	now := time.Now().UnixMilli()
	var out UserRule
	created := false
	err = a.Store.Update(func(s *State) error {
		user := s.Users[u.ID]
		if old, ok := LoadDoc[UserRule](s, "user_rules", u.ID+":"+r.PathValue("route")); ok && old.RequestID == in.RequestID && old.TargetHash == targetHash {
			out = old
			return nil
		}
		if boolSetting(s, "maintenance") {
			return errors.New("站点维护期间暂停新线路配置")
		}
		if !boolSetting(s, "paidCreate") {
			return errors.New("捐赠权益线路新建暂时关闭")
		}
		if !relayEntitled(user, now) {
			return errors.New("权益无效、流量耗尽或账号已暂停")
		}
		route, ok := LoadDoc[Route](s, "routes", r.PathValue("route"))
		if !ok || !route.Enabled {
			return errors.New("线路不可用")
		}
		for _, id := range relayRouteAgents(route) {
			agent, found := LoadDoc[RelayAgent](s, "relay_agents", id)
			if !found || relayAgentRecoveryRequired(s, agent) {
				return errors.New("此线路的节点需要重新关联，暂不能新增配置")
			}
		}
		if route.AdmissionsClosed {
			return errors.New("此线路暂不接纳新配置；已有配置不受此开关影响")
		}
		if !userCanUseRoute(user, route) {
			return errors.New("当前权益等级不足，无法配置此线路")
		}
		if err := normalizeRelayRoute(s, &route); err != nil {
			return err
		}
		if err := relayValidateRoute(s, route); err != nil {
			return err
		}
		required, online := relayEffective(s, route)
		if required && in.Front == nil {
			return errors.New("此线路要求自备前置机，请填写SSH信息并完成主机信任检查")
		}
		if !online {
			return errors.New("线路有离线Agent，请稍后再试")
		}
		if !relayRouteSocksGuardReady(s, route) {
			return errors.New("线路含旧版节点，尚未确认默认 SOCKS 屏蔽；请联系管理员升级相关 Agent 后再配置")
		}
		for _, agent := range ListDocs[RelayAgent](s, "relay_agents") {
			for _, targetAddress := range targetAddresses {
				host, _, _ := net.SplitHostPort(targetAddress)
				if relayNodeHasAddress(agent, host) {
					return errors.New("目标节点不得指向本站托管中转Agent，避免回环与控制网访问")
				}
			}
		}
		key := u.ID + ":" + route.ID
		if old, ok := LoadDoc[UserRule](s, "user_rules", key); ok {
			if old.RequestID == in.RequestID && old.TargetHash == targetHash {
				out = old
				return nil
			}
			return errors.New("此线路已配置或仍在撤销，请先删除原规则")
		}
		target, found := LoadDoc[UserTarget](s, "user_targets", u.ID)
		if found && (target.ResetUntil > now || target.ResetUntil > 0 && relayUserV2Pending(s, u.ID, now)) {
			return errors.New("旧目标规则仍在等待安全停止确认，暂时不能更换目标")
		}
		if found && target.ResetUntil == 0 && target.Hash != targetHash {
			return errors.New("所有线路必须使用同一个MSBOOST目标及认证，请先更换统一目标")
		}
		if in.Front != nil {
			for _, agentID := range relayRouteAgents(route) {
				agent, _ := LoadDoc[RelayAgent](s, "relay_agents", agentID)
				if relayNodeHasAddress(agent, in.Front.Host) {
					return errors.New("客户前置机不能使用本站链路节点地址")
				}
			}
			if _, err := relayFrontForward(s, route, route.EntryAddress, in.Front.Host); err != nil {
				return err
			}
		}
		frontHost := ""
		if in.Front != nil {
			frontHost = in.Front.Host
		}
		built, err := a.relayBuildRule(s, user, route, relayRuleSpec{TargetHash: targetHash, TargetHost: info.TargetHost, TargetPort: info.TargetPort, TargetAddresses: targetAddresses, RequestID: in.RequestID, Config: in.Config, FrontHost: frontHost, UDPEligible: relayUDPEligible(s, route, info)}, now)
		if err != nil {
			return err
		}
		out, created = built, true
		if err := SaveDoc(s, "user_targets", u.ID, UserTarget{Hash: targetHash, Host: info.TargetHost, Port: info.TargetPort}); err != nil {
			return err
		}
		return SaveDoc(s, "user_rules", key, out)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	if created && in.Front != nil {
		a.startRelayFront(out, *in.Front, append([]byte(nil), in.Config...))
	}
	WriteJSON(w, 202, relayPublicRule(out))
}

// relayRuleSpec is what a new rule is built from.
type relayRuleSpec struct {
	Batch                  *relayBuildBatch
	TargetHash, TargetHost string
	TargetPort             int
	// TargetAddresses are the resolved, validated addresses the exit dials.
	TargetAddresses []string
	RequestID       string
	// Config is the member's client configuration, pointed at the entry.
	Config []byte
	// FrontHost is a customer front deployed after creation, if any.
	FrontHost   string
	UDPEligible bool
}

// relayBuildRule builds a new rule on a normalized, validated route: a
// segment per node with reserved ports, TLS identities and the member's
// sealed configuration. The caller saves it.
func (a *App) relayBuildRule(s *State, user *User, route Route, spec relayRuleSpec, now int64) (UserRule, error) {
	out := UserRule{ID: commerceID(), UserID: user.ID, RouteID: route.ID, RouteName: route.Name, TargetHash: spec.TargetHash, TargetHost: spec.TargetHost, TargetPort: spec.TargetPort, Version: 1, State: "pending", EntryAddress: route.EntryAddress, CreatedAt: now, RequestID: spec.RequestID, TrafficEntitlementVersion: entitlementVersion(s, user.ID)}
	out.EntitlementVersion = entitlementVersion(s, user.ID)
	out.TrafficMode, out.TrafficMultiplierPermille = route.TrafficMode, route.TrafficMultiplierPermille
	if spec.FrontHost != "" {
		out.State, out.FrontHost = "awaiting_front", spec.FrontHost
	}
	if relayVerifySettings(s).Donation != "off" {
		// Checked as soon as every segment is running.
		out.Verify = &RuleVerify{State: "pending"}
	}
	if spec.UDPEligible {
		out.UDP = "pending"
	}
	stages := relayRouteStages(route)
	// The new rule is one more identity on each of its nodes, whose
	// catalogue never drops a record to make room.
	planned := map[string]int{}
	for _, stage := range stages {
		for _, id := range stage.AgentIDs {
			planned[id] = 1
		}
	}
	resources := spec.Batch
	if resources == nil {
		resources = newRelayBuildBatch()
	}
	if err := relayCheckCatalogUsage(s, planned, resources.usage); err != nil {
		return UserRule{}, err
	}
	portMap := map[string]int{}
	for _, stage := range stages {
		for _, id := range stage.AgentIDs {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", id)
			port, err := resources.reserve(s, agent, portMap)
			if err != nil {
				return UserRule{}, err
			}
			portMap[id] = port
		}
	}
	rate := relayRate(user, route)
	for i, stage := range stages {
		for _, id := range stage.AgentIDs {
			targets := []string{}
			strategy := "round"
			if i == len(stages)-1 {
				targets = append(targets, spec.TargetAddresses...)
			} else {
				strategy = stages[i+1].Strategy
				for _, nextID := range stages[i+1].AgentIDs {
					next, _ := LoadDoc[RelayAgent](s, "relay_agents", nextID)
					address, err := relayConnectionAddress(next, route.AddressPreference, stages[i+1].ConnectIP)
					if err != nil {
						return UserRule{}, err
					}
					targets = append(targets, net.JoinHostPort(address, strconv.Itoa(portMap[nextID])))
				}
			}
			sources := []string{}
			if i > 0 {
				sources = relayStageAllowedSources(s, stages, i, route.AllowAnyHopSource)
			} else if spec.FrontHost != "" {
				sources = relayFrontAllowedSources(spec.FrontHost, route.AllowAnyFrontSource)
			}
			// Every path to the target crosses the exit layer, so a rule is
			// billed there once, whichever hop admits the client. The point
			// is fixed for the rule's life: see relayRuleBilledAtExit.
			out.Segments = append(out.Segments, RelaySegment{AgentID: id, Runtime: relayruntime.Rule{ID: out.ID, Version: out.Version, ListenPort: portMap[id], Targets: targets, AllowedSources: sources, Strategy: strategy, Protocol: stage.Protocol, RateMbps: rate, Billing: i == len(stages)-1, EntitlementVersion: out.EntitlementVersion}, AckState: "pending"})
		}
	}
	if err := a.configureRelayTLS(&out, stages, user.ExpiresAt); err != nil {
		return UserRule{}, err
	}
	out.EntryPort = portMap[route.EntryAgentID]
	raw, err := executor.RewriteClientConfig(spec.Config, out.EntryAddress, out.EntryPort)
	if err != nil {
		return UserRule{}, err
	}
	out.SealedConfig, err = a.Seal(raw)
	clear(raw)
	if err != nil {
		return UserRule{}, err
	}
	if spec.FrontHost != "" {
		out.SealedConfig = ""
	}
	resources.accept(portMap)
	return out, nil
}
func (a *App) relayEditRule(w http.ResponseWriter, r *http.Request) {
	admin := strings.Contains(r.URL.Path, "/admin/")
	u, err := a.User(r)
	if admin {
		u, err = a.Admin(r)
	}
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	var in struct {
		Paused *bool `json:"paused"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	if in.Paused == nil {
		commerceError(w, 400, errors.New("请明确指定暂停或恢复"))
		return
	}
	var out RelayRuleView
	err = a.Store.Update(func(s *State) error {
		key, rule, ok := relayRequestRule(s, r, u, admin)
		if ok && relayRecoveryRequired(s, rule) {
			return errors.New("线路处于恢复核对，禁止变更运行意图")
		}
		if !ok || rule.State == "revoking" || rule.State == "awaiting_front" {
			return errors.New("规则不存在或已在撤销")
		}
		if !*in.Paused && rule.Verify != nil && rule.Verify.State == "paused" {
			if !admin {
				return errors.New("线路因目标校验未通过已暂停：请修好节点后点「重新校验」，通过后自动恢复")
			}
			// An administrator's resume starts a new grace period.
			rule.Verify.State, rule.Verify.PausedAt = "failed", 0
			rule.Verify.FailedSince, rule.Verify.NextAt = time.Now().UnixMilli(), time.Now().UnixMilli()
		}
		if *in.Paused {
			rule.State = "paused"
		} else {
			if !relayEntitled(s.Users[rule.UserID], time.Now().UnixMilli()) {
				return errors.New("权益不可用")
			}
			route, exists := LoadDoc[Route](s, "routes", rule.RouteID)
			if !exists || !route.Enabled {
				return errors.New("线路已停用或不存在，不能恢复")
			}
			if !userCanUseRoute(s.Users[rule.UserID], route) {
				return errors.New("当前权益等级不足，不能恢复此线路")
			}
			if len(rule.Segments) == 0 {
				return errors.New("这是备份恢复保留的下载配置，请删除后重新配置线路以绑定新的Agent")
			}
			// Repeated resume of an already running/syncing rule is idempotent.
			if rule.State != "active" && rule.State != "pending" {
				rule.State = "pending"
				rule.Version++
				relayRuleEachLiveSegment(&rule, time.Now().UnixMilli(), func(seg *RelaySegment) {
					seg.Runtime.Version = rule.Version
					seg.AckState, seg.AckAt = "pending", 0
				})
			}
		}
		relayRefreshPolicy(s, &rule)
		out = relayRuleView(s, rule, admin, time.Now().UnixMilli())
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
		action := "relay_rule.resume"
		if *in.Paused {
			action = "relay_rule.pause"
		}
		return commerceAudit(s, u.ID, action, rule.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	WriteJSON(w, 200, out)
}
func (a *App) relayDeleteRule(w http.ResponseWriter, r *http.Request) {
	admin := strings.Contains(r.URL.Path, "/admin/")
	u, err := a.User(r)
	if admin {
		u, err = a.Admin(r)
	}
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	keepLast := false
	err = a.Store.Update(func(s *State) error {
		key, rule, ok := relayRequestRule(s, r, u, admin)
		if ok && relayRecoveryRequired(s, rule) {
			return errors.New("线路处于恢复核对，禁止删除资源")
		}
		if !ok {
			return nil
		}
		keepLast = relayRuleUsesV2(s, rule)
		if rule.State != "revoking" {
			relayRevoke(&rule, time.Now().UnixMilli(), true)
		}
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
		return commerceAudit(s, u.ID, "relay_rule.delete", rule.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	if keepLast {
		WriteJSON(w, 202, map[string]any{"state": "revoking", "stopStatus": "pending", "message": "撤销命令待节点确认；确认前继续保留端口和旧目标"})
	} else {
		WriteJSON(w, 202, map[string]any{"state": "revoking", "stopStatus": "pending", "message": "配置需要核查停止状态，不能按等待秒数释放端口；请联系管理员检查节点"})
	}
}
func (a *App) relayDownload(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	var raw []byte
	err = a.Store.View(func(s *State) error {
		user := s.Users[u.ID]
		if user == nil || user.ExpiresAt <= time.Now().UnixMilli() {
			return errors.New("权益已到期，服务器配置已失效")
		}
		rule, ok := LoadDoc[UserRule](s, "user_rules", u.ID+":"+r.PathValue("route"))
		if !ok || rule.SealedConfig == "" || rule.State == "revoking" {
			return errors.New("配置不存在或已撤销")
		}
		route, routeOK := LoadDoc[Route](s, "routes", rule.RouteID)
		if !routeOK || !userCanUseRoute(user, route) {
			return errors.New("当前权益等级不足，配置已失效")
		}
		// With enforcement a new rule is handed out only once its target has
		// been verified as an MSBOOST node.
		if check := rule.Verify; check != nil && check.PassedAt == 0 && (check.State == "pending" || check.State == "failed") && relayVerifySettings(s).Donation == "enforce" {
			return errors.New("线路正在校验目标节点，通过后才能下载配置；通常一两分钟内完成")
		}
		var err error
		raw, err = a.Open(rule.SealedConfig)
		return err
	})
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=msboost-relay.json; filename*=UTF-8''MSBOOST%E4%B8%AD%E8%BD%AC%E9%85%8D%E7%BD%AE.json")
	w.Header().Set("Cache-Control", "no-store, private")
	w.Write(raw)
}

func (a *App) relayDiagnose(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	if !a.allow("relay-diagnose:"+u.ID, 20, time.Minute) {
		commerceError(w, 429, errors.New("诊断过于频繁，请稍后重试"))
		return
	}
	var rule UserRule
	runtimeReady, agentCapable, foundExit := false, false, false
	exitAgentID, exitDeployID := "", ""
	exitIndex, exitCount := 0, 1
	if raw := r.URL.Query().Get("exit"); raw != "" {
		value, e := strconv.Atoi(raw)
		if e != nil || value < 0 || value > 7 {
			commerceError(w, 400, errors.New("出口编号无效"))
			return
		}
		exitIndex = value
	}
	now := time.Now().UnixMilli()
	err = a.Store.View(func(s *State) error {
		var ok bool
		rule, ok = LoadDoc[UserRule](s, "user_rules", u.ID+":"+r.PathValue("route"))
		if !ok || rule.UserID != u.ID || rule.RouteID != r.PathValue("route") || rule.State != "active" || rule.EntryAddress == "" || rule.EntryPort < 1 || rule.EntryPort > 65535 {
			return errors.New("没有可诊断的在线中转配置")
		}
		route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
		if !ok || !route.Enabled || !relayEntitled(s.Users[u.ID], time.Now().UnixMilli()) || !userCanUseRoute(s.Users[u.ID], route) {
			return errors.New("当前中转配置不可用")
		}
		view := relayRuleView(s, rule, false, now)
		runtimeReady = view.SyncState == "active" && view.TotalSegments > 0 && view.ReadySegments == view.TotalSegments
		exitIDs := route.Exit.AgentIDs
		if route.Type == "port_forward" || len(exitIDs) == 0 {
			exitIDs = []string{route.EntryAgentID}
		}
		exitCount = len(exitIDs)
		if exitIndex >= exitCount {
			return errors.New("出口编号不属于此线路")
		}
		exitAgentID = exitIDs[exitIndex]
		// segments: active-only (diagnosis probes the exit that carries traffic now)
		for _, segment := range rule.Segments {
			if segment.AgentID == exitAgentID {
				rule.Segments = []RelaySegment{segment}
				exitDeployID = segment.effectiveRuleID(rule.ID)
				foundExit = true
				break
			}
		}
		if foundExit {
			agent, ok := LoadDoc[RelayAgent](s, "relay_agents", exitAgentID)
			agentCapable = ok && relayTargetProbeCapable(agent, now)
		}
		return nil
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	path := fmt.Sprintf("出口节点(%s)->客户 MSBOOST", rule.RouteName)
	if exitCount > 1 {
		path = fmt.Sprintf("出口 %d/%d（%s）→ 客户 MSBOOST", exitIndex+1, exitCount, rule.RouteName)
	}
	failure := func(message string) {
		WriteJSON(w, 200, map[string]any{"routeName": rule.RouteName, "path": path, "status": "failed", "latencyMs": nil, "scope": "exit_target_tcp", "exitIndex": exitIndex, "exitCount": exitCount, "checkedAt": time.Now().UnixMilli(), "error": message})
	}
	if !runtimeReady || !foundExit || exitDeployID == "" {
		failure("线路节点尚未全部确认在线，无法诊断出口到客户 MSBOOST")
		return
	}
	if !agentCapable {
		failure("出口节点管理连接离线或 Agent 尚未升级，无法从节点发起诊断")
		return
	}
	target, targetErr := relayDiagnosticTarget(rule)
	if targetErr != nil {
		failure("缺少已验证的客户 MSBOOST 探测地址")
		return
	}
	job, err := a.relayDiagnostics.begin(u.ID, exitDeployID, exitAgentID, target)
	if err != nil {
		failure(err.Error())
		return
	}
	defer a.relayDiagnostics.end(job.id)
	timer := time.NewTimer(time.Until(job.expires))
	defer timer.Stop()
	var report relayruntime.TargetProbeResult
	select {
	case report = <-job.result:
	case <-timer.C:
		failure("出口节点未在时限内返回诊断结果，请确认 Agent 管理连接后重试")
		return
	case <-r.Context().Done():
		return
	}
	if report.Status != "success" {
		if report.Status == "unavailable" {
			failure("出口节点未确认该中转规则正在运行，请稍后重试")
		} else {
			failure("出口节点无法连接客户 MSBOOST，请检查目标服务和网络")
		}
		return
	}
	valid := false
	_ = a.Store.View(func(s *State) error {
		current, ok := LoadDoc[UserRule](s, "user_rules", u.ID+":"+rule.RouteID)
		route, routeOK := LoadDoc[Route](s, "routes", rule.RouteID)
		// segments: active-only (re-checks the exit chosen from the running topology)
		segments := current.Segments
		current.Segments = nil
		for _, segment := range segments {
			if segment.AgentID == exitAgentID {
				current.Segments = []RelaySegment{segment}
				break
			}
		}
		currentTarget, targetErr := relayDiagnosticTarget(current)
		valid = ok && routeOK && route.Enabled && current.ID == rule.ID && current.State == "active" && currentTarget == target && targetErr == nil && relayEntitled(s.Users[u.ID], time.Now().UnixMilli()) && userCanUseRoute(s.Users[u.ID], route)
		return nil
	})
	if !valid {
		failure("诊断期间线路配置发生变化，请重新诊断")
		return
	}
	WriteJSON(w, 200, map[string]any{"routeName": rule.RouteName, "path": path, "status": "success", "latencyMs": report.LatencyMS, "scope": "exit_target_tcp", "latencyScope": "exit_target_connect", "exitIndex": exitIndex, "exitCount": exitCount, "checkedAt": time.Now().UnixMilli(), "message": "由所选出口连接客户 MSBOOST 的 TCP 端口并计时；不包含其他出口、入口及中间节点，也不代表游戏实际延迟。", "error": ""})
}

// relayDiagnosticTarget returns only an immutable, provision-time resolved
// public target from the terminal forwarding segment. Request data can never
// select or override this address.
func relayDiagnosticTarget(rule UserRule) (string, error) {
	if len(rule.Segments) == 0 || rule.TargetPort < 1 || rule.TargetPort > 65535 {
		return "", errors.New("missing terminal segment")
	}
	if targets := relayVerifyTargets(rule); len(targets) > 0 {
		return targets[0], nil
	}
	return "", errors.New("missing validated public target")
}

// Explicit entry IPs exclude unrelated addresses on the same machine.
// An automatic entry or a domain can use the node's registered addresses.
func relayFrontUsesNodeAddresses(route Route) bool {
	if route.EntryAuto || len(route.EntryAddresses) == 0 {
		return true
	}
	for _, address := range route.EntryAddresses {
		if net.ParseIP(address) == nil {
			return true
		}
	}
	return false
}

// relayFrontForward is the address a customer front forwards to: an address
// of the route's entry in the front's own address family. The entry admits
// only the front's registered address, and its guard accepts a connection
// before it checks the source, so a front reaching the entry over the other
// family (an IPv4 front sent to a dual-stack name that resolved to IPv6)
// would be cut off silently after connecting. The rule's entry address is
// used when it already fits, then the route's configured entry addresses,
// then the entry Agent's registered ones.
func relayFrontForward(s *State, route Route, entryAddress, frontHost string) (string, error) {
	front := net.ParseIP(frontHost)
	if front == nil {
		return "", errors.New("前置机地址无效")
	}
	candidates := append([]string{entryAddress}, route.EntryAddresses...)
	if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", route.EntryAgentID); ok && relayFrontUsesNodeAddresses(route) {
		candidates = append(candidates, relayNodeAddresses(agent)...)
	}
	for _, address := range candidates {
		ip := net.ParseIP(address)
		if ip != nil && (ip.To4() != nil) == (front.To4() != nil) && executor.PublicIP(ip.String()) == nil {
			return ip.String(), nil
		}
	}
	if front.To4() != nil {
		return "", errors.New("此线路入口没有 IPv4 地址，不能使用 IPv4 前置机")
	}
	return "", errors.New("此线路入口没有 IPv6 地址，不能使用 IPv6 前置机")
}

// relayVerifyTargets lists, sorted, every immutable provision-time resolved
// public target of the terminal forwarding segment. A name resolves to up to
// eight of them and the relay forwards to each in turn, so a direct check
// picks one at random (relayVerifyTarget) instead of always the first.
func relayVerifyTargets(rule UserRule) []string {
	if len(rule.Segments) == 0 || rule.TargetPort < 1 || rule.TargetPort > 65535 {
		return nil
	}
	var out []string
	for _, address := range rule.Segments[len(rule.Segments)-1].Runtime.Targets {
		host, rawPort, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) == nil || executor.PublicIP(host) != nil {
			continue
		}
		port, err := strconv.Atoi(rawPort)
		if err == nil && port == rule.TargetPort {
			out = append(out, net.JoinHostPort(net.ParseIP(host).String(), rawPort))
		}
	}
	sort.Strings(out)
	return out
}

// relayVerifyTarget is one of the rule's targets chosen at random, "" when it
// has none.
func relayVerifyTarget(rule UserRule) string {
	targets := relayVerifyTargets(rule)
	if len(targets) == 0 {
		return ""
	}
	n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(len(targets))))
	if err != nil {
		return targets[0]
	}
	return targets[n.Int64()]
}

func (a *App) relayResetTarget(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	var in struct {
		Confirm bool `json:"confirm"`
	}
	if err := Decode(r, &in); err != nil || !in.Confirm {
		commerceError(w, 400, errors.New("请明确确认撤销所有线路的旧目标"))
		return
	}
	until := time.Now().UnixMilli() + relayLeaseMS
	keepLast := false
	err = a.Store.Update(func(s *State) error {
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if rule.UserID == u.ID && relayRecoveryRequired(s, rule) {
				return errors.New("旧目标处于恢复核对，禁止更换统一目标")
			}
		}
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if rule.UserID == u.ID {
				keepLast = keepLast || relayRuleUsesV2(s, rule)
				relayRevoke(&rule, time.Now().UnixMilli(), true)
				if rule.DeleteAfter > until {
					until = rule.DeleteAfter
				}
				if err := SaveDoc(s, "user_rules", u.ID+":"+rule.RouteID, rule); err != nil {
					return err
				}
			}
		}
		target, _ := LoadDoc[UserTarget](s, "user_targets", u.ID)
		target.ResetUntil = until
		return SaveDoc(s, "user_targets", u.ID, target)
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	if keepLast {
		WriteJSON(w, 202, map[string]any{"state": "revoking", "stopStatus": "pending", "message": "全部节点确认撤销前保留旧目标，无法按等待秒数保证完成"})
	} else {
		WriteJSON(w, 202, map[string]any{"state": "revoking", "stopStatus": "pending", "message": "旧目标保留至全部配置确认停止；历史或未知记录须由管理员核查"})
	}
}
func (a *App) relayTraffic(w http.ResponseWriter, r *http.Request) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	months := map[string]int64{}
	err = a.Store.View(func(s *State) error {
		if !boolSetting(s, "monitor") && u.Role != "admin" {
			return errors.New("用户流量监控暂时关闭")
		}
		for key, raw := range s.Docs["traffic_months"] {
			if strings.HasPrefix(key, u.ID+":") {
				var n int64
				if err := json.Unmarshal(raw, &n); err != nil {
					return err
				}
				months[strings.TrimPrefix(key, u.ID+":")] = n
			}
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"trafficUsed": u.TrafficUsed, "trafficTotal": u.TrafficTotal, "months": months, "accounting": "入口节点按每条隧道的上传/下载方向和倍率计费；十进制GB；多跳只计一次"})
}
func (a *App) StartRelay(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				_ = a.Store.Update(func(s *State) error { return relayCleanup(s, now.UnixMilli()) })
				a.relayCheckMigrationExits(ctx)
			}
		}
	}()
	go a.relayVerifyLoop(ctx)
	a.startRelayProbe(ctx)
}
func relayCleanup(s *State, now int64) error {
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		key := rule.UserID + ":" + rule.RouteID
		if relayRecoveryRequired(s, rule) {
			continue
		}
		u := s.Users[rule.UserID]
		relayRefreshPolicy(s, &rule)
		if err := relayAdvanceMigration(s, &rule, now); err != nil {
			return err
		}
		relayExpireFrontOp(&rule, now)
		if u == nil || u.ExpiresAt <= now {
			if rule.State != "revoking" {
				relayRevoke(&rule, now, true)
			}
		}
		if rule.State == "awaiting_front" && rule.CreatedAt+5*60*1000 <= now {
			rule.FrontStatus = "not_deployed"
			if rule.FrontTaskID != "" {
				rule.FrontStatus = "check_customer_vps"
			}
			relayRevoke(&rule, now, true)
		}
		if rule.State != "revoking" && rule.State != "paused" && rule.State != "failed" && rule.State != "awaiting_front" {
			if u != nil && u.Status != "active" {
				rule.State = "suspended"
			} else if u != nil && u.TrafficUsed >= u.TrafficTotal {
				rule.State = "quota_exhausted"
			} else if rule.State == "suspended" || rule.State == "quota_exhausted" {
				rule.State = "pending"
			}
		}
		if rule.State == "revoking" && rule.DeleteAfter <= now && relayRuleRevoked(rule, now) {
			if err := archiveRevokedRule(s, rule); err != nil {
				return err
			}
			DeleteDoc(s, "user_rules", key)
			continue
		}
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
	}
	if err := relayAdvanceCrossMigrations(s, now); err != nil {
		return err
	}
	for id := range s.Docs["user_targets"] {
		target, _ := LoadDoc[UserTarget](s, "user_targets", id)
		if target.ResetUntil > 0 && target.ResetUntil <= now && !relayUserV2Pending(s, id, now) {
			DeleteDoc(s, "user_targets", id)
		}
	}
	if err := sweepAgentUpgradeTimeoutsLocked(s, now); err != nil {
		return err
	}
	return nil
}
