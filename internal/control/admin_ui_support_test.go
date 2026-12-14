package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

func TestAdminPendingAndRetiringNames(t *testing.T) {
	s := &State{Docs: map[string]map[string]json.RawMessage{}}
	if err := SaveDoc(s, "relay_agents", "new", RelayAgent{ID: "new", Name: "New Exit"}); err != nil {
		t.Fatal(err)
	}
	original := UserRule{Migration: &RuleMigration{PendingSegments: []RelaySegment{{AgentID: "new"}}}, RetiringSegments: []RetiringSegment{{RelaySegment: RelaySegment{AgentID: "old"}}}}
	out := relaySanitizedRule(original)
	relayEnrichAdminSegments(s, &out, original, Route{})
	if out.Migration.PendingSegments[0].AgentName != "New Exit" || out.RetiringSegments[0].AgentName != "old" || original.Migration.PendingSegments[0].AgentName != "" || original.RetiringSegments[0].AgentName != "" {
		t.Fatal("agent names missing or written to original")
	}
}

func TestAdminUISupportD0ViewsAndHopStatus(t *testing.T) {
	app, mux, admin, member := newTestControlServer(t)
	now := time.Now().UnixMilli()

	// Seed two agents (one healthy, one degraded), a multi-hop route, a legacy entry-billed rule,
	// a healthy exit-billed rule, a ticket, an order and an executor (which must never appear in search).
	if err := app.Store.Update(func(s *State) error {
		entry := RelayAgent{ID: "ag-entry-01", Name: "IX-Entry-Alpha", Capability: "relay", Enabled: true, Address: "203.0.113.10", LastSeen: now, ProtocolVersion: relayruntime.ProtocolV2, OfflinePolicy: relayruntime.KeepLast, KeepLastConfirmed: true}
		exit := RelayAgent{ID: "ag-exit-01", Name: "US-Exit-Beta", Capability: "relay", Enabled: true, Address: "203.0.113.20", LastSeen: now, ProtocolVersion: relayruntime.ProtocolV2, OfflinePolicy: relayruntime.KeepLast, KeepLastConfirmed: true, AccountingDegraded: true}
		if err := SaveDoc(s, "relay_agents", entry.ID, entry); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_agents", exit.ID, exit); err != nil {
			return err
		}
		route := Route{
			ID: "rt-ix-1", Name: "IX-MultiHop-Alpha", Type: "tunnel", Level: 1, Enabled: true,
			EntryAgentID: entry.ID, Exit: RouteStage{AgentIDs: []string{exit.ID}, Protocol: "tls", Strategy: "round"},
			RequireFront: true, AllowAnyFrontSource: true, RateMbps: 500,
		}
		if err := SaveDoc(s, "routes", route.ID, route); err != nil {
			return err
		}
		legacyRule := UserRule{
			ID: "rule-legacy-01", UserID: member.ID, RouteID: route.ID, RouteName: route.Name,
			TargetHost: "198.51.100.55", TargetPort: 23456, EntryAddress: "203.0.113.10", EntryPort: 31001,
			Version: 2, State: "active", HasFront: true, FrontHost: "198.51.100.9",
			CreatedAt: now - 1000, EntitlementVersion: 1,
			Segments: []RelaySegment{
				{
					AgentID: entry.ID, ProtocolVersion: relayruntime.ProtocolV2, AckState: "ready", AckAt: now,
					ConfigGeneration: 1, AppliedGeneration: 1, RuntimeHash: "hash-entry", LastCommandAction: "upsert",
					FirewallStatus: "ready",
					Runtime:        relayruntime.Rule{ID: "rule-legacy-01", ListenPort: 31001, Protocol: "tcp", RateMbps: 200, Billing: true, AllowedSources: []string{}},
				},
				{
					AgentID: exit.ID, ProtocolVersion: relayruntime.ProtocolV2, AckState: "ready", AckAt: now,
					ConfigGeneration: 1, AppliedGeneration: 1, RuntimeHash: "hash-exit", LastCommandAction: "upsert",
					FirewallStatus: "ready",
					Runtime:        relayruntime.Rule{ID: "rule-legacy-01", ListenPort: 41001, Protocol: "tls", RateMbps: 200, Billing: false, AllowedSources: []string{"203.0.113.10"}},
				},
			},
		}
		if err := SaveDoc(s, "user_rules", member.ID+":"+route.ID, legacyRule); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_v2_commands", entry.ID+":"+legacyRule.ID, RelayV2Command{AgentID: entry.ID, RuleID: legacyRule.ID, CommandID: "cmd-1", Generation: 1, Action: "upsert", RuntimeHash: "hash-entry", AckState: "ready"}); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_v2_commands", exit.ID+":"+legacyRule.ID, RelayV2Command{AgentID: exit.ID, RuleID: legacyRule.ID, CommandID: "cmd-2", Generation: 1, Action: "upsert", RuntimeHash: "hash-exit", AckState: "ready"}); err != nil {
			return err
		}
		ticket := Ticket{ID: "tk-01", UserID: member.ID, Title: "IX-Entry-Alpha 咨询", Status: "open", CreatedAt: now, UpdatedAt: now, Replies: []TicketReply{{ID: "rp-1", Author: member.Email, Body: "hello", CreatedAt: now}}}
		if err := SaveDoc(s, "tickets", ticket.ID, ticket); err != nil {
			return err
		}
		if err := SaveDoc(s, "executors", "exec-secret-1", ExecutorRecord{ID: "exec-secret-1", Name: "IX-Entry-Alpha-Exec", IP: "198.51.100.250", Status: "active", LastSeenAt: now}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Overview includes abnormalAgents, degradedAgents, legacyBillingTunnels
	ovRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/overview", "")
	if ovRec.Code != 200 {
		t.Fatalf("overview status=%d body=%s", ovRec.Code, ovRec.Body.String())
	}
	var ov map[string]any
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if int(ov["abnormalAgents"].(float64)) != 1 || int(ov["degradedAgents"].(float64)) != 1 || int(ov["legacyBillingTunnels"].(float64)) != 1 {
		t.Fatalf("unexpected overview stats: %+v", ov)
	}

	// 2. Admin routes exposes legacyEntryBillingRuleCount; member routes hides it
	adminRoutesRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/routes", "")
	if !strings.Contains(adminRoutesRec.Body.String(), `"legacyEntryBillingRuleCount":1`) {
		t.Fatalf("admin routes missing legacyEntryBillingRuleCount: %s", adminRoutesRec.Body.String())
	}
	memberRoutesRec := authedRequest(t, mux, app, member, http.MethodGet, "/api/routes", "")
	if strings.Contains(memberRoutesRec.Body.String(), "legacyEntryBillingRuleCount") {
		t.Fatalf("member routes leaked legacyEntryBillingRuleCount: %s", memberRoutesRec.Body.String())
	}

	// 3. Admin user-rules exposes agentName, stageRole, billing, allowedSourcesMode; member hides segments
	adminRulesRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/user-rules?agentId=ag-exit-01", "")
	if adminRulesRec.Code != 200 || !strings.Contains(adminRulesRec.Body.String(), `"agentName":"US-Exit-Beta"`) || !strings.Contains(adminRulesRec.Body.String(), `"stageRole":"exit"`) || !strings.Contains(adminRulesRec.Body.String(), `"allowedSourcesMode":"prev_hop"`) {
		t.Fatalf("unexpected admin rules view: %s", adminRulesRec.Body.String())
	}
	memberRulesRec := authedRequest(t, mux, app, member, http.MethodGet, "/api/user-rules", "")
	if strings.Contains(memberRulesRec.Body.String(), "agentName") || strings.Contains(memberRulesRec.Body.String(), "stageRole") {
		t.Fatalf("member rules leaked admin segment metadata: %s", memberRulesRec.Body.String())
	}

	// 4. Ticket list exposes userEmail only to admin
	adminTicketsRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/tickets", "")
	if !strings.Contains(adminTicketsRec.Body.String(), `"userEmail":"`+member.Email+`"`) {
		t.Fatalf("admin tickets missing userEmail: %s", adminTicketsRec.Body.String())
	}
	memberTicketsRec := authedRequest(t, mux, app, member, http.MethodGet, "/api/tickets", "")
	if strings.Contains(memberTicketsRec.Body.String(), `"userEmail"`) {
		t.Fatalf("member tickets should not expose userEmail field: %s", memberTicketsRec.Body.String())
	}

	// 5. Hop-status read-only aggregation: authz, real probe vs missing probe, no secrets/executor IPs
	memberHopRec := authedRequest(t, mux, app, member, http.MethodGet, "/api/admin/user-rules/rule-legacy-01/hop-status", "")
	if memberHopRec.Code != 403 {
		t.Fatalf("expected 403 for member hop-status, got %d", memberHopRec.Code)
	}
	hopRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/user-rules/rule-legacy-01/hop-status", "")
	if hopRec.Code != 200 {
		t.Fatalf("hop-status code=%d body=%s", hopRec.Code, hopRec.Body.String())
	}
	var hop adminRuleHopStatus
	if err := json.Unmarshal(hopRec.Body.Bytes(), &hop); err != nil {
		t.Fatal(err)
	}
	if !hop.LegacyEntryBilling || len(hop.Hops) != 2 || hop.Hops[0].AgentName != "IX-Entry-Alpha" || hop.Hops[1].AgentName != "US-Exit-Beta" || !hop.Hops[1].AccountingDegraded {
		t.Fatalf("unexpected hop status: %+v", hop)
	}
	if hop.TargetProbe.HasData || hop.TargetProbe.Summary != "暂无数据" {
		t.Fatalf("expected no fabricated latency when probe absent, got %+v", hop.TargetProbe)
	}
	// Record real probe sample and verify latency appears
	app.relayProbe.mu.Lock()
	app.relayProbe.initLocked()
	app.relayProbe.addLocked("rule-legacy-01", probeSample{At: now, Latency: 37})
	app.relayProbe.mu.Unlock()
	hopRec2 := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/user-rules/rule-legacy-01/hop-status", "")
	var hop2 adminRuleHopStatus
	if err := json.Unmarshal(hopRec2.Body.Bytes(), &hop2); err != nil {
		t.Fatal(err)
	}
	if !hop2.TargetProbe.HasData || !hop2.TargetProbe.OK || hop2.TargetProbe.LatencyMS != 37 {
		t.Fatalf("expected real probe latency 37ms, got %+v", hop2.TargetProbe)
	}
}

func TestAdminSearchBoundsAndSecurity(t *testing.T) {
	app, mux, admin, member := newTestControlServer(t)
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		for i := 0; i < 8; i++ {
			id := fmt.Sprintf("ord-search-%02d", i)
			if err := SaveDoc(s, "orders", id, Order{
				ID: id, UserID: member.ID, UserEmail: member.Email,
				Plan: Plan{ID: "p1", Name: "SearchPlan"}, State: "pending",
				PaymentURL: "https://pay.example.test/secret-token-xyz", CreatedAt: now + int64(i),
			}); err != nil {
				return err
			}
		}
		if err := SaveDoc(s, "executors", "exec-search-1", ExecutorRecord{ID: "exec-search-1", Name: "ord-search-executor", IP: "198.51.100.251", Status: "active", LastSeenAt: now}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Non-admin rejected
	if rec := authedRequest(t, mux, app, member, http.MethodGet, "/api/admin/search?q=ord-search", ""); rec.Code != 403 {
		t.Fatalf("expected 403 for member search, got %d", rec.Code)
	}
	// Too short / too long rejected with 400
	if rec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/search?q=a", ""); rec.Code != 400 {
		t.Fatalf("expected 400 for 1-char query, got %d", rec.Code)
	}
	if rec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/search?q="+strings.Repeat("a", 65), ""); rec.Code != 400 {
		t.Fatalf("expected 400 for 65-char query, got %d", rec.Code)
	}

	rec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/search?q=ord-search", "")
	if rec.Code != 200 {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "secret-token-xyz") || strings.Contains(body, "exec-search-1") || strings.Contains(body, "ord-search-executor") {
		t.Fatalf("search leaked paymentUrl or executor: %s", body)
	}
	var parsed struct {
		Groups map[string][]adminSearchItem `json:"groups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Groups["orders"]) != adminSearchPerGroup {
		t.Fatalf("expected max %d orders, got %d", adminSearchPerGroup, len(parsed.Groups["orders"]))
	}
}

func TestUserRulesIncludesTrafficSummaryAndSinglePassLegacyCounts(t *testing.T) {
	app, mux, admin, member := newTestControlServer(t)
	now := time.Now().UnixMilli()
	if err := app.Store.Update(func(s *State) error {
		s.Settings["monitor"] = false
		s.Users[member.ID].TrafficUsed = 6 * 1e9
		s.Users[member.ID].TrafficTotal = 20 * 1e9
		_ = SaveDoc(s, "routes", "rt-multi-1", Route{
			ID: "rt-multi-1", Name: "Multi 1", Type: "tunnel", EntryAgentID: "ag-e1",
			Exit:    RouteStage{AgentIDs: []string{"ag-x1"}, Protocol: "tcp", Strategy: "round"},
			Enabled: true,
		})
		_ = SaveDoc(s, "routes", "rt-multi-2", Route{
			ID: "rt-multi-2", Name: "Multi 2", Type: "tunnel", EntryAgentID: "ag-e2",
			Exit:    RouteStage{AgentIDs: []string{"ag-x2"}, Protocol: "tcp", Strategy: "round"},
			Enabled: true,
		})
		_ = SaveDoc(s, "user_rules", member.ID+":rt-multi-1", UserRule{
			ID: "rule-legacy-1", UserID: member.ID, RouteID: "rt-multi-1", State: "active", CreatedAt: now,
			Segments: []RelaySegment{
				{AgentID: "ag-e1", Runtime: relayruntime.Rule{ID: "rule-legacy-1", Billing: true}},
				{AgentID: "ag-x1", Runtime: relayruntime.Rule{ID: "rule-legacy-1", Billing: false}},
			},
		})
		_ = SaveDoc(s, "user_rules", member.ID+":rt-multi-2", UserRule{
			ID: "rule-exit-2", UserID: member.ID, RouteID: "rt-multi-2", State: "active", CreatedAt: now,
			Segments: []RelaySegment{
				{AgentID: "ag-e2", Runtime: relayruntime.Rule{ID: "rule-exit-2", Billing: false}},
				{AgentID: "ag-x2", Runtime: relayruntime.Rule{ID: "rule-exit-2", Billing: true}},
			},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Member /api/user/rules returns traffic summary even when monitor is off.
	rec := authedRequest(t, mux, app, member, http.MethodGet, "/api/user/rules", "")
	if rec.Code != 200 {
		t.Fatalf("user rules status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rulesResp struct {
		UserTrafficUsed  int64 `json:"userTrafficUsed"`
		UserTrafficTotal int64 `json:"userTrafficTotal"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rulesResp); err != nil {
		t.Fatal(err)
	}
	if rulesResp.UserTrafficUsed != 6*1e9 || rulesResp.UserTrafficTotal != 20*1e9 {
		t.Fatalf("unexpected traffic summary: %+v", rulesResp)
	}
	// Single-pass legacy billing counts agree across overview and admin routes.
	routesRec := authedRequest(t, mux, app, admin, http.MethodGet, "/api/admin/routes", "")
	if routesRec.Code != 200 {
		t.Fatalf("admin routes status=%d", routesRec.Code)
	}
	var routesResp struct {
		Routes []Route `json:"routes"`
	}
	if err := json.Unmarshal(routesRec.Body.Bytes(), &routesResp); err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, r := range routesResp.Routes {
		counts[r.ID] = r.LegacyEntryBillingRuleCount
	}
	if counts["rt-multi-1"] != 1 || counts["rt-multi-2"] != 0 {
		t.Fatalf("unexpected legacy counts: %+v", counts)
	}
}

