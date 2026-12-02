package executor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
)

type blockingProbeRemote struct {
	release <-chan struct{}
}

func (b blockingProbeRemote) Run(context.Context, SSH, string) ([]byte, error) { return nil, nil }
func (b blockingProbeRemote) Probe(context.Context, string, int) (string, string, error) {
	<-b.release
	return "SHA256:test", "ssh-ed25519", nil
}

func TestExecutorGracefulDrainAndAtomicClaimBeforeUpgradeTrigger(t *testing.T) {
	var mu sync.Mutex
	jobDelivered := false
	jobDone := make(chan struct{})
	releaseJob := make(chan struct{})
	claimedInstall := false
	triggeredCh := make(chan agentupdater.TriggerRequest, 1)
	drainingObserved := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			if r.Header.Get(AgentUpgradeHeader) != "1" {
				t.Errorf("missing %s header on heartbeat", AgentUpgradeHeader)
			}
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			if r.URL.Query().Get("lane") == "quick" {
				w.WriteHeader(204)
				return
			}
			mu.Lock()
			if !jobDelivered {
				jobDelivered = true
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(Job{
					ID:       "job-drain-1",
					Lease:    "lease-1",
					Deadline: time.Now().Add(time.Minute).UnixMilli(),
					Request:  Request{Kind: "fingerprint", SSH: SSH{Host: "198.51.100.1", Port: 22}},
				})
				return
			}
			mu.Unlock()
			w.WriteHeader(204)
		case "/api/executor/result":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
			select {
			case <-jobDone:
			default:
				close(jobDone)
			}
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.DrainState == "draining" && req.ActiveTasks > 0 {
				drainingObserved = true
			}
			if req.ClaimInstall {
				claimedInstall = true
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
				return
			}
			if !claimedInstall {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &struct {
						RequestID     string `json:"requestId"`
						TargetVersion string `json:"targetVersion"`
						State         string `json:"state"`
					}{
						RequestID:     "upg_drain_test_1",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: "installing"})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	engine := NewEngine()
	engine.Remote = blockingProbeRemote{release: releaseJob}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", engine, RunOptions{
			Slots:            1,
			DrainTimeout:     30 * time.Second,
			UpdaterAvailable: func() bool { return true },
			UpdaterTrigger: func(_ context.Context, req agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				triggeredCh <- req
				return agentupdater.TriggerResponse{Accepted: true, RequestID: req.RequestID}, nil
			},
		})
	}()

	// Wait until the executor has claimed the job and entered draining without triggering updater yet!
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := drainingObserved
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case req := <-triggeredCh:
		t.Fatalf("updater triggered while job was still active: %+v", req)
	default:
	}

	// Let the running job finish and deliver its result -> updater must trigger immediately after!
	close(releaseJob)
	select {
	case <-jobDone:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight job did not finish and deliver result")
	}
	select {
	case req := <-triggeredCh:
		if req.RequestID != "upg_drain_test_1" || req.TargetVersion != "v9.9.9" {
			t.Fatalf("unexpected upgrade trigger: %+v", req)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("updater was not triggered after graceful drain completed")
	}

	cancel()
	<-done
}
