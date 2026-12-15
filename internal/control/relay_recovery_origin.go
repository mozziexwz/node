package control

import (
	"crypto/hmac"
	"errors"

	"github.com/mozziexwz/node/internal/relayruntime"
)

var errOriginPending = errors.New("受管地址尚未核对，请用支持地址回执的本机恢复工具重试原计划并确认回执")

func originMatchesPlan(p relayRecoveryPrepared, plan relayruntime.V2RecoveryPlan) bool {
	return plan.ExpectedServerURL == plan.ServerURL || hmac.Equal([]byte(p.OriginReceipt), []byte(plan.OriginReceipt()))
}

// Inspect the original sealed plan even for pre-upgrade pending recoveries.
// A missing field alone cannot establish that this was a same-origin move.
func (a *App) recoveryOriginReady(p relayRecoveryPrepared) bool {
	if p.PlanID == "" {
		return false
	}
	raw, e := a.Open(p.SealedPlan)
	var plan relayruntime.V2RecoveryPlan
	return e == nil && backupPauseDecode(raw, &plan) && plan.AgentID == p.AgentID && plan.PlanID == p.PlanID && plan.RecoveryID == p.RecoveryID && plan.PlanSequence == p.PlanSequence && plan.ServerURL == a.Config.PublicURL && originMatchesPlan(p, plan)
}

func (a *App) confirmRecoveryOrigin(r relayruntime.V2RecoveryResult) error {
	if r.AgentID == "" || r.OriginReceipt == "" {
		return errOriginPending
	}
	return a.Store.Update(func(s *State) error {
		p, ok := LoadDoc[relayRecoveryPrepared](s, "relay_v2_recovery_prepared", r.AgentID)
		if !ok || !boolSetting(s, "maintenance") || backupOperationPending(s) || p.FinalizedAt != 0 || p.AgentID != r.AgentID || p.PlanID != r.PlanID || p.RecoveryID != r.RecoveryID || p.PlanSequence != r.PlanSequence {
			return errRelayRecovery
		}
		raw, e := a.Open(p.SealedPlan)
		var plan relayruntime.V2RecoveryPlan
		agent, exists := LoadDoc[RelayAgent](s, "relay_agents", r.AgentID)
		control, _ := LoadDoc[RelayV2Control](s, "relay_v2_control", "default")
		if !exists || e != nil || !backupPauseDecode(raw, &plan) || plan.AgentID != r.AgentID || plan.RecoveryID != r.RecoveryID || plan.PlanID != r.PlanID || plan.PlanSequence != r.PlanSequence || plan.ServerURL != a.Config.PublicURL || plan.ControlEpoch != control.Epoch || commerceHash(plan.Token) != agent.TokenHash || !hmac.Equal([]byte(r.OriginReceipt), []byte(plan.OriginReceipt())) {
			return errOriginPending
		}
		if p.OriginReceipt == r.OriginReceipt {
			return nil
		}
		p.OriginReceipt = r.OriginReceipt
		return SaveDoc(s, "relay_v2_recovery_prepared", p.AgentID, p)
	})
}
