package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
	"github.com/mozziexwz/node/internal/buildinfo"
)

const (
	// AgentUpgradeCapability is advertised only when the local root updater
	// socket is present on this host.
	AgentUpgradeCapability         = "agent_upgrade_v1"
	AgentUpgradeHeader             = "X-MSBOOST-Executor-Upgrade"
	PanelAgentUpgradeHeader        = "X-MSBOOST-Agent-Upgrade"
	PanelAgentUpgradePendingHeader = "X-MSBOOST-Agent-Upgrade-Pending"

	// DefaultUpgradeDrainTimeout covers a 45-minute single job plus result delivery.
	DefaultUpgradeDrainTimeout = 60 * time.Minute

	idleUpgradeSyncInterval   = 60 * time.Second
	drainUpgradeSyncInterval  = 15 * time.Second
	activeUpgradeSyncInterval = 3 * time.Second
)

type upgradeSyncRequest struct {
	RunningVersion string               `json:"runningVersion"`
	ActiveTasks    int                  `json:"activeTasks,omitempty"`
	DrainState     string               `json:"drainState,omitempty"`
	ClaimInstall   bool                 `json:"claimInstall,omitempty"`
	RequestID      string               `json:"requestId,omitempty"`
	DrainTimeout   bool                 `json:"drainTimeout,omitempty"`
	TriggerError   string               `json:"triggerError,omitempty"`
	LocalStatus    *agentupdater.Status `json:"localStatus,omitempty"`
}

type upgradeSyncResponse struct {
	Command *struct {
		RequestID     string `json:"requestId"`
		TargetVersion string `json:"targetVersion"`
		State         string `json:"state"`
	} `json:"command,omitempty"`
	InstallApproved bool   `json:"installApproved,omitempty"`
	State           string `json:"state,omitempty"`
}

func (c *executorClient) updaterReady() bool {
	if c.updaterAvail != nil {
		return c.updaterAvail()
	}
	return agentupdater.Available(c.updaterSocket)
}

func (c *executorClient) readLocalUpgradeStatus() *agentupdater.Status {
	if c.updaterStatusPath == "" {
		return nil
	}
	st, err := agentupdater.ReadStatus(c.updaterStatusPath)
	if err != nil {
		return nil
	}
	return st
}

func localUpgradeStatusKey(st *agentupdater.Status) string {
	if st == nil {
		return ""
	}
	return fmt.Sprintf("%s:%s:%d", st.RequestID, st.State, st.UpdatedAt)
}

