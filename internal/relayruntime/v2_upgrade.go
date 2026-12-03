package relayruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
)

const (
	// AgentUpgradeCapability is advertised only when the local root updater
	// socket is present on this host.
	AgentUpgradeCapability         = "agent_upgrade_v1"
	PanelAgentUpgradeHeader        = "X-MSBOOST-Agent-Upgrade"
	PanelAgentUpgradePendingHeader = "X-MSBOOST-Agent-Upgrade-Pending"

	relayIdleUpgradeSyncInterval   = 60 * time.Second
	relayActiveUpgradeSyncInterval = 5 * time.Second
)

type relayUpgradeSyncRequest struct {
	AgentID        string               `json:"agentId"`
	InstanceID     string               `json:"instanceId"`
	RunningVersion string               `json:"runningVersion"`
	ClaimInstall   bool                 `json:"claimInstall,omitempty"`
	RequestID      string               `json:"requestId,omitempty"`
	TriggerError   string               `json:"triggerError,omitempty"`
	LocalStatus    *agentupdater.Status `json:"localStatus,omitempty"`
}

type relayUpgradeSyncResponse struct {
	Command *struct {
		RequestID     string `json:"requestId"`
		TargetVersion string `json:"targetVersion"`
		State         string `json:"state"`
	} `json:"command,omitempty"`
	InstallApproved bool   `json:"installApproved,omitempty"`
	State           string `json:"state,omitempty"`
	Pending         bool   `json:"-"`
}

func (s *runtimeState) updaterReady() bool {
	return agentupdater.Available(s.cfg.UpdaterSocket)
}

func relayLocalStatusKey(st *agentupdater.Status) string {
	if st == nil {
		return ""
	}
	return fmt.Sprintf("%s:%s:%d", st.RequestID, st.State, st.UpdatedAt)
}

func waitRelayUpgradeWake(ctx context.Context, wake <-chan struct{}, d time.Duration) bool {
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

func callV2UpgradeSync(ctx context.Context, cfg Config, token string, reqBody relayUpgradeSyncRequest) (relayUpgradeSyncResponse, bool) {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return relayUpgradeSyncResponse{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.ServerURL, "/")+"/api/relay-agent/v2/upgrade-sync", bytes.NewReader(raw))
	if err != nil {
		return relayUpgradeSyncResponse{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-MSBOOST-Agent-Version", cfg.Version)
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return relayUpgradeSyncResponse{}, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return relayUpgradeSyncResponse{}, false
	}
	var out relayUpgradeSyncResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&out); err != nil {
		return relayUpgradeSyncResponse{}, false
	}
	out.Pending = res.Header.Get(PanelAgentUpgradePendingHeader) == "1"
	return out, true
}