func newTestControlServer(t *testing.T) (*App, *http.ServeMux, *User, *User) {
	t.Helper()
	app, err := New(Config{DataDir: t.TempDir(), PublicURL: "https://panel.example.test", AdminEmail: "10000001@qq.com", AdminPassword: "TestPassword!#99"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	mux := http.NewServeMux()
	app.RegisterIdentity(mux)
	app.RegisterCommerce(mux)
	app.RegisterRelay(mux)
	app.RegisterContent(mux)
	var admin, member *User
	if err := app.Store.Update(func(s *State) error {
		for _, u := range s.Users {
			if u.Role == "admin" {
				admin = u
			}
		}
		member = &User{ID: "u-member-d0", Email: "20000002@qq.com", Role: "member", Status: "active", Level: 1, RateMbps: 200, ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli(), TrafficTotal: 100 << 30, CreatedAt: time.Now().UnixMilli()}
		s.Users[member.ID] = member
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return app, mux, admin, member
}

func authedRequest(t *testing.T, mux *http.ServeMux, app *App, user *User, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	token := "tok-" + user.ID + "-" + fmt.Sprintf("%d", time.Now().UnixNano())
	if err := app.Store.Update(func(s *State) error {
		s.Sessions[tokenHash(token)] = &Session{UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: "msboost_session", Value: token})
	rec := httptest.NewRecorder()
	app.Authenticate(mux).ServeHTTP(rec, req)
	return rec
}
