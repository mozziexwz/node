package control

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mozziexwz/node/internal/relayruntime"
)

// Administrator controls of a rule's topology change, and the worker that
// checks a new exit before traffic moves to it.

// relayMigrationAction handles POST /api/admin/user-rules/{id}/<action>:
//
//   - cancel-migration: before the cutover, prepared segments leave and kept
//     ones widened for the change return to their original sources;
//   - force-cutover: cut over without a passing exit check, once every
//     prepared segment runs;
//   - end-grace: a replaced entry stops serving now instead of at the end of
//     its grace period;
//   - force-retire: revoke every leaving segment and narrow every widened one
//     now, without waiting for upstreams that may never confirm (an offline
//     node); traffic still sent to them is lost.
func (a *App) relayMigrationAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, err := a.Admin(r)
		if err != nil {
			commerceError(w, 403, err)
			return
		}
		message := ""
		err = a.Store.Update(func(s *State) error {
			key, rule, ok := relayRequestRule(s, r, admin, true)
			if !ok {
				return errors.New("规则不存在")
			}
			if relayRecoveryRequired(s, rule) {
				return errors.New("规则正在恢复核对，请先完成核对")
			}
			now := time.Now().UnixMilli()
			m := rule.Migration
			switch action {
			case "cancel-migration":
				if m == nil {
					return errors.New("此规则没有进行中的节点切换")
				}
				if m.Stage == "tightening_acl" {
					return errors.New("已完成切流，不能取消；保留节点的来源白名单将在上游确认后自动收紧，或使用「强制完成退场」")
				}
				relayAbandonMigration(&rule, now, "cancelled", true)
				message = "已取消切换，新准备的节点段将撤销，已放宽的白名单恢复原状。此规则保持原节点，再次保存该线路会重新发起切换"
				if !m.ACLRestoreRecorded {
					message = "已取消旧版切换。缺少完整的原始白名单记录，请管理员核对来源设置。再次保存线路可重新发起切换"
				}
			case "force-cutover":
				if m == nil || m.Stage != "preparing_downstream" && m.Stage != "verifying_new_exit" {
					return errors.New("此规则没有等待切流的节点切换")
				}
				m.ExitProbeVerified, m.Stalled, m.ProbeMessage = true, false, ""
				m.DeadlineAt = now + m.deadlineSpan()
				message = "已跳过新出口连通检查；新节点段全部就绪后立即切流"
			case "end-grace":
				ended := 0
				for i := range rule.RetiringSegments {
					if rule.RetiringSegments[i].GraceUntil > now {
						rule.RetiringSegments[i].GraceUntil = now
						ended++
					}
				}
				if ended == 0 {
					return errors.New("此规则没有处于过渡期的旧入口")
				}
				message = "已结束双入口过渡；旧入口将撤销，使用旧配置的客户端需重新下载"
			case "force-retire":
				if len(rule.RetiringSegments) == 0 && (m == nil || m.Stage != "tightening_acl") {
					return errors.New("此规则没有等待退场或收紧的节点段")
				}
				for i := range rule.RetiringSegments {
					rule.RetiringSegments[i].ForceRevoke = true
				}
				if m != nil && m.Stage == "tightening_acl" {
					for _, hold := range m.ACLHolds {
						if seg := relayRuleFindSegment(&rule, hold.Target); seg != nil && !relaySameSources(seg.Runtime.AllowedSources, hold.FinalSources) {
							seg.Runtime.AllowedSources = slices.Clone(hold.FinalSources)
							seg.FrontSourcesPending = true
						}
					}
					rule.Migration = nil
					if rule.State == "active" {
						rule.State = "pending"
					}
				}
				message = "已强制退场：旧节点段立即撤销，白名单立即收紧"
			default:
				return errors.New("未知操作")
			}
			if err := SaveDoc(s, "user_rules", key, rule); err != nil {
				return err
			}
			return commerceAudit(s, admin.ID, "relay_rule.migration."+action, rule.ID)
		})
		if err != nil {
			commerceError(w, 409, err)
			return
		}
		WriteJSON(w, 200, map[string]any{"ok": true, "message": message})
	}
}

