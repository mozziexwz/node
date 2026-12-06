package control

import (
	"context"
	"errors"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

// ProvisionFront is an internal paid-route adapter, not a browser-callable action.
// The caller must check ownership and entitlement and revoke station rules on error.
// udp asks the front to forward UDP too, for a rule that will open UDP.
func (t *TaskService) ProvisionFront(ctx context.Context, userID string, ssh executor.SSH, targetHost string, targetPort int, udp bool) (executor.Hop, error) {
	var zero executor.Hop
	if err := executor.ValidateSSH(ssh); err != nil {
		return zero, err
	}
	if targetPort < 1 || targetPort > 65535 {
		return zero, errors.New("站内入口端口无效")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	now := time.Now()
	result := make(chan executor.Result, 1)
	job := Task{ID: ID(), UserID: userID, Kind: "front", Host: ssh.Host, State: "queued", Phase: "paid_front", Message: "等待配置此线路的客户前置机", CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}
	job.SSHPort, job.SSHFingerprint = ssh.Port, ssh.Fingerprint
	envelope := &taskEnvelope{Job: executor.Job{ID: job.ID, Lease: ID(), Request: executor.Request{Kind: "front", SSH: ssh, ForwardTarget: &executor.Target{Host: targetHost, Port: targetPort, UDP: udp}}, Deadline: now.Add(4 * time.Minute).UnixMilli()}, UserID: userID, QueuedAt: now, Result: result}
	t.mu.Lock()
	probed := t.confirmedProbe(userID, ssh)
	memoryBusy := t.envelopesBusyLocked(ssh.Host)
	t.mu.Unlock()
	err := t.app.Store.Update(func(s *State) error {
		if maintenance, _ := s.Settings["maintenance"].(bool); maintenance {
			return errors.New("系统维护中，暂停创建新的前置机任务")
		}
		u := s.Users[userID]
		if u == nil || u.Status != "active" || u.ExpiresAt <= now.UnixMilli() {
			return errors.New("权益已失效")
		}
		if !probed {
			return errors.New("请先检查并确认前置机的真实 SSH 指纹")
		}
		if memoryBusy || operationsBusy(s, ssh.Host) {
			return errors.New("该前置机已有未结束任务")
		}
		if !t.hasExecutorFor(s, envelope.Job.Request) {
			return t.executorUnavailable(s, envelope.Job.Request)
		}
		if err := trustSSH(s, userID, ssh); err != nil {
			return err
		}
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			if op := rule.FrontOp; op != nil && rule.UserID == userID && op.TaskID == "" && op.DispatchedAt > 0 && op.FrontHost == ssh.Host && op.TargetHost == targetHost && op.TargetPort == targetPort {
				// A front attached to or replacing one on a running rule: the
				// rule takes the task as its front task only once it succeeds.
				rule.FrontOp.TaskID = job.ID
				if err := SaveDoc(s, "user_rules", userID+":"+rule.RouteID, rule); err != nil {
					return err
				}
				continue
			}
			if frontTaskRule(s, rule, userID, ssh.Host, targetHost, targetPort) {
				rule.FrontTaskID, rule.FrontStatus = job.ID, "deploying"
				if err := SaveDoc(s, "user_rules", userID+":"+rule.RouteID, rule); err != nil {
					return err
				}
			}
		}
		if err := SaveDoc(s, "tasks", job.ID, job); err != nil {
			return err
		}
		return saveTaskOperation(s, envelope)
	})
	if err != nil {
		return zero, err
	}
	t.mu.Lock()
	t.envelopes[job.ID] = envelope
	t.mu.Unlock()
	select {
	case out := <-result:
		if out.State != "succeeded" || len(out.Hops) != 1 {
			d := executor.PublicDiagnostic(out.ErrorCode, out.Phase)
			return zero, errors.New(d.Message + "；" + d.NextStep)
		}
		h := out.Hops[0]
		if h.FromHost != ssh.Host || h.ToHost != targetHost || h.ToPort != targetPort || h.FromPort < 1 || h.FromPort > 65535 {
			return zero, errors.New("前置机结果与此线路不匹配")
		}
		return h, nil
	case <-ctx.Done():
		// The rule is revoked after this; an executor must not still pick
		// up the unclaimed job and deploy a front for it.
		t.withdrawUnclaimed(job.ID)
		return zero, errors.New("前置机任务超时，站内规则应撤销；请核实自备服务器状态后重试")
	}
}

// frontTaskRule says whether a rule awaits the front being provisioned. The
// front is sent to the entry address in its own family (relayFrontForward),
// which differs from the rule's entry for a domain or other-family entry; it
// matches on that too, so the rule records its front task and a failure
// points the member at their VPS.
func frontTaskRule(s *State, rule UserRule, userID, frontHost, targetHost string, targetPort int) bool {
	if rule.UserID != userID || rule.State != "awaiting_front" || rule.EntryPort != targetPort {
		return false
	}
	if rule.EntryAddress == targetHost {
		return true
	}
	route, ok := LoadDoc[Route](s, "routes", rule.RouteID)
	if !ok {
		return false
	}
	forward, err := relayFrontForward(s, route, rule.EntryAddress, frontHost)
	return err == nil && forward == targetHost
}
