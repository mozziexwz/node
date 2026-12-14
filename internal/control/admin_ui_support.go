package control

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func ticketOwnerEmail(s *State, t Ticket) string {
	if u := s.Users[t.UserID]; u != nil && u.Email != "" {
		return u.Email
	}
	for _, reply := range t.Replies {
		if !reply.Admin && reply.Author != "" {
			return reply.Author
		}
	}
	return ""
}

// relayRuleLegacyEntryBilling reports whether a non-revoking multi-hop rule
// still bills at its entry instead of its exit layer (created before v2.17.0).
func relayRuleLegacyEntryBilling(rule UserRule, route Route) bool {
	if rule.State == "revoking" || len(rule.Segments) <= 1 {
		return false
	}
	stages := relayRouteStages(route)
	if len(stages) <= 1 {
		return false
	}
	if layers, ok := relayRuleStages(rule, stages); ok {
		return !relayRuleBilledAtExit(rule, layers, len(stages)-1)
	}
	// Fallback when a route's candidates changed before legacy cleanup.
	return rule.Segments[0].Runtime.Billing && !rule.Segments[len(rule.Segments)-1].Runtime.Billing
}

// relayLegacyBillingCountsByRoute counts non-revoking legacy entry-billed
// multi-hop rules per route in a single scan of user_rules.
func relayLegacyBillingCountsByRoute(s *State, routes []Route) map[string]int {
	multiHop := make(map[string]Route, len(routes))
	for _, route := range routes {
		if len(relayRouteStages(route)) > 1 {
			multiHop[route.ID] = route
		}
	}
	counts := make(map[string]int, len(multiHop))
	if len(multiHop) == 0 {
		return counts
	}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		route, ok := multiHop[rule.RouteID]
		if ok && relayRuleLegacyEntryBilling(rule, route) {
			counts[route.ID]++
		}
	}
	return counts
}

func relayRouteLegacyBillingCount(s *State, route Route) int {
	return relayLegacyBillingCountsByRoute(s, []Route{route})[route.ID]
}

func relaySegmentStageRole(rule UserRule, route Route, index int) string {
	if len(rule.Segments) <= 1 {
		return "single"
	}
	stages := relayRouteStages(route)
	if layers, ok := relayRuleStages(rule, stages); ok && index < len(layers) {
		switch layers[index] {
		case 0:
			return "entry"
		case len(stages) - 1:
			return "exit"
		default:
			return "hop"
		}
	}
	switch {
	case index == 0:
		return "entry"
	case index == len(rule.Segments)-1:
		return "exit"
	default:
		return "hop"
	}
}

func relaySegmentACLInfo(rule UserRule, role string, seg RelaySegment) (string, string) {
	n := len(seg.Runtime.AllowedSources)
	if n == 0 {
		return "any", "放行任意来源 IP"
	}
	if role == "entry" || role == "single" {
		if rule.HasFront || rule.State == "awaiting_front" {
			return "front", fmt.Sprintf("仅放行前置 IP（%d 个）", n)
		}
		return "front", fmt.Sprintf("限定入口来源（%d 个）", n)
	}
	return "prev_hop", fmt.Sprintf("仅放行上一跳 IP（%d 个）", n)
}

// relayEnrichAdminSegments populates display-only metadata on a sanitized copy
// of rule.Segments for administrator views. It inspects the original rule's
// AllowedSources solely to derive the non-secret policy mode and count summary,
// and these display fields are never persisted.
func relayEnrichAdminSegments(s *State, out *UserRule, original UserRule, route Route) {
	relayRuleEachSegment(out, func(seg *RelaySegment) {
		if agent, ok := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID); ok && agent.Name != "" {
			seg.AgentName = agent.Name
		} else {
			seg.AgentName = seg.AgentID
		}
	})
	// segments: active-only (labels the running topology's layers; out and original share its order)
	for i := range out.Segments {
		seg := &out.Segments[i]
		srcSeg := *seg
		if i < len(original.Segments) {
			srcSeg = original.Segments[i]
		}
		role := relaySegmentStageRole(original, route, i)
		seg.StageRole = role
		seg.Billing = srcSeg.Runtime.Billing
		seg.AllowedSourcesMode, seg.AllowedSourcesSummary = relaySegmentACLInfo(original, role, srcSeg)
	}
}

