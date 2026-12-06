package control

import (
	"context"
	"encoding/json"
	"html"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Backup capacity needs a full encode of the state, so the overview never
// computes it per request: an hourly job caches the estimate and the page
// shows when it was taken.
type capacityEstimate struct {
	PackedBytes int    `json:"packedBytes"`
	Percent     int    `json:"percent"`
	Status      string `json:"status"`
	ComputedAt  int64  `json:"computedAt"`
}

type capacityCache struct {
	mu       sync.Mutex
	estimate capacityEstimate
}

// Alert tiers: 1 when the content budget warning starts, 2 at 90 MiB (90% of
// the hard limit). Only falling below 68 MiB resets, so a size hovering at a
// threshold does not send repeated mail.
const (
	capacityAlertSecond = 90 << 20
	capacityAlertReset  = 68 << 20
	capacityAlertKind   = "capacity_alert"
)

type capacityAlertState struct {
	Tier int `json:"tier"`
}

func capacityStatus(size int) string {
	switch {
	case size > backupMaxBytes:
		return "exceeded"
	case size >= backupContentBudget*9/10:
		return "warning"
	}
	return "normal"
}

// refreshCapacity estimates the packed backup size (including table-stored
// attachment bodies) and sends a tiered alert when it rises.
func (a *App) refreshCapacity(ctx context.Context) {
	size := 0
	err := a.Store.View(func(s *State) error {
		raw, err := json.Marshal(s)
		if err == nil {
			size = backupPackedBudget(len(raw) + attachmentTableBytes(s))
		}
		return err
	})
	if err != nil {
		slog.Warn("backup capacity estimate deferred", "error", err.Error())
		return
	}
	estimate := capacityEstimate{PackedBytes: size, Percent: size * 100 / backupContentBudget, Status: capacityStatus(size), ComputedAt: time.Now().UnixMilli()}
	a.capacity.mu.Lock()
	a.capacity.estimate = estimate
	a.capacity.mu.Unlock()
	a.capacityAlert(ctx, size, estimate.Status)
}

func (a *App) cachedCapacity() capacityEstimate {
	a.capacity.mu.Lock()
	defer a.capacity.mu.Unlock()
	return a.capacity.estimate
}

func (a *App) capacityAlert(ctx context.Context, size int, status string) {
	tier := 0
	if status != "normal" {
		tier = 1
	}
	if size >= capacityAlertSecond {
		tier = 2
	}
	type recipient struct{ id, email string }
	var recipients []recipient
	var config SMTPConfig
	send := false
	err := a.Store.Update(func(s *State) error {
		recipients, send = nil, false
		current, _ := LoadDoc[capacityAlertState](s, "capacity_alert", "default")
		if size < capacityAlertReset && current.Tier != 0 {
			return SaveDoc(s, "capacity_alert", "default", capacityAlertState{})
		}
		if tier <= current.Tier {
			return nil
		}
		// Nothing is recorded while mail cannot go out, so the alert is sent
		// once SMTP and an active administrator are available.
		if !smtpReady(s) {
			return nil
		}
		for _, u := range s.Users {
			if u.Role == "admin" && u.Status == "active" {
				recipients = append(recipients, recipient{u.ID, u.Email})
			}
		}
		if len(recipients) == 0 {
			return nil
		}
		config, _ = getSMTP(s)
		// The tier is recorded before sending so a failed send is not
		// retried hourly.
		if err := SaveDoc(s, "capacity_alert", "default", capacityAlertState{Tier: tier}); err != nil {
			return err
		}
		send = true
		return nil
	})
	if err != nil {
		// Without a recorded tier the next hourly check would mail again.
		slog.Warn("backup capacity alert not recorded; not sending", "error", err.Error())
		return
	}
	if !send {
		return
	}
	level := "已超过可恢复备份内容预算的 90%"
	if tier == 2 {
		level = "已达到 100 MiB 备份硬上限的 90%"
	}
	body := "MSBOOST 可恢复备份容量" + level + "（约 " + mib(size) + "）。请清理无用附件和记录；完整加密备份仍有 100 MiB 硬上限，附件已拆表后业务记录增长仍需关注，长期请推进关系表迁移。登录后台“备份与恢复”查看容量。"
	msg := EmailMessage{Subject: "MSBOOST 备份容量提醒", TextBody: body, HTMLBody: "<p>" + html.EscapeString(body) + "</p>"}
	for _, to := range recipients {
		sendCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.deliverEmail(sendCtx, config, to.email, msg)
		cancel()
		a.logEmail(capacityAlertKind, to.id, to.email, msg.Subject, err)
	}
}

func mib(size int) string {
	return strings.TrimRight(strings.TrimRight(formatFixed(float64(size)/(1<<20), 1), "0"), ".") + " MiB"
}

func formatFixed(v float64, digits int) string {
	scale := 1.0
	for i := 0; i < digits; i++ {
		scale *= 10
	}
	n := int64(v*scale + 0.5)
	whole, frac := n/int64(scale), n%int64(scale)
	out := itoa64(whole)
	if digits > 0 {
		f := itoa64(frac)
		for len(f) < digits {
			f = "0" + f
		}
		out += "." + f
	}
	return out
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// overviewStats adds the operating figures the admin home page shows; all
// fields are additions to the older response.
func (a *App) overviewStats(s *State, out map[string]any, now time.Time) {
	nowMS := now.UnixMilli()
	active := 0
	for _, u := range s.Users {
		if u.Role != "admin" && u.Status == "active" && u.ExpiresAt > nowMS {
			active++
		}
	}
	out["activeMembers"] = active
	review, refunding := 0, 0
	monthOrders, monthCents := 0, int64(0)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).UnixMilli()
	for _, o := range ListDocs[Order](s, "orders") {
		switch o.State {
		case "paid_review":
			review++
		case "refund_pending":
			refunding++
		case "paid":
			// Refunded orders are not completed redemptions.
			if o.PaidAt >= monthStart {
				monthOrders++
				monthCents += o.AmountCents
			}
		}
	}
	out["paidReviewOrders"], out["refundPendingOrders"], out["openPaymentConflicts"] = review, refunding, openPaymentConflicts(s)
	out["monthPaidOrders"], out["monthPaidCents"] = monthOrders, monthCents
	open, unread := 0, 0
	for _, ticket := range ListDocs[Ticket](s, "tickets") {
		if ticket.Status != "closed" {
			open++
		}
		if ticketUnreadCount(ticket, true) > 0 {
			unread++
		}
	}
	out["openTickets"], out["unreadTickets"] = open, unread
	agents, onlineAgents := 0, 0
	abnormalAgents, offlineAgents, degradedAgents, recoveryAgents, firewallPendingAgents := 0, 0, 0, 0, 0
	firewallPendingByAgent := map[string]bool{}
	for _, rule := range ListDocs[UserRule](s, "user_rules") {
		if rule.State != "active" && rule.State != "pending" && rule.State != "awaiting_front" {
			continue
		}
		for _, seg := range relayRuleAllSegments(rule) {
			if seg.FirewallStatus == "error" || seg.FirewallStatus == "pending" {
				firewallPendingByAgent[seg.AgentID] = true
			}
		}
	}
	for _, agent := range ListDocs[RelayAgent](s, "relay_agents") {
		if agent.Archived {
			continue
		}
		agents++
		online := agent.LastSeen > nowMS-relayLeaseMS
		if online {
			onlineAgents++
		}
		abnormal := false
		if agent.Enabled && !online {
			offlineAgents++
			abnormal = true
		}
		if agent.AccountingDegraded {
			degradedAgents++
			abnormal = true
		}
		if relayAgentRecoveryRequired(s, agent) {
			recoveryAgents++
			abnormal = true
		}
		if online && firewallPendingByAgent[agent.ID] {
			firewallPendingAgents++
			abnormal = true
		}
		if abnormal {
			abnormalAgents++
		}
	}
	legacyBillingTunnels := 0
	for _, count := range relayLegacyBillingCountsByRoute(s, ListDocs[Route](s, "routes")) {
		if count > 0 {
			legacyBillingTunnels++
		}
	}
	executors, onlineExecutors := 0, 0
	for _, record := range ListDocs[ExecutorRecord](s, "executors") {
		executors++
		if executorOnline(record, now) {
			onlineExecutors++
		}
	}
	out["totalAgents"], out["onlineAgents"], out["totalExecutors"], out["onlineExecutors"] = agents, onlineAgents, executors, onlineExecutors
	out["abnormalAgents"] = abnormalAgents
	out["offlineAgents"] = offlineAgents
	out["degradedAgents"] = degradedAgents
	out["recoveryAgents"] = recoveryAgents
	out["firewallPendingAgents"] = firewallPendingAgents
	out["legacyBillingTunnels"] = legacyBillingTunnels
	estimate := a.cachedCapacity()
	if estimate.ComputedAt > 0 {
		out["backupUsedPercent"], out["backupStatus"], out["backupEstimatedAt"], out["backupEstimatedBytes"] = estimate.Percent, estimate.Status, estimate.ComputedAt, estimate.PackedBytes
	}
}