func (s *runtimeState) runV2UpgradeLoop(ctx context.Context, instanceID string) {
	awaitingReqID := ""
	awaitingTarget := ""
	uncertainTrigger := false
	pendingErrReqID := ""
	pendingErrMsg := ""
	reportedStartup := false
	lastLocalKey := ""
	var lastPoll time.Time

	for ctx.Err() == nil {
		s.mu.Lock()
		wake := s.v2.upgradeWake
		supported := s.v2.upgradePanelSupported
		pending := s.v2.upgradePending
		agentID := s.v2.disk.AgentID
		frozen := s.v2.disk.RecoveryRequired || s.v2.cacheOnly
		degraded := s.v2AccountingDegradedLocked()
		cfg, token := s.cfg, s.v2.token
		s.mu.Unlock()

		if !supported || agentID == "" || !s.updaterReady() {
			if !waitRelayUpgradeWake(ctx, wake, relayActiveUpgradeSyncInterval) {
				return
			}
			continue
		}

		readLocal := func() *agentupdater.Status {
			if cfg.UpdaterStatusPath == "" {
				return nil
			}
			if st, err := agentupdater.ReadStatus(cfg.UpdaterStatusPath); err == nil {
				return st
			}
			return nil
		}
		localSt := readLocal()
		curLocalKey := relayLocalStatusKey(localSt)

		// Deliver any unacknowledged definite TriggerError until panel confirms.
		if pendingErrReqID != "" {
			if localSt != nil && localSt.RequestID == pendingErrReqID &&
				(localSt.State == agentupdater.StateDownloading || localSt.State == agentupdater.StateInstalling || localSt.State == agentupdater.StateInstalled) {
				pendingErrReqID, pendingErrMsg = "", ""
			} else {
				_, ok := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
					AgentID:        agentID,
					InstanceID:     instanceID,
					RunningVersion: cfg.Version,
					RequestID:      pendingErrReqID,
					TriggerError:   pendingErrMsg,
					LocalStatus:    localSt,
				})
				if ok {
					reportedStartup = true
					lastLocalKey = curLocalKey
					lastPoll = time.Now()
					pendingErrReqID, pendingErrMsg = "", ""
				} else {
					if !waitRelayUpgradeWake(ctx, wake, relayActiveUpgradeSyncInterval) {
						return
					}
					continue
				}
			}
		}

		if awaitingReqID != "" && localSt != nil && localSt.RequestID == awaitingReqID {
			uncertainTrigger = false
		}

		// Avoid extra control-plane traffic when completely idle: sync once at
		// startup (to report any freshly completed/failed local status), whenever
		// v2/sync signals X-MSBOOST-Agent-Upgrade-Pending: 1, while awaiting an
		// active upgrade result, whenever local status changes, or on a 60s
		// safety fallback.
		shouldSync := !reportedStartup ||
			pending ||
			awaitingReqID != "" ||
			curLocalKey != lastLocalKey ||
			time.Since(lastPoll) >= relayIdleUpgradeSyncInterval
		if !shouldSync {
			if !waitRelayUpgradeWake(ctx, wake, relayIdleUpgradeSyncInterval) {
				return
			}
			continue
		}

		// ALWAYS query the control plane BEFORE any uncertain-trigger retry.
		// Passing ClaimInstall: uncertainTrigger asks the panel to re-confirm
		// install authority (returns InstallApproved=false if timeout_unknown).
		reclaim := awaitingReqID != "" && uncertainTrigger && !frozen && !degraded
		resp, ok := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
			AgentID:        agentID,
			InstanceID:     instanceID,
			RunningVersion: cfg.Version,
			RequestID:      awaitingReqID,
			ClaimInstall:   reclaim,
			LocalStatus:    localSt,
		})
		if ok {
			reportedStartup = true
			lastLocalKey = curLocalKey
			lastPoll = time.Now()
			s.mu.Lock()
			s.v2.upgradePending = resp.Pending
			s.mu.Unlock()
			pending = resp.Pending
			if awaitingReqID != "" {
				localFailed := localSt != nil && localSt.RequestID == awaitingReqID && localSt.State == agentupdater.StateFailed
				switch {
				case localFailed || resp.State == "failed" || resp.State == "cancelled" || resp.State == "succeeded" || resp.State == "":
					awaitingReqID, awaitingTarget, uncertainTrigger = "", "", false
				case resp.State == "timeout_unknown":
					// Panel entered timeout_unknown: stop retrying updater, keep
					// reporting status until resolved.
					uncertainTrigger = false
				case (resp.State == "installing" || resp.State == "downloading") && uncertainTrigger && resp.InstallApproved && awaitingTarget != "" && !frozen && !degraded && (localSt == nil || localSt.RequestID != awaitingReqID):
					_, retryErr := agentupdater.Trigger(ctx, cfg.UpdaterSocket, agentupdater.TriggerRequest{
						RequestID:      awaitingReqID,
						TargetVersion:  awaitingTarget,
						RunningVersion: cfg.Version,
					})
					postSt := readLocal()
					if retryErr == nil || (postSt != nil && postSt.RequestID == awaitingReqID) {
						uncertainTrigger = false
					} else if agentupdater.IsDefiniteTriggerRejection(retryErr) && agentupdater.TriggerRejectionCode(retryErr) != "updater_busy" {
						log.Printf("relay upgrade %s definitely rejected on idempotent retry: %v", awaitingReqID, retryErr)
						reqID := awaitingReqID
						awaitingReqID, awaitingTarget, uncertainTrigger = "", "", false
						if _, repOK := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
							AgentID:        agentID,
							InstanceID:     instanceID,
							RunningVersion: cfg.Version,
							RequestID:      reqID,
							TriggerError:   retryErr.Error(),
							LocalStatus:    postSt,
						}); !repOK {
							pendingErrReqID = reqID
							pendingErrMsg = retryErr.Error()
						}
					}
				}
			}
		}

		if ok && resp.Command != nil && !frozen && !degraded && pendingErrReqID == "" {
			cmd := resp.Command
			alreadyDone := localSt != nil && localSt.RequestID == cmd.RequestID &&
				(localSt.State == agentupdater.StateInstalled || localSt.State == agentupdater.StateFailed)
			if cmd.RequestID != "" && cmd.TargetVersion != "" && cmd.TargetVersion != cfg.Version && cmd.RequestID != awaitingReqID && !alreadyDone {
				// Atomically claim install authority before calling the local root updater.
				claimResp, claimOK := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
					AgentID:        agentID,
					InstanceID:     instanceID,
					RunningVersion: cfg.Version,
					RequestID:      cmd.RequestID,
					ClaimInstall:   true,
					LocalStatus:    localSt,
				})
				if claimOK && claimResp.InstallApproved {
					_, err := agentupdater.Trigger(ctx, cfg.UpdaterSocket, agentupdater.TriggerRequest{
						RequestID:      cmd.RequestID,
						TargetVersion:  cmd.TargetVersion,
						RunningVersion: cfg.Version,
					})
					if err != nil {
						postSt := readLocal()
						if agentupdater.IsDefiniteTriggerRejection(err) &&
							agentupdater.TriggerRejectionCode(err) != "updater_busy" &&
							(postSt == nil || postSt.RequestID != cmd.RequestID) {
							log.Printf("relay upgrade trigger rejected (%s): %v", cmd.RequestID, err)
							if _, repOK := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
								AgentID:        agentID,
								InstanceID:     instanceID,
								RunningVersion: cfg.Version,
								RequestID:      cmd.RequestID,
								TriggerError:   err.Error(),
								LocalStatus:    postSt,
							}); !repOK {
								pendingErrReqID = cmd.RequestID
								pendingErrMsg = err.Error()
							}
						} else {
							log.Printf("relay upgrade trigger uncertain (%s), keeping requestId for panel-gated retry: %v", cmd.RequestID, err)
							awaitingReqID, awaitingTarget, uncertainTrigger = cmd.RequestID, cmd.TargetVersion, true
						}
					} else {
						awaitingReqID, awaitingTarget, uncertainTrigger = cmd.RequestID, cmd.TargetVersion, false
					}
				}
			}
		}

		wait := relayIdleUpgradeSyncInterval
		if !reportedStartup || pending || awaitingReqID != "" || pendingErrReqID != "" {
			wait = relayActiveUpgradeSyncInterval
		}
		if !waitRelayUpgradeWake(ctx, wake, wait) {
			return
		}
	}
}