type adminRuleHopItem struct {
	Index                 int    `json:"index"`
	AgentID               string `json:"agentId"`
	AgentName             string `json:"agentName"`
	StageRole             string `json:"stageRole"`
	Protocol              string `json:"protocol"`
	ListenPort            int    `json:"listenPort"`
	RateMbps              int64  `json:"rateMbps"`
	UDP                   bool   `json:"udp"`
	Billing               bool   `json:"billing"`
	AllowedSourcesMode    string `json:"allowedSourcesMode"`
	AllowedSourcesSummary string `json:"allowedSourcesSummary"`
	Online                bool   `json:"online"`
	LastSeen              int64  `json:"lastSeen,omitempty"`
	CommandAction         string `json:"commandAction,omitempty"`
	AckState              string `json:"ackState"`
	AckAt                 int64  `json:"ackAt,omitempty"`
	ConfigGeneration      int64  `json:"configGeneration,omitempty"`
	AppliedGeneration     int64  `json:"appliedGeneration,omitempty"`
	RuntimeHashMatch      bool   `json:"runtimeHashMatch"`
	FirewallStatus        string `json:"firewallStatus,omitempty"`
	AccountingDegraded    bool   `json:"accountingDegraded,omitempty"`
	FrontSourcesPending   bool   `json:"frontSourcesPending,omitempty"`
	RecoveryRequired      bool   `json:"recoveryRequired,omitempty"`
	Healthy               bool   `json:"healthy"`
	Diagnosis             string `json:"diagnosis"`
}

type adminRuleProbeSummary struct {
	HasData   bool   `json:"hasData"`
	OK        bool   `json:"ok"`
	LatencyMS int64  `json:"latencyMs,omitempty"`
	CheckedAt int64  `json:"checkedAt,omitempty"`
	Summary   string `json:"summary"`
}

type adminRuleVerifySummary struct {
	State     string `json:"state"`
	Code      string `json:"code,omitempty"`
	UDP       string `json:"udp,omitempty"`
	CheckedAt int64  `json:"checkedAt,omitempty"`
	PassedAt  int64  `json:"passedAt,omitempty"`
}

type adminRuleHopStatus struct {
	RuleID             string                  `json:"ruleId"`
	RouteID            string                  `json:"routeId"`
	RouteName          string                  `json:"routeName"`
	UserEmail          string                  `json:"userEmail,omitempty"`
	State              string                  `json:"state"`
	SyncState          string                  `json:"syncState"`
	LegacyEntryBilling bool                    `json:"legacyEntryBilling"`
	AllowAnyFront      bool                    `json:"allowAnyFrontSource"`
	AllowAnyHop        bool                    `json:"allowAnyHopSource"`
	CheckedAt          int64                   `json:"checkedAt"`
	Hops               []adminRuleHopItem      `json:"hops"`
	TargetProbe        adminRuleProbeSummary   `json:"targetProbe"`
	Verify             *adminRuleVerifySummary `json:"verify,omitempty"`
	Recommendations    []string                `json:"recommendations"`
}