// relayMigrationProbes runs one exit check at a time per migration. Results
// live only in memory: after a restart the check simply runs again.
type relayMigrationProbes struct {
	mu      sync.Mutex
	running map[string]bool
}

func (p *relayMigrationProbes) claim(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running == nil {
		p.running = map[string]bool{}
	}
	if p.running[id] {
		return false
	}
	p.running[id] = true
	return true
}

func (p *relayMigrationProbes) release(id string) {
	p.mu.Lock()
	delete(p.running, id)
	p.mu.Unlock()
}

var relayMigrationProbeSet sync.Map // *App → *relayMigrationProbes

func (a *App) migrationProbes() *relayMigrationProbes {
	value, _ := relayMigrationProbeSet.LoadOrStore(a, &relayMigrationProbes{})
	return value.(*relayMigrationProbes)
}

// relayCheckMigrationExits starts the exit check of every migration waiting
// for one. A passing check lets the cutover proceed; a failing one counts
// toward stalling; an unavailable or lost one is retried.
func (a *App) relayCheckMigrationExits(ctx context.Context) {
	type pendingProbe struct {
		key, migrationID, agentID, deployID, target string
	}
	var pending []pendingProbe
	now := time.Now().UnixMilli()
	_ = a.Store.View(func(s *State) error {
		for _, rule := range ListDocs[UserRule](s, "user_rules") {
			m := rule.Migration
			if m == nil || m.Stage != "verifying_new_exit" || m.ExitProbeVerified || m.ProbeFailures >= relayProbeFailureLimit {
				continue
			}
			seg, target, ok := relayMigrationNeedsProbe(s, rule, now)
			if !ok || !relaySegmentReady(s, seg, now) {
				continue
			}
			pending = append(pending, pendingProbe{rule.UserID + ":" + rule.RouteID, m.ID, seg.AgentID, seg.DeployID, target})
		}
		return nil
	})
	probes := a.migrationProbes()
	for _, p := range pending {
		if !probes.claim(p.migrationID) {
			continue
		}
		job, err := a.relayDiagnostics.beginLimited("migrate:"+p.migrationID, p.deployID, p.agentID, p.target, relayProbeSlots)
		if err != nil {
			probes.release(p.migrationID)
			continue
		}
		a.relayWorkMu.Lock()
		if a.relayWorkClosed {
			a.relayWorkMu.Unlock()
			a.relayDiagnostics.end(job.id)
			probes.release(p.migrationID)
			return
		}
		a.relayWorkWG.Add(1)
		a.relayWorkMu.Unlock()
		go func(p pendingProbe, job *relayDiagnosticJob) {
			defer a.relayWorkWG.Done()
			defer probes.release(p.migrationID)
			defer a.relayDiagnostics.end(job.id)
			timer := time.NewTimer(time.Until(job.expires))
			defer timer.Stop()
			var report relayruntime.TargetProbeResult
			select {
			case report = <-job.result:
			case <-timer.C:
				return
			case <-ctx.Done():
				return
			}
			if report.Status != "success" && report.Status != "failed" {
				return // unavailable: try again
			}
			_ = a.Store.Update(func(s *State) error {
				rule, ok := LoadDoc[UserRule](s, "user_rules", p.key)
				if !ok || rule.Migration == nil || rule.Migration.ID != p.migrationID || rule.Migration.Stage != "verifying_new_exit" {
					return nil
				}
				if report.Status == "success" {
					// One exit of the pool passed; the others are checked next.
					if ref := (SegmentRef{AgentID: p.agentID, DeployID: p.deployID}); !slices.Contains(rule.Migration.VerifiedExits, ref) {
						rule.Migration.VerifiedExits = append(rule.Migration.VerifiedExits, ref)
					}
					rule.Migration.ProbeMessage = ""
				} else {
					rule.Migration.ProbeFailures++
					rule.Migration.ProbeMessage = "新出口无法连通用户目标"
				}
				return SaveDoc(s, "user_rules", p.key, rule)
			})
		}(p, job)
	}
}
