package control

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// A customer front on an existing rule: attached to a rule without one
// (POST /api/user/routes/{route}/attach-front), or replacing the one it has
// (POST /api/user/routes/{route}/reprovision-front). The rule keeps running
// throughout and is never revoked by a failure:
//
//  1. The request records a RuleFrontOp and opens the entry to the new front
//     (a replacement admits the old front too, so it keeps working).
//  2. A worker waits for the entry to run that ACL, so the front's own
//     connectivity check can reach the entry port, then deploys the front.
//  3. Success points the member's configuration at the front and narrows the
//     entry to it; failure restores the entry and clears the operation.
//
// SSH credentials stay in the worker's memory. After a panel restart the
// operation is abandoned by relayExpireFrontOp, keeping the rule as it was.

const (
	// relayFrontOpReadyMS bounds the worker's wait for the entry.
	relayFrontOpReadyMS = int64(4 * 60 * 1000)
	// relayFrontOpDispatchMS: an operation not dispatched by then lost its
	// worker (a panel restart).
	relayFrontOpDispatchMS = int64(5 * 60 * 1000)
	// relayFrontOpTaskMS: a dispatched task ends within its own 4 minute
	// deadline; one more minute covers committing its result.
	relayFrontOpTaskMS = int64(5 * 60 * 1000)
)

func (a *App) relayAttachFront(w http.ResponseWriter, r *http.Request) {
	a.relayStartFrontOp(w, r, "attach")
}

func (a *App) relayReprovisionFront(w http.ResponseWriter, r *http.Request) {
	a.relayStartFrontOp(w, r, "reprovision")
}

// relayFrontOpAllowed checks that a rule may start a front operation now.
func relayFrontOpAllowed(s *State, rule UserRule, route Route, kind string, now int64) error {
	switch {
	case boolSetting(s, "maintenance"):
		return errors.New("站点维护期间暂停部署前置机")
	case rule.State == "revoking" || rule.State == "failed":
		return errors.New("此线路规则已停用，请删除后重新配置")
	case rule.State == "awaiting_front":
		return errors.New("前置机仍在首次部署，请等待其完成")
	case rule.State == "paused":
		return errors.New("此线路已暂停，请先恢复后再部署前置机")
	case rule.FrontOp != nil:
		return errors.New("前置机正在部署，请等待其完成或失败")
	case relayMigrationBlocksFront(rule):
		return errors.New("此线路正在切换节点，请稍后再部署前置机")
	case relayRecoveryRequired(s, rule):
		return errors.New("此线路正在恢复核对，请稍后再试")
	case kind == "attach" && rule.HasFront:
		return errors.New("此线路已绑定前置机，请使用「更新自备前置机」")
	case kind == "reprovision" && !rule.HasFront:
		return errors.New("此线路尚未绑定前置机，请使用「绑定自备前置机」")
	case len(rule.Segments) == 0 || rule.Segments[0].AgentID != route.EntryAgentID:
		return errors.New("此线路规则与线路入口不一致，请删除后重新配置")
	}
	user := s.Users[rule.UserID]
	if !relayEntitled(user, now) || !userCanUseRoute(user, route) {
		return errors.New("权益无效、流量耗尽或等级不足")
	}
	agent, ok := LoadDoc[RelayAgent](s, "relay_agents", route.EntryAgentID)
	if !ok {
		return errors.New("线路入口节点不存在")
	}
	// The front checks it can reach the entry port, so the entry must run.
	probe := rule
	probe.FrontOp = &RuleFrontOp{Kind: kind}
	if action, _ := relayV2Desired(s, agent, probe, now); action != "upsert" {
		return errors.New("此线路当前未运行（节点停用、线路关闭或权益受限），无法部署前置机")
	}
	return nil
}