// relayAdminRuleHopStatus returns a read-only aggregation of each hop's
// authoritative state (ACK, generation, hash match, firewall, billing, ACL,
// target probe and relay-verify conclusions). It never dials hop ports, never
// mutates v2 protocol state and never returns executor egress IPs or secrets.
func (a *App) relayAdminRuleHopStatus(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		commerceError(w, 403, err)
		return
	}
	if !a.allow("admin-hop-status:"+admin.ID, 60, time.Minute) {
		Fail(w, 429, "查询过于频繁，请稍后重试")
		return
	}
	now := time.Now().UnixMilli()
	var out adminRuleHopStatus
	found := false
	err = a.Store.View(func(s *State) error {
		var rule UserRule
		for _, candidate := range ListDocs[UserRule](s, "user_rules") {
			if candidate.ID == r.PathValue("id") {
				rule, found = candidate, true
				break
			}
		}
		if !found {
			return nil
		}
		route, _ := LoadDoc[Route](s, "routes", rule.RouteID)
		view := relayRuleView(s, rule, true, now)
		out = adminRuleHopStatus{
			RuleID:             rule.ID,
			RouteID:            rule.RouteID,
			RouteName:          rule.RouteName,
			UserEmail:          view.UserEmail,
			State:              view.State,
			SyncState:          view.SyncState,
			LegacyEntryBilling: relayRuleLegacyEntryBilling(rule, route),
			AllowAnyFront:      route.AllowAnyFrontSource,
			AllowAnyHop:        route.AllowAnyHopSource,
			CheckedAt:          now,
			Hops:               make([]adminRuleHopItem, 0, len(view.Segments)),
			TargetProbe:        adminRuleProbeSummary{HasData: false, Summary: "暂无数据"},
			Recommendations:    []string{},
		}
		recs := map[string]bool{}
		addRec := func(text string) {
			if text != "" && !recs[text] {
				recs[text] = true
				out.Recommendations = append(out.Recommendations, text)
			}
		}
		if out.LegacyEntryBilling {
			addRec("该多跳规则为升级前按入口计费的历史规则；如需开启「跳间不限制下游源 IP」，需先清理并重建规则以切换为出口计费。")
		}
		// segments: active-only (hop status of the running topology, by layer position)
		for i, seg := range view.Segments {
			agent, agentOK := LoadDoc[RelayAgent](s, "relay_agents", seg.AgentID)
			cmd, cmdOK := LoadDoc[RelayV2Command](s, "relay_v2_commands", seg.AgentID+":"+seg.effectiveRuleID(rule.ID))
			online := agentOK && agent.Enabled && agent.LastSeen > now-relayLeaseMS
			recovery := agentOK && relayAgentRecoveryRequired(s, agent)
			hashMatch := cmdOK && cmd.RuntimeHash != "" && seg.RuntimeHash != "" && cmd.RuntimeHash == seg.RuntimeHash && seg.AppliedGeneration == seg.ConfigGeneration && seg.ConfigGeneration > 0
			fw := seg.FirewallStatus
			if fw == "" {
				fw = "unknown"
			}
			diag := "节点已确认，当前配置与状态一致"
			healthy := online && !recovery && !agent.AccountingDegraded && !seg.FrontSourcesPending && seg.AckState == "ready" && hashMatch && fw != "error" && fw != "pending"
			switch {
			case !agentOK:
				diag = "节点记录不存在，请核对隧道绑定节点"
				addRec("存在缺失节点记录的中转段，请先检查节点列表与关联规则。")
			case !agent.Enabled:
				diag = "节点当前已停用"
				addRec(fmt.Sprintf("节点「%s」处于停用状态，恢复启用前该段不会中转。", seg.AgentName))
			case recovery:
				diag = "节点处于恢复核对状态（recovery_required）"
				addRec(fmt.Sprintf("节点「%s」需要完成灾备重新关联（msboost relay-reconnect）后才能继续同步。", seg.AgentName))
			case !online:
				diag = "节点离线（超过 45 秒未同步）"
				addRec(fmt.Sprintf("节点「%s」管理连接离线，请检查节点服务状态与网络。", seg.AgentName))
			case agent.AccountingDegraded:
				diag = "节点计量已降级（AccountingDegraded），已冻结新配置下发"
				addRec(fmt.Sprintf("节点「%s」计量降级：请停止/撤销该节点全部规则后走降级退役或全新重装流程。", seg.AgentName))
			case fw == "error" || fw == "pending":
				diag = "宿主机防火墙尚未就绪（" + fw + "）"
				addRec(fmt.Sprintf("节点「%s」防火墙状态为 %s，请检查 msboost-relay-firewall 服务。", seg.AgentName, fw))
			case seg.FrontSourcesPending:
				diag = "源 IP 访问策略变更待下发确认"
				addRec("源 IP 策略变更正在等待节点下次同步确认，请稍候数秒后刷新。")
			case seg.AckState != "ready" || !hashMatch:
				diag = "配置同步确认中（ack=" + seg.AckState + "）"
				if seg.StageRole == "entry" && i == 0 && len(view.Segments) > 1 {
					diag = "入口等待所有下游段确认就绪后下发"
				}
			}
			if healthy && seg.AllowedSourcesMode == "front" && route.RequireFront && !route.AllowAnyFrontSource {
				addRec("若前置经 IX / NAT 网关改写来源 IP 导致入口不通，可在隧道编辑中开启「前置模式不限制入口源 IP」。")
			}
			if healthy && seg.AllowedSourcesMode == "prev_hop" && !route.AllowAnyHopSource {
				addRec("若上一跳使用多出口 IP 轮询或动态 NAT 导致下游断开，可在隧道编辑中开启「跳间不限制下游源 IP」。")
			}
			out.Hops = append(out.Hops, adminRuleHopItem{
				Index:                 i + 1,
				AgentID:               seg.AgentID,
				AgentName:             seg.AgentName,
				StageRole:             seg.StageRole,
				Protocol:              seg.Runtime.Protocol,
				ListenPort:            seg.Runtime.ListenPort,
				RateMbps:              seg.Runtime.RateMbps,
				UDP:                   seg.Runtime.UDP,
				Billing:               seg.Runtime.Billing,
				AllowedSourcesMode:    seg.AllowedSourcesMode,
				AllowedSourcesSummary: seg.AllowedSourcesSummary,
				Online:                online,
				LastSeen:              agent.LastSeen,
				CommandAction:         seg.LastCommandAction,
				AckState:              seg.AckState,
				AckAt:                 seg.AckAt,
				ConfigGeneration:      seg.ConfigGeneration,
				AppliedGeneration:     seg.AppliedGeneration,
				RuntimeHashMatch:      hashMatch,
				FirewallStatus:        seg.FirewallStatus,
				AccountingDegraded:    agent.AccountingDegraded,
				FrontSourcesPending:   seg.FrontSourcesPending,
				RecoveryRequired:      recovery,
				Healthy:               healthy,
				Diagnosis:             diag,
			})
		}
		if view.Verify != nil {
			out.Verify = &adminRuleVerifySummary{
				State:     view.Verify.State,
				Code:      view.Verify.Code,
				UDP:       view.Verify.UDP,
				CheckedAt: view.Verify.CheckedAt,
				PassedAt:  view.Verify.PassedAt,
			}
			if view.Verify.State == "failed" || view.Verify.State == "paused" {
				addRec("最近一次目标校验未通过（" + view.Verify.Code + "），请核对目标 MSBOOST 节点可用性或重新发起校验。")
			}
		}
		if samples := a.relayProbe.series(rule.ID, now); len(samples) > 0 {
			last := samples[len(samples)-1]
			if last[1] >= 0 {
				out.TargetProbe = adminRuleProbeSummary{
					HasData:   true,
					OK:        true,
					LatencyMS: last[1],
					CheckedAt: last[0],
					Summary:   fmt.Sprintf("出口到目标连通（%d ms）", last[1]),
				}
			} else {
				out.TargetProbe = adminRuleProbeSummary{
					HasData:   true,
					OK:        false,
					CheckedAt: last[0],
					Summary:   "最近一次出口探测未能连通客户目标节点",
				}
				addRec("最近一次出口探针未能连上目标节点，请确认客户目标 VPS 端口与防火墙正常。")
			}
		}
		if len(out.Recommendations) == 0 {
			out.Recommendations = append(out.Recommendations, "所有中转段控制面状态与确认代次正常。")
		}
		return nil
	})
	if err != nil {
		commerceError(w, 500, err)
		return
	}
	if !found {
		commerceError(w, 404, errors.New("规则不存在或已撤销归档"))
		return
	}
	WriteJSON(w, 200, out)
}

