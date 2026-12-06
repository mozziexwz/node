package control

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// relayFillNonZero sets every exported field reachable from v to a non-zero
// value, so a projection test sees each field a future change may add.
func relayFillNonZero(v reflect.Value, depth int) {
	if depth > 6 {
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x-" + v.Type().Name())
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(7)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		relayFillNonZero(p.Elem(), depth+1)
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		relayFillNonZero(s.Index(0), depth+1)
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		relayFillNonZero(key, depth+1)
		relayFillNonZero(val, depth+1)
		m.SetMapIndex(key, val)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				relayFillNonZero(v.Field(i), depth+1)
			}
		}
	}
}

func relayFullRule() UserRule {
	var rule UserRule
	relayFillNonZero(reflect.ValueOf(&rule).Elem(), 0)
	return rule
}

func TestRelayPublicRuleIsWhitelist(t *testing.T) {
	raw, err := json.Marshal(relayPublicRule(relayFullRule()))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	var got []string
	for key := range fields {
		got = append(got, key)
	}
	slices.Sort(got)
	want := []string{
		"createdAt", "deleteAfter", "entitlementVersion", "frontOpNotice", "frontReprovisionNeeded", "frontStatus", "frontTaskId", "frontUdp",
		"hasFront", "id", "inputBytes", "outputBytes", "reconcileState", "requestId", "routeId",
		"routeName", "state", "targetHash", "targetHost", "targetPort", "tlsExpiresAt", "trafficBytes",
		"trafficEntitlementVersion", "trafficMode", "trafficMultiplierPermille", "udp", "userId",
		"verify", "version",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("member rule fields = %v\nwant %v", got, want)
	}
	// targetHash has no omitempty and has always been sent empty.
	if string(fields["targetHash"]) != `""` {
		t.Fatalf("member rule carries the target hash: %s", fields["targetHash"])
	}
	for _, secret := range []string{"deployId", "pendingSegments", "retiringSegments", "aclHolds", "entryAddress", "sealedConfig", "frontHost", "frontOp\"", "prevAllowedSources", "frontTargetHost", "migratedToRuleId", "migration\""} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("member rule leaks %q: %s", secret, raw)
		}
	}
}

func TestRelaySanitizedRuleCleansEverySegmentList(t *testing.T) {
	rule := relayFullRule()
	if rule.Migration == nil || len(rule.Migration.PendingSegments) == 0 || len(rule.RetiringSegments) == 0 || len(rule.Segments) == 0 {
		t.Fatal("fixture lacks a segment list")
	}
	before, _ := json.Marshal(rule)
	out := relaySanitizedRule(rule)
	if out.SealedConfig != "" {
		t.Fatal("sealed config kept")
	}
	for i, seg := range relayRuleAllSegments(out) {
		if seg.Runtime.Targets != nil || seg.Runtime.AllowedSources != nil || seg.Runtime.TLSCertificate != "" || seg.Runtime.TLSPrivateKey != "" || seg.Runtime.TargetTLS != nil || seg.SealedTLSKey != "" {
			t.Fatalf("segment %d keeps targets, sources or TLS material: %+v", i, seg)
		}
		if seg.AgentID == "" || seg.DeployID == "" || seg.LastCommandID == "" {
			t.Fatalf("segment %d lost its diagnostics", i)
		}
	}
	if after, _ := json.Marshal(rule); string(after) != string(before) {
		t.Fatal("sanitizing changed the stored rule")
	}
}