func (a *App) relayStartFrontOp(w http.ResponseWriter, r *http.Request, kind string) {
	u, err := a.User(r)
	if err != nil {
		commerceError(w, 401, err)
		return
	}
	var in struct {
		Front *executor.SSH `json:"front"`
	}
	if err := Decode(r, &in); err != nil {
		commerceError(w, 400, err)
		return
	}
	if in.Front == nil {
		commerceError(w, 400, errors.New("请填写前置机 SSH 信息并完成主机信任检查"))
		return
	}
	if err := executor.ValidateSSH(*in.Front); err != nil {
		commerceError(w, 400, err)
		return
	}
	if _, ok := relayFrontProvisioners.Load(a); !ok {
		commerceError(w, 503, errors.New("前置执行服务未配置"))
		return
	}
	now := time.Now().UnixMilli()
	key := u.ID + ":" + r.PathValue("route")
	var out UserRule
	err = a.Store.Update(func(s *State) error {
		rule, ok := LoadDoc[UserRule](s, "user_rules", key)
		if !ok {
			return errors.New("此线路尚未配置")
		}
		route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
		if !ok || !route.Enabled {
			return errors.New("线路不可用")
		}
		if err := normalizeRelayRoute(s, &route); err != nil {
			return err
		}
		if m := rule.Migration; m != nil && m.Mode == "immediate" && m.Stage == "preparing_downstream" && !relayRecoveryRequired(s, rule) {
			// Keep this cutover and the front operation in the same transaction.
			if err := relayAdvanceMigration(s, &rule, now); err != nil {
				return err
			}
		}
		if err := relayFrontOpAllowed(s, rule, route, kind, now); err != nil {
			return err
		}
		for _, id := range relayRouteAgents(route) {
			agent, _ := LoadDoc[RelayAgent](s, "relay_agents", id)
			if relayNodeHasAddress(agent, in.Front.Host) {
				return errors.New("客户前置机不能使用本站链路节点地址")
			}
		}
		forward, err := relayFrontForward(s, route, route.EntryAddress, in.Front.Host)
		if err != nil {
			return err
		}
		// Attaching lifts the policy pause so the new front can connect.
		// A retiring direct entry has no front ACL and must not reopen with it.
		if kind == "attach" && route.RequireFront {
			for i := range rule.RetiringSegments {
				if rule.RetiringSegments[i].GraceUntil > now {
					rule.RetiringSegments[i].GraceUntil = now
				}
			}
		}
		entry := &rule.Segments[0]
		op := RuleFrontOp{ID: commerceID(), Kind: kind, FrontHost: in.Front.Host, TargetHost: forward, TargetPort: entry.Runtime.ListenPort, StartedAt: now, PrevState: rule.State, PrevAllowedSources: slices.Clone(entry.Runtime.AllowedSources)}
		sources := relayFrontAllowedSources(in.Front.Host, route.AllowAnyFrontSource)
		if kind == "reprovision" && !route.AllowAnyFrontSource {
			// The old front keeps working until the new one is in place.
			if old, err := relayRuleFrontHost(rule, *entry); err == nil && old != in.Front.Host {
				sources = []string{old, in.Front.Host}
			}
		}
		if !relaySameSources(entry.Runtime.AllowedSources, sources) {
			entry.Runtime.AllowedSources = sources
			entry.FrontSourcesPending = true
		}
		if rule.State == "active" && entry.FrontSourcesPending {
			rule.State = "pending"
		}
		rule.FrontOp, rule.FrontOpNotice = &op, ""
		if err := SaveDoc(s, "user_rules", key, rule); err != nil {
			return err
		}
		out = rule
		return commerceAudit(s, u.ID, "relay_rule."+kind+"_front", rule.ID)
	})
	if err != nil {
		commerceError(w, 409, err)
		return
	}
	a.runRelayFrontOp(u.ID, key, *out.FrontOp, *in.Front)
	WriteJSON(w, 202, relayPublicRule(out))
}

// relayFrontOpCurrent loads the rule while it still runs operation opID.
func relayFrontOpCurrent(s *State, key, opID string) (UserRule, bool) {
	rule, ok := LoadDoc[UserRule](s, "user_rules", key)
	return rule, ok && rule.FrontOp != nil && rule.FrontOp.ID == opID
}

// runRelayFrontOp is the worker of one front operation.
func (a *App) runRelayFrontOp(userID, key string, op RuleFrontOp, ssh executor.SSH) {
	a.relayWorkMu.Lock()
	if a.relayWorkClosed {
		a.relayWorkMu.Unlock()
		return
	}
	a.relayWorkWG.Add(1)
	a.relayWorkMu.Unlock()
	go func() {
		defer a.relayWorkWG.Done()
		ctx, cancel := context.WithTimeout(a.relayWorkCtx, time.Duration(relayFrontOpReadyMS)*time.Millisecond)
		err := a.relayFrontOpEntryReady(ctx, key, op)
		cancel()
		if err == nil {
			err = a.Store.Update(func(s *State) error {
				rule, ok := relayFrontOpCurrent(s, key, op.ID)
				if !ok {
					return errors.New("前置机部署已取消")
				}
				rule.FrontOp.DispatchedAt = time.Now().UnixMilli()
				return SaveDoc(s, "user_rules", key, rule)
			})
		}
		attempted := false
		var hop executor.Hop
		if err == nil {
			value, ok := relayFrontProvisioners.Load(a)
			if !ok {
				err = errors.New("前置执行服务未配置")
			} else {
				attempted = true
				var udp bool
				_ = a.Store.View(func(s *State) error {
					rule, _ := LoadDoc[UserRule](s, "user_rules", key)
					udp = rule.UDP == "pending" || rule.UDP == "on"
					return nil
				})
				hop, err = value.(frontProvisioner)(a.relayWorkCtx, userID, ssh, op.TargetHost, op.TargetPort, udp)
			}
		}
		ssh = ssh.WithoutSecrets()
		if err == nil && (hop.FromHost != op.FrontHost || hop.FromPort < 1 || hop.FromPort > 65535 || hop.ToHost != op.TargetHost || hop.ToPort != op.TargetPort) {
			err = errors.New("前置机结果与此线路不匹配")
		}
		if err == nil {
			err = a.commitRelayFrontOp(key, op, hop)
		}
		if err != nil {
			_ = a.Store.Update(func(s *State) error {
				rule, ok := relayFrontOpCurrent(s, key, op.ID)
				if !ok {
					return nil
				}
				notice := "front_failed"
				if attempted {
					notice = "check_customer_vps"
				}
				relayAbandonFrontOp(&rule, notice)
				return SaveDoc(s, "user_rules", key, rule)
			})
		}
	}()
}