func waitUpgradeSignal(ctx context.Context, wake <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

func (c *executorClient) postUpgradeSync(ctx context.Context, payload upgradeSyncRequest) (upgradeSyncResponse, bool) {
	body, _ := json.Marshal(payload)
	resp, err := c.client.Do(c.request(ctx, http.MethodPost, "/api/executor/upgrade-sync", body))
	if err != nil {
		return upgradeSyncResponse{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		c.revoke()
		return upgradeSyncResponse{}, false
	}
	if resp.StatusCode != http.StatusOK {
		return upgradeSyncResponse{}, false
	}
	c.upgradePending.Store(resp.Header.Get(PanelAgentUpgradePendingHeader) == "1")
	var out upgradeSyncResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return upgradeSyncResponse{}, false
	}
	return out, true
}

func (c *executorClient) pendingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

func (c *executorClient) triggerLocalUpgrade(ctx context.Context, req agentupdater.TriggerRequest) error {
	if c.updaterTrigger != nil {
		resp, err := c.updaterTrigger(ctx, req)
		if err != nil {
			return err
		}
		if !resp.Accepted {
			return &agentupdater.TriggerRejectedError{Code: resp.ErrorCode, Message: resp.Message}
		}
		return nil
	}
	_, err := agentupdater.Trigger(ctx, c.updaterSocket, req)
	return err
}

// upgradeLoop coordinates panel-initiated executor upgrades with graceful task
// draining:
//   - When idle, syncs once at startup (to report any freshly written updater
//     status) and thereafter wakes immediately on X-MSBOOST-Agent-Upgrade-Pending
//     with a low-frequency 60s safety fallback.
//   - While draining, stops claiming new jobs, checks local active==0 every 1s,
//     syncs drain progress to control plane only on activeTasks change or every
//     15s, atomically claims install approval, and then triggers the local updater.
//   - Only a definite updater rejection (never connected or Accepted:false with
//     no local status for this requestId) reports trigger_failed and resumes
//     claiming. An uncertain trigger error (e.g. lost/corrupt reply after write)
//     keeps drainActive=true and idempotently queries/retries with the same
//     requestId until a confirmed outcome arrives.
func (c *executorClient) upgradeLoop(ctx context.Context) {
	var drainingReqID string
	var drainingTarget string
	var drainStarted time.Time
	lastDrainActive := -1
	var awaitingReqID string
	var awaitingTarget string
	var uncertainTrigger bool
	reportedStartup := false
	lastLocalKey := ""
	var lastPoll time.Time

	for ctx.Err() == nil {
		if !c.upgradePanelOK.Load() || !c.updaterReady() {
			if !waitUpgradeSignal(ctx, c.upgradeWake, 2*time.Second) {
				return
			}
			continue
		}

		localSt := c.readLocalUpgradeStatus()
		curLocalKey := localUpgradeStatusKey(localSt)

		// Case 1: Updater trigger was issued and we are awaiting restart or a
		// confirmed terminal outcome. Keep drainActive=true throughout.
		if awaitingReqID != "" {
			if localSt != nil && localSt.RequestID == awaitingReqID {
				uncertainTrigger = false
			} else if uncertainTrigger && awaitingTarget != "" {
				// Reply from the first trigger was lost/corrupted and no status
				// file exists yet for awaitingReqID: retry idempotently with the
				// exact same requestId before ever deciding it failed.
				retryErr := c.triggerLocalUpgrade(ctx, agentupdater.TriggerRequest{
					RequestID:      awaitingReqID,
					TargetVersion:  awaitingTarget,
					RunningVersion: buildinfo.Version,
				})
				localSt = c.readLocalUpgradeStatus()
				curLocalKey = localUpgradeStatusKey(localSt)
				if retryErr == nil {
					uncertainTrigger = false
				} else if localSt != nil && localSt.RequestID == awaitingReqID {
					uncertainTrigger = false
				} else if agentupdater.IsDefiniteTriggerRejection(retryErr) && agentupdater.TriggerRejectionCode(retryErr) != "updater_busy" {
					log.Printf("executor upgrade %s definitely rejected on idempotent retry: %v", awaitingReqID, retryErr)
					_, _ = c.postUpgradeSync(ctx, upgradeSyncRequest{
						RunningVersion: buildinfo.Version,
						RequestID:      awaitingReqID,
						TriggerError:   retryErr.Error(),
						LocalStatus:    localSt,
					})
					awaitingReqID, awaitingTarget, uncertainTrigger = "", "", false
					c.drainActive.Store(false)
					if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
						return
					}
					continue
				}
			}

			localFailed := localSt != nil && localSt.RequestID == awaitingReqID && localSt.State == agentupdater.StateFailed
			resp, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
				RunningVersion: buildinfo.Version,
				RequestID:      awaitingReqID,
				LocalStatus:    localSt,
			})
			if ok {
				reportedStartup = true
				lastLocalKey = curLocalKey
				lastPoll = time.Now()
			}
			if localFailed {
				log.Printf("executor upgrade %s failed before restart; resuming task claims", awaitingReqID)
				awaitingReqID, awaitingTarget, uncertainTrigger = "", "", false
				c.drainActive.Store(false)
				if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
					return
				}
				continue
			}
			if ok {
				switch resp.State {
				case "failed", "cancelled", "succeeded", "":
					log.Printf("executor upgrade %s reached terminal state %q while process still running; resuming task claims", awaitingReqID, resp.State)
					awaitingReqID, awaitingTarget, uncertainTrigger = "", "", false
					c.drainActive.Store(false)
				case "timeout_unknown", "installing", "downloading":
					// Keep drainActive=true so no jobs start while outcome is
					// still installing or unknown.
				}
			}
			if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
				return
			}
			continue
		}

		active := int(c.activeJobs.Load()) + c.pendingCount()

		// Case 2: Draining timed out while jobs are still active -> abort drain cleanly.
		if drainingReqID != "" && active > 0 && time.Since(drainStarted) >= c.drainTimeout {
			_, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
				RunningVersion: buildinfo.Version,
				ActiveTasks:    active,
				RequestID:      drainingReqID,
				DrainTimeout:   true,
				LocalStatus:    localSt,
			})
			if ok {
				lastLocalKey = curLocalKey
				lastPoll = time.Now()
			}
			drainingReqID, drainingTarget, lastDrainActive = "", "", -1
			c.drainActive.Store(false)
			if !waitUpgradeSignal(ctx, c.upgradeWake, 5*time.Second) {
				return
			}
			continue
		}

		// Case 3: Drained locally -> atomically claim install approval before
		// calling the local root updater.
		if drainingReqID != "" && active == 0 {
			claimResp, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
				RunningVersion: buildinfo.Version,
				RequestID:      drainingReqID,
				ClaimInstall:   true,
				LocalStatus:    localSt,
			})
			if !ok {
				if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
					return
				}
				continue
			}
			reportedStartup = true
			lastLocalKey = curLocalKey
			lastPoll = time.Now()
			if !claimResp.InstallApproved {
				switch claimResp.State {
				case "draining", "queued":
					// Control plane still sees an in-flight claimed task; stay
					// draining and retry claimInstall shortly.
				case "timeout_unknown":
					awaitingReqID, awaitingTarget, uncertainTrigger = drainingReqID, drainingTarget, false
					drainingReqID, drainingTarget, lastDrainActive = "", "", -1
				default:
					// Cancelled or superseded before install started: resume work!
					drainingReqID, drainingTarget, lastDrainActive = "", "", -1
					c.drainActive.Store(false)
				}
				if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
					return
				}
				continue
			}
			reqID, targetVer := drainingReqID, drainingTarget
			err := c.triggerLocalUpgrade(ctx, agentupdater.TriggerRequest{
				RequestID:      reqID,
				TargetVersion:  targetVer,
				RunningVersion: buildinfo.Version,
			})
			if err != nil {
				postSt := c.readLocalUpgradeStatus()
				if agentupdater.IsDefiniteTriggerRejection(err) &&
					agentupdater.TriggerRejectionCode(err) != "updater_busy" &&
					(postSt == nil || postSt.RequestID != reqID) {
					log.Printf("executor upgrade trigger rejected (%s): %v", reqID, err)
					_, _ = c.postUpgradeSync(ctx, upgradeSyncRequest{
						RunningVersion: buildinfo.Version,
						RequestID:      reqID,
						TriggerError:   err.Error(),
						LocalStatus:    postSt,
					})
					drainingReqID, drainingTarget, lastDrainActive = "", "", -1
					c.drainActive.Store(false)
				} else {
					// Uncertain outcome (lost/corrupt reply, updater_busy, or
					// status file already written): NEVER report trigger_failed
					// or resume claiming while the updater may be installing!
					log.Printf("executor upgrade trigger uncertain (%s), keeping drain pause and monitoring status: %v", reqID, err)
					awaitingReqID, awaitingTarget, uncertainTrigger = reqID, targetVer, true
					drainingReqID, drainingTarget, lastDrainActive = "", "", -1
				}
			} else {
				// Remember triggered requestId so if the updater fails before
				// restarting this process, we detect the failure and resume.
				awaitingReqID, awaitingTarget, uncertainTrigger = reqID, targetVer, false
				drainingReqID, drainingTarget, lastDrainActive = "", "", -1
			}
			if !waitUpgradeSignal(ctx, c.upgradeWake, activeUpgradeSyncInterval) {
				return
			}
			continue
		}

		// Case 4: Actively draining with active > 0. Check local active==0 every
		// 1s with zero network calls, and sync to control plane only when active
		// count changes or every 15s (to detect admin cancel without spamming DB).
		if drainingReqID != "" && active > 0 {
			if active != lastDrainActive || time.Since(lastPoll) >= drainUpgradeSyncInterval {
				resp, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
					RunningVersion: buildinfo.Version,
					ActiveTasks:    active,
					RequestID:      drainingReqID,
					DrainState:     "draining",
					LocalStatus:    localSt,
				})
				if ok {
					reportedStartup = true
					lastLocalKey = curLocalKey
					lastDrainActive = active
					lastPoll = time.Now()
					if resp.Command == nil {
						if resp.State == "timeout_unknown" {
							awaitingReqID, awaitingTarget, uncertainTrigger = drainingReqID, drainingTarget, false
							drainingReqID, drainingTarget, lastDrainActive = "", "", -1
						} else {
							drainingReqID, drainingTarget, lastDrainActive = "", "", -1
							c.drainActive.Store(false)
						}
						continue
					}
				}
			}
			if !waitUpgradeSignal(ctx, c.upgradeWake, time.Second) {
				return
			}
			continue
		}

		// Case 5: Idle.
		shouldSync := !reportedStartup ||
			c.upgradePending.Load() ||
			curLocalKey != lastLocalKey ||
			time.Since(lastPoll) >= idleUpgradeSyncInterval
		if !shouldSync {
			if !waitUpgradeSignal(ctx, c.upgradeWake, idleUpgradeSyncInterval) {
				return
			}
			continue
		}

		resp, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
			RunningVersion: buildinfo.Version,
			ActiveTasks:    active,
			LocalStatus:    localSt,
		})
		if ok {
			reportedStartup = true
			lastLocalKey = curLocalKey
			lastPoll = time.Now()
			if resp.Command != nil && resp.Command.RequestID != "" && resp.Command.TargetVersion != "" {
				alreadyDone := localSt != nil && localSt.RequestID == resp.Command.RequestID &&
					(localSt.State == agentupdater.StateInstalled || localSt.State == agentupdater.StateFailed)
				if !alreadyDone && resp.Command.TargetVersion != buildinfo.Version {
					drainingReqID = resp.Command.RequestID
					drainingTarget = resp.Command.TargetVersion
					drainStarted = time.Now()
					lastDrainActive = -1
					c.drainActive.Store(true)
					// Immediately loop to either report draining or claimInstall if idle.
					continue
				}
			}
		}

		wait := idleUpgradeSyncInterval
		if !reportedStartup || c.upgradePending.Load() {
			wait = activeUpgradeSyncInterval
		}
		if !waitUpgradeSignal(ctx, c.upgradeWake, wait) {
			return
		}
	}
}