func TestRelayRuleSegmentSets(t *testing.T) {
	seg := func(agent, deploy string) RelaySegment { return RelaySegment{AgentID: agent, DeployID: deploy} }
	rule := UserRule{
		ID:        "rule-1",
		Segments:  []RelaySegment{seg("a", ""), seg("b", "")},
		Migration: &RuleMigration{PendingSegments: []RelaySegment{seg("c", "dep-c")}},
		RetiringSegments: []RetiringSegment{
			{RelaySegment: seg("d", ""), GraceUntil: 2000},
			{RelaySegment: RelaySegment{AgentID: "e", DeployID: "dep-e", LastCommandAction: "revoke"}},
		},
	}
	var all []string
	for _, s := range relayRuleAllSegments(rule) {
		all = append(all, s.AgentID)
	}
	if !slices.Equal(all, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("all segments = %v", all)
	}
	var live []string
	relayRuleEachLiveSegment(&rule, 1000, func(s *RelaySegment) {
		live = append(live, s.AgentID)
		s.AckState = "pending"
	})
	if !slices.Equal(live, []string{"a", "b", "c", "d"}) {
		t.Fatalf("live segments = %v", live)
	}
	if rule.Migration.PendingSegments[0].AckState != "pending" || rule.RetiringSegments[0].AckState != "pending" || rule.RetiringSegments[1].AckState != "" {
		t.Fatal("live visit did not change segments in place, or reached a segment already being revoked")
	}
	visited := 0
	relayRuleEachSegment(&rule, func(*RelaySegment) { visited++ })
	if visited != 5 {
		t.Fatalf("visited %d segments, want 5", visited)
	}
	for id, want := range map[string]bool{"rule-1": true, "dep-c": true, "dep-e": true, "dep-x": false} {
		if got := relayRuleOwnsV2ID(rule, id); got != want {
			t.Fatalf("owns %q = %v, want %v", id, got, want)
		}
	}
	if got := rule.Migration.PendingSegments[0].effectiveRuleID(rule.ID); got != "dep-c" {
		t.Fatalf("effective id = %q", got)
	}
	if got := rule.Segments[0].effectiveRuleID(rule.ID); got != "rule-1" {
		t.Fatalf("legacy effective id = %q", got)
	}
	// Without a topology change the sets are the running topology.
	plain := UserRule{ID: "r", Segments: []RelaySegment{seg("a", "")}}
	if got := relayRuleAllSegments(plain); len(got) != 1 || got[0].AgentID != "a" {
		t.Fatalf("plain rule segments = %+v", got)
	}
}

func TestRelaySegmentRevokedNeedsConfirmedRevoke(t *testing.T) {
	done := RelaySegment{ProtocolVersion: relayruntime.ProtocolV2, LastCommandAction: "revoke", StopConfirmed: true, ConfigGeneration: 3, AppliedGeneration: 3, AckState: "stopped"}
	if !relaySegmentRevoked(done) {
		t.Fatal("confirmed revoke not accepted")
	}
	for name, mutate := range map[string]func(*RelaySegment){
		"pause":       func(s *RelaySegment) { s.LastCommandAction = "pause" },
		"unconfirmed": func(s *RelaySegment) { s.StopConfirmed = false },
		"lagging":     func(s *RelaySegment) { s.AppliedGeneration = 2 },
		"unissued":    func(s *RelaySegment) { s.ConfigGeneration, s.AppliedGeneration = 0, 0 },
		"v1":          func(s *RelaySegment) { s.ProtocolVersion = 1 },
		"pending":     func(s *RelaySegment) { s.AckState = "pending" },
	} {
		seg := done
		mutate(&seg)
		if relaySegmentRevoked(seg) {
			t.Fatalf("%s counted as a confirmed revoke", name)
		}
	}
}

func TestRelayAgentCatalogUsageCountsCommandsAndSegments(t *testing.T) {
	s := &State{Docs: map[string]map[string]json.RawMessage{}}
	for _, key := range []string{"agent-a:rule-1", "agent-a:rule-old", "agent-ab:rule-9", "agent-b:rule-1"} {
		agent, rule, _ := strings.Cut(key, ":")
		if err := SaveDoc(s, "relay_v2_commands", key, RelayV2Command{AgentID: agent, RuleID: rule}); err != nil {
			t.Fatal(err)
		}
	}
	rule := UserRule{
		ID: "rule-1", UserID: "u", RouteID: "r",
		Segments:  []RelaySegment{{AgentID: "agent-a"}},
		Migration: &RuleMigration{PendingSegments: []RelaySegment{{AgentID: "agent-a", DeployID: "dep-1"}}},
	}
	if err := SaveDoc(s, "user_rules", "u:r", rule); err != nil {
		t.Fatal(err)
	}
	// rule-1 (command and segment), rule-old (tombstone), dep-1 (unissued).
	if got := relayAgentCatalogUsage(s, "agent-a"); got != 3 {
		t.Fatalf("agent-a usage = %d, want 3", got)
	}
	if err := relayCheckAgentCatalogs(s, map[string]int{"agent-a": relayAgentCatalogHardStop - 4}); err != nil {
		t.Fatalf("below the hard stop refused: %v", err)
	}
	if err := relayCheckAgentCatalogs(s, map[string]int{"agent-a": relayAgentCatalogHardStop - 3}); err == nil {
		t.Fatal("reaching the hard stop accepted")
	}
	if err := relayCheckAgentCatalogs(s, map[string]int{"agent-a": 0}); err != nil {
		t.Fatalf("no new identity refused: %v", err)
	}
}
