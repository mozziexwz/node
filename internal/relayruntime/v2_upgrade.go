package relayruntime

import (
	"bytes"
	"context"
	"encoding/json"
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
	AgentUpgradeCapability  = "agent_upgrade_v1"
	PanelAgentUpgradeHeader = "X-MSBOOST-Agent-Upgrade"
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
}

func (s *runtimeState) updaterReady() bool {
	return agentupdater.Available(s.cfg.UpdaterSocket)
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
	return out, true
}

func (s *runtimeState) runV2UpgradeLoop(ctx context.Context, instanceID string) {
	triggered := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		if !s.updaterReady() {
			continue
		}
		s.mu.Lock()
		supported := s.v2.upgradePanelSupported
		agentID := s.v2.disk.AgentID
		frozen := s.v2.disk.RecoveryRequired || s.v2.cacheOnly
		degraded := s.v2AccountingDegradedLocked()
		cfg, token := s.cfg, s.v2.token
		s.mu.Unlock()
		if !supported || agentID == "" {
			continue
		}
		var localSt *agentupdater.Status
		if cfg.UpdaterStatusPath != "" {
			if st, err := agentupdater.ReadStatus(cfg.UpdaterStatusPath); err == nil {
				localSt = st
			}
		}
		resp, ok := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
			AgentID:        agentID,
			InstanceID:     instanceID,
			RunningVersion: cfg.Version,
			LocalStatus:    localSt,
		})
		if !ok || resp.Command == nil || frozen || degraded {
			continue
		}
		cmd := resp.Command
		if cmd.RequestID == "" || cmd.TargetVersion == "" || cmd.TargetVersion == cfg.Version || cmd.RequestID == triggered {
			continue
		}
		if localSt != nil && localSt.RequestID == cmd.RequestID &&
			(localSt.State == agentupdater.StateInstalled || localSt.State == agentupdater.StateFailed) {
			continue
		}
		// Atomically claim install authority before calling the local root updater.
		claimResp, ok := callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
			AgentID:        agentID,
			InstanceID:     instanceID,
			RunningVersion: cfg.Version,
			RequestID:      cmd.RequestID,
			ClaimInstall:   true,
			LocalStatus:    localSt,
		})
		if !ok || !claimResp.InstallApproved {
			continue
		}
		_, err := agentupdater.Trigger(ctx, cfg.UpdaterSocket, agentupdater.TriggerRequest{
			RequestID:      cmd.RequestID,
			TargetVersion:  cmd.TargetVersion,
			RunningVersion: cfg.Version,
		})
		if err != nil {
			log.Printf("relay upgrade trigger failed (%s): %v", cmd.RequestID, err)
			_, _ = callV2UpgradeSync(ctx, cfg, token, relayUpgradeSyncRequest{
				AgentID:        agentID,
				InstanceID:     instanceID,
				RunningVersion: cfg.Version,
				RequestID:      cmd.RequestID,
				TriggerError:   err.Error(),
			})
			continue
		}
		triggered = cmd.RequestID
	}
}