type adminSearchItem struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Label string `json:"label"`
	Sub   string `json:"sub"`
	View  string `json:"view"`
	Query string `json:"query,omitempty"`
}

const adminSearchPerGroup = 5

// adminSearch serves Ctrl+K bounded read-only lookup for administrators.
// It returns at most 5 items per group and never indexes executors or exposes
// secrets, tokens, payment URLs or sealed configs.
func (a *App) adminSearch(w http.ResponseWriter, r *http.Request) {
	admin, err := a.Admin(r)
	if err != nil {
		Fail(w, 403, err.Error())
		return
	}
	if !a.allow("admin-search:"+admin.ID, 60, time.Minute) {
		Fail(w, 429, "搜索过于频繁，请稍后重试")
		return
	}
	rawQuery := strings.TrimSpace(r.URL.Query().Get("q"))
	length := utf8.RuneCountInString(rawQuery)
	if length < 2 || length > 64 {
		Fail(w, 400, "搜索关键词长度须为 2–64 个字符")
		return
	}
	q := strings.ToLower(rawQuery)
	groups := map[string][]adminSearchItem{
		"users":   {},
		"orders":  {},
		"rules":   {},
		"agents":  {},
		"routes":  {},
		"tickets": {},
	}
	now := time.Now().UnixMilli()
	err = a.Store.View(func(s *State) error {
		// 1. Users
		users := make([]*User, 0, len(s.Users))
		for _, u := range s.Users {
			users = append(users, u)
		}
		sort.Slice(users, func(i, j int) bool {
			if users[i].CreatedAt != users[j].CreatedAt {
				return users[i].CreatedAt > users[j].CreatedAt
			}
			return users[i].ID < users[j].ID
		})
		for _, u := range users {
			if len(groups["users"]) >= adminSearchPerGroup {
				break
			}
			if strings.Contains(strings.ToLower(u.Email+" "+u.ID), q) {
				statusLabel := "正常"
				if u.Status != "active" {
					statusLabel = "已停用"
				}
				groups["users"] = append(groups["users"], adminSearchItem{
					Kind:  "user",
					ID:    u.ID,
					Label: u.Email,
					Sub:   fmt.Sprintf("%s · L%d · %s", u.Role, u.Level, statusLabel),
					View:  "users",
					Query: u.Email,
				})
			}
		}

		// 2. Orders (never returns PaymentURL or secrets)
		orders := ListDocs[Order](s, "orders")
		sort.Slice(orders, func(i, j int) bool {
			if orders[i].CreatedAt != orders[j].CreatedAt {
				return orders[i].CreatedAt > orders[j].CreatedAt
			}
			return orders[i].ID < orders[j].ID
		})
		for _, o := range orders {
			if len(groups["orders"]) >= adminSearchPerGroup {
				break
			}
			email := o.UserEmail
			if email == "" && s.Users[o.UserID] != nil {
				email = s.Users[o.UserID].Email
			}
			if strings.Contains(strings.ToLower(o.ID+" "+email+" "+o.Plan.Name+" "+o.State), q) {
				groups["orders"] = append(groups["orders"], adminSearchItem{
					Kind:  "order",
					ID:    o.ID,
					Label: o.ID,
					Sub:   strings.TrimSpace(fmt.Sprintf("%s · %s · %s", o.State, email, o.Plan.Name)),
					View:  "orders",
					Query: o.ID,
				})
			}
		}

		// 3. User rules (never returns SealedConfig or executor IPs)
		rules := ListDocs[UserRule](s, "user_rules")
		sort.Slice(rules, func(i, j int) bool {
			if rules[i].CreatedAt != rules[j].CreatedAt {
				return rules[i].CreatedAt > rules[j].CreatedAt
			}
			return rules[i].ID < rules[j].ID
		})
		for _, rule := range rules {
			if len(groups["rules"]) >= adminSearchPerGroup {
				break
			}
			email := ""
			if u := s.Users[rule.UserID]; u != nil {
				email = u.Email
			}
			portText := strconv.Itoa(rule.EntryPort) + " " + strconv.Itoa(rule.TargetPort)
			if strings.Contains(strings.ToLower(rule.ID+" "+email+" "+rule.RouteName+" "+portText), q) {
				label := rule.RouteName
				if email != "" {
					label = email + " · " + rule.RouteName
				}
				groups["rules"] = append(groups["rules"], adminSearchItem{
					Kind:  "rule",
					ID:    rule.ID,
					Label: label,
					Sub:   fmt.Sprintf("状态 %s · 入口端口 %d", rule.State, rule.EntryPort),
					View:  "rules",
					Query: rule.ID,
				})
			}
		}

		// 4. Relay agents (never indexes executors; never returns tokens)
		for _, ag := range orderedRelayAgents(s) {
			if ag.Archived || len(groups["agents"]) >= adminSearchPerGroup {
				continue
			}
			if strings.Contains(strings.ToLower(ag.Name+" "+ag.ID), q) {
				stateText := "离线"
				if ag.LastSeen > now-relayLeaseMS {
					stateText = "在线"
				}
				if ag.AccountingDegraded {
					stateText += " · 计量降级"
				} else if relayAgentRecoveryRequired(s, ag) {
					stateText += " · 待恢复核对"
				}
				groups["agents"] = append(groups["agents"], adminSearchItem{
					Kind:  "agent",
					ID:    ag.ID,
					Label: ag.Name,
					Sub:   fmt.Sprintf("%s · %d 个公网地址", stateText, len(relayNodeAddresses(ag))),
					View:  "agents",
					Query: ag.Name,
				})
			}
		}

		// 5. Routes / tunnels
		for _, route := range orderedRoutes(s) {
			if len(groups["routes"]) >= adminSearchPerGroup {
				break
			}
			if strings.Contains(strings.ToLower(route.Name+" "+route.ID), q) {
				kindText := "多级隧道"
				if route.Type == "port_forward" {
					kindText = "端口中转"
				}
				groups["routes"] = append(groups["routes"], adminSearchItem{
					Kind:  "route",
					ID:    route.ID,
					Label: route.Name,
					Sub:   fmt.Sprintf("%s · L%d", kindText, routeLevel(route.Level)),
					View:  "routes",
					Query: route.Name,
				})
			}
		}

		// 6. Tickets
		tickets := ListDocs[Ticket](s, "tickets")
		sort.Slice(tickets, func(i, j int) bool {
			if tickets[i].UpdatedAt != tickets[j].UpdatedAt {
				return tickets[i].UpdatedAt > tickets[j].UpdatedAt
			}
			return tickets[i].ID < tickets[j].ID
		})
		for _, t := range tickets {
			if len(groups["tickets"]) >= adminSearchPerGroup {
				break
			}
			email := ticketOwnerEmail(s, t)
			if strings.Contains(strings.ToLower(t.Title+" "+t.ID+" "+email), q) {
				statusText := "处理中"
				if t.Status == "closed" {
					statusText = "已关闭"
				}
				groups["tickets"] = append(groups["tickets"], adminSearchItem{
					Kind:  "ticket",
					ID:    t.ID,
					Label: t.Title,
					Sub:   strings.TrimSpace(fmt.Sprintf("%s · %s", email, statusText)),
					View:  "tickets",
					Query: t.ID,
				})
			}
		}
		return nil
	})
	if err != nil {
		Fail(w, 500, "搜索失败")
		return
	}
	WriteJSON(w, 200, map[string]any{"query": rawQuery, "groups": groups})
}
