package executor

import (
	"context"
	"encoding/json"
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
	AgentUpgradeCapability  = "agent_upgrade_v1"
	AgentUpgradeHeader      = "X-MSBOOST-Executor-Upgrade"
	PanelAgentUpgradeHeader = "X-MSBOOST-Agent-Upgrade"

	// DefaultUpgradeDrainTimeout covers a 45-minute single job plus result delivery.
	DefaultUpgradeDrainTimeout = 60 * time.Minute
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
		_, err := c.updaterTrigger(ctx, req)
		return err
	}
	_, err := agentupdater.Trigger(ctx, c.updaterSocket, req)
	return err
}

// upgradeLoop coordinates panel-initiated executor upgrades with graceful task
// draining: stop claiming new jobs, wait until all active slots and pending
// result deliveries drain (up to drainTimeout), atomically claim install
// approval from the control plane, and only then trigger the local updater.
func (c *executorClient) upgradeLoop(ctx context.Context) {
	var drainingReqID string
	var drainingTarget string
	var drainStarted time.Time
	reportedStartup := false

	for ctx.Err() == nil {
		if !c.upgradePanelOK.Load() || !c.updaterReady() {
			if !waitContext(ctx, 2*time.Second) {
				return
			}
			continue
		}

		localSt := c.readLocalUpgradeStatus()
		active := int(c.activeJobs.Load()) + c.pendingCount()
		req := upgradeSyncRequest{
			RunningVersion: buildinfo.Version,
			ActiveTasks:    active,
			LocalStatus:    localSt,
		}
		if drainingReqID != "" {
			req.RequestID = drainingReqID
			req.DrainState = "draining"
		}

		// If currently draining and drain timeout elapsed, abort drain cleanly.
		if drainingReqID != "" && active > 0 && time.Since(drainStarted) >= c.drainTimeout {
			req.DrainState = ""
			req.DrainTimeout = true
			_, _ = c.postUpgradeSync(ctx, req)
			drainingReqID, drainingTarget = "", ""
			c.drainActive.Store(false)
			if !waitContext(ctx, 5*time.Second) {
				return
			}
			continue
		}

		// If draining and all in-flight work + pending ACKs are done, atomically
		// claim install approval from the control plane before invoking updater.
		if drainingReqID != "" && active == 0 {
			claimResp, ok := c.postUpgradeSync(ctx, upgradeSyncRequest{
				RunningVersion: buildinfo.Version,
				RequestID:      drainingReqID,
				ClaimInstall:   true,
				LocalStatus:    localSt,
			})
			if !ok {
				if !waitContext(ctx, 3*time.Second) {
					return
				}
				continue
			}
			if !claimResp.InstallApproved {
				// Cancelled or superseded before install started: resume work!
				drainingReqID, drainingTarget = "", ""
				c.drainActive.Store(false)
				if !waitContext(ctx, 3*time.Second) {
					return
				}
				continue
			}
			err := c.triggerLocalUpgrade(ctx, agentupdater.TriggerRequest{
				RequestID:      drainingReqID,
				TargetVersion:  drainingTarget,
				RunningVersion: buildinfo.Version,
			})
			if err != nil {
				log.Printf("executor upgrade trigger failed (%s): %v", drainingReqID, err)
				_, _ = c.postUpgradeSync(ctx, upgradeSyncRequest{
					RunningVersion: buildinfo.Version,
					RequestID:      drainingReqID,
					TriggerError:   err.Error(),
				})
				drainingReqID, drainingTarget = "", ""
				c.drainActive.Store(false)
			} else {
				// Wait for systemd to restart us; keep draining so no new work starts.
				drainingReqID, drainingTarget = "", ""
			}
			if !waitContext(ctx, 3*time.Second) {
				return
			}
			continue
		}

		resp, ok := c.postUpgradeSync(ctx, req)
		if ok {
			reportedStartup = true
			if resp.Command != nil && resp.Command.RequestID != "" && resp.Command.TargetVersion != "" {
				alreadyDone := localSt != nil && localSt.RequestID == resp.Command.RequestID &&
					(localSt.State == agentupdater.StateInstalled || localSt.State == agentupdater.StateFailed)
				if !alreadyDone && resp.Command.TargetVersion != buildinfo.Version {
					if drainingReqID != resp.Command.RequestID {
						drainingReqID = resp.Command.RequestID
						drainingTarget = resp.Command.TargetVersion
						drainStarted = time.Now()
						c.drainActive.Store(true)
						// Immediately loop to either report draining or claimInstall if idle.
						continue
					}
				}
			} else if drainingReqID != "" {
				// Command was cancelled or cleared on control plane.
				drainingReqID, drainingTarget = "", ""
				c.drainActive.Store(false)
			}
		}

		wait := 15 * time.Second
		if drainingReqID != "" || !reportedStartup {
			wait = 3 * time.Second
		}
		if !waitContext(ctx, wait) {
			return
		}
	}
}