// relayFrontOpEntryReady waits until the entry runs the ACL admitting the new
// front, so the front can reach the entry port.
func (a *App) relayFrontOpEntryReady(ctx context.Context, key string, op RuleFrontOp) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		ready := false
		err := a.Store.View(func(s *State) error {
			rule, ok := relayFrontOpCurrent(s, key, op.ID)
			if !ok || rule.State == "revoking" || len(rule.Segments) == 0 {
				return errors.New("前置机部署已取消")
			}
			entry := rule.Segments[0]
			ready = relaySegmentReady(s, entry, time.Now().UnixMilli()) && relaySourcesCover(entry.Runtime.AllowedSources, []string{op.FrontHost})
			return nil
		})
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("等待入口放行前置机超时")
		case <-ticker.C:
		}
	}
}

// commitRelayFrontOp points the rule at its deployed front.
func (a *App) commitRelayFrontOp(key string, op RuleFrontOp, hop executor.Hop) error {
	return a.Store.Update(func(s *State) error {
		rule, ok := relayFrontOpCurrent(s, key, op.ID)
		if !ok {
			return errors.New("前置机部署已取消")
		}
		now := time.Now().UnixMilli()
		route, routeOK := LoadDoc[Route](s, "routes", rule.RouteID)
		if !routeOK || !route.Enabled || rule.State == "revoking" || relayRecoveryRequired(s, rule) || !relayEntitled(s.Users[rule.UserID], now) || !userCanUseRoute(s.Users[rule.UserID], route) {
			return errors.New("front authorization changed")
		}
		if rule.SealedConfig == "" {
			return errors.New("此线路没有可更新的配置")
		}
		sealed, err := a.relayResealConfig(rule.SealedConfig, hop.FromHost, hop.FromPort, rule.UDP == "on" && hop.UDP)
		if err != nil {
			return err
		}
		rule.SealedConfig = sealed
		rule.HasFront, rule.FrontHost, rule.FrontUDP, rule.FrontStatus = true, op.FrontHost, hop.UDP, "ready"
		if task := rule.FrontOp.TaskID; task != "" {
			// The new front's task, as ProvisionFront recorded it: cleaning
			// the old front no longer revokes the rule (tasks.go), cleaning
			// this one does.
			rule.FrontTaskID = task
		}
		rule.FrontTargetHost, rule.FrontTargetPort = op.TargetHost, op.TargetPort
		rule.EntryAddress, rule.EntryPort, rule.EntryAddressUpdatedAt = hop.FromHost, hop.FromPort, now
		rule.FrontReprovisionNeeded = false
		entry := &rule.Segments[0]
		sources := relayFrontAllowedSources(op.FrontHost, route.AllowAnyFrontSource)
		if !relaySameSources(entry.Runtime.AllowedSources, sources) {
			entry.Runtime.AllowedSources = sources
			entry.FrontSourcesPending = true
			if rule.State == "active" {
				rule.State = "pending"
			}
		}
		rule.FrontOp = nil
		rule.FrontOpNotice = op.Kind + "_done"
		return SaveDoc(s, "user_rules", key, rule)
	})
}

// relayAbandonFrontOp ends a front operation without its front: the entry
// admits what it did before and the rule keeps running as it was.
func relayAbandonFrontOp(rule *UserRule, notice string) {
	op := rule.FrontOp
	if op == nil {
		return
	}
	if rule.State != "revoking" && len(rule.Segments) > 0 {
		entry := &rule.Segments[0]
		if !relaySameSources(entry.Runtime.AllowedSources, op.PrevAllowedSources) {
			entry.Runtime.AllowedSources = slices.Clone(op.PrevAllowedSources)
			if entry.Runtime.AllowedSources == nil {
				entry.Runtime.AllowedSources = []string{}
			}
			entry.FrontSourcesPending = true
			if rule.State == "active" {
				rule.State = "pending"
			}
		}
	}
	rule.FrontOp = nil
	rule.FrontOpNotice = op.Kind + "_" + notice
}

// relayExpireFrontOp abandons an operation whose worker is gone: one never
// dispatched within relayFrontOpDispatchMS, or one dispatched whose task
// cannot still be running. A dispatched front may have been deployed by an
// executor meanwhile, so the member is asked to check their VPS.
func relayExpireFrontOp(rule *UserRule, now int64) {
	op := rule.FrontOp
	if op == nil {
		return
	}
	if rule.State == "revoking" {
		rule.FrontOp = nil
		return
	}
	switch {
	case op.DispatchedAt == 0 && now > op.StartedAt+relayFrontOpDispatchMS:
		relayAbandonFrontOp(rule, "front_failed")
	case op.DispatchedAt > 0 && now > op.DispatchedAt+relayFrontOpTaskMS:
		relayAbandonFrontOp(rule, "check_customer_vps")
	}
}
