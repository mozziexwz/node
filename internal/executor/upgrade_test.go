package executor

import (
	"context"
	"encoding/json"
	"errors"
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
					Command: &upgradeSyncCommand{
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

func TestExecutorResumesClaimingWhenUpdaterFailsBeforeRestart(t *testing.T) {
	statusPath := t.TempDir() + "/status-executor.json"
	var mu sync.Mutex
	phase := "queued"
	var reportedFail bool
	var postFailNextCalls int
	postFailJobDone := make(chan struct{})
	triggered := make(chan string, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		mu.Lock()
		curPhase := phase
		mu.Unlock()
		if curPhase == "queued" || curPhase == "installing" {
			w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		}
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			if r.URL.Query().Get("lane") == "quick" {
				w.WriteHeader(204)
				return
			}
			mu.Lock()
			if phase == "failed" && postFailNextCalls == 0 {
				postFailNextCalls++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(Job{
					ID:       "job-after-fail-1",
					Lease:    "lease-after-fail-1",
					Deadline: time.Now().Add(time.Minute).UnixMilli(),
					Request:  Request{Kind: "fingerprint", SSH: SSH{Host: "198.51.100.2", Port: 22}},
				})
				return
			}
			mu.Unlock()
			w.WriteHeader(204)
		case "/api/executor/result":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
			select {
			case <-postFailJobDone:
			default:
				close(postFailJobDone)
			}
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.LocalStatus != nil && req.LocalStatus.RequestID == "upg_fail_pre_restart" && req.LocalStatus.State == agentupdater.StateFailed {
				reportedFail = true
				phase = "failed"
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: "failed"})
				return
			}
			if req.ClaimInstall {
				phase = "installing"
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
				return
			}
			if phase == "queued" {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     "upg_fail_pre_restart",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: phase})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	closedRelease := make(chan struct{})
	close(closedRelease)
	engine := NewEngine()
	engine.Remote = blockingProbeRemote{release: closedRelease}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", engine, RunOptions{
			Slots:             1,
			UpdaterStatusPath: statusPath,
			UpdaterAvailable:  func() bool { return true },
			UpdaterTrigger: func(_ context.Context, req agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				// Updater accepts, then fails during download/signature before
				// restarting the executor process.
				_ = agentupdater.WriteStatus(statusPath, agentupdater.Status{
					RequestID:     req.RequestID,
					Role:          "executor",
					TargetVersion: req.TargetVersion,
					State:         agentupdater.StateFailed,
					ErrorCode:     "download_failed",
					Message:       "下载失败，原服务未受影响",
					UpdatedAt:     time.Now().UnixMilli(),
				})
				triggered <- req.RequestID
				return agentupdater.TriggerResponse{Accepted: true, RequestID: req.RequestID}, nil
			},
		})
	}()

	select {
	case id := <-triggered:
		if id != "upg_fail_pre_restart" {
			t.Fatalf("unexpected requestId: %s", id)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("upgrade was not triggered")
	}

	// Executor MUST report the local failure and resume claiming jobs without restart!
	select {
	case <-postFailJobDone:
	case <-time.After(10 * time.Second):
		t.Fatal("executor stayed permanently paused after pre-restart updater failure")
	}
	mu.Lock()
	gotReported := reportedFail
	mu.Unlock()
	if !gotReported {
		t.Fatal("executor did not report local failed status to control plane")
	}

	cancel()
	<-done
}

func TestExecutorStaysPausedOnTimeoutUnknownAndResumesOnResolve(t *testing.T) {
	var mu sync.Mutex
	panelState := "queued"
	triggered := make(chan struct{}, 1)
	var nextDuringUnknown int
	resumedNext := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		mu.Lock()
		st := panelState
		mu.Unlock()
		if st == "queued" || st == "installing" || st == "timeout_unknown" {
			w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		}
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			mu.Lock()
			if panelState == "timeout_unknown" {
				nextDuringUnknown++
			}
			if panelState == "failed" {
				select {
				case resumedNext <- struct{}{}:
				default:
				}
			}
			mu.Unlock()
			w.WriteHeader(204)
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.ClaimInstall {
				panelState = "timeout_unknown"
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
				return
			}
			if panelState == "queued" {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     "upg_unknown_wait_1",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: panelState})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", NewEngine(), RunOptions{
			Slots:            1,
			UpdaterAvailable: func() bool { return true },
			UpdaterTrigger: func(_ context.Context, req agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				select {
				case triggered <- struct{}{}:
				default:
				}
				return agentupdater.TriggerResponse{Accepted: true, RequestID: req.RequestID}, nil
			},
		})
	}()

	select {
	case <-triggered:
	case <-time.After(8 * time.Second):
		t.Fatal("upgrade was not triggered")
	}

	// Wait across a poll cycle while panel reports timeout_unknown: executor MUST stay paused!
	time.Sleep(4 * time.Second)
	mu.Lock()
	badCalls := nextDuringUnknown
	panelState = "failed" // Admin resolved timeout_unknown -> failed.
	mu.Unlock()
	if badCalls != 0 {
		t.Fatalf("executor called /next %d times while state was timeout_unknown", badCalls)
	}

	// After panel resolves to failed, executor MUST resume calling /next.
	select {
	case <-resumedNext:
	case <-time.After(8 * time.Second):
		t.Fatal("executor did not resume /next after timeout_unknown resolved to failed")
	}

	cancel()
	<-done
}

func TestExecutorUncertainTriggerReceiptKeepsPauseAndRetriesIdempotently(t *testing.T) {
	statusPath := t.TempDir() + "/status-executor.json"
	var mu sync.Mutex
	panelState := "queued"
	var triggerErrors []string
	var nextCallsAfterClaim int
	var triggerCalls []string
	secondTriggerDone := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			mu.Lock()
			if panelState == "installing" {
				nextCallsAfterClaim++
			}
			mu.Unlock()
			w.WriteHeader(204)
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.TriggerError != "" {
				triggerErrors = append(triggerErrors, req.TriggerError)
				panelState = "failed"
			}
			if req.ClaimInstall {
				panelState = "installing"
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
				return
			}
			if panelState == "queued" {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     "upg_lost_reply_1",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: panelState})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", NewEngine(), RunOptions{
			Slots:             1,
			UpdaterStatusPath: statusPath,
			UpdaterAvailable:  func() bool { return true },
			UpdaterTrigger: func(_ context.Context, req agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				mu.Lock()
				triggerCalls = append(triggerCalls, req.RequestID)
				attempt := len(triggerCalls)
				mu.Unlock()
				if attempt == 1 {
					// Simulate corrupted/lost reply after sending request (NOT a
					// TriggerRejectedError).
					return agentupdater.TriggerResponse{}, errors.New("本机更新器返回格式无效")
				}
				// Second idempotent call sees the updater write StateInstalling
				// and return Accepted: true.
				_ = agentupdater.WriteStatus(statusPath, agentupdater.Status{
					RequestID:     req.RequestID,
					Role:          "executor",
					TargetVersion: req.TargetVersion,
					State:         agentupdater.StateInstalling,
					UpdatedAt:     time.Now().UnixMilli(),
				})
				select {
				case <-secondTriggerDone:
				default:
					close(secondTriggerDone)
				}
				return agentupdater.TriggerResponse{Accepted: true, RequestID: req.RequestID}, nil
			},
		})
	}()

	select {
	case <-secondTriggerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not idempotently retry after uncertain trigger receipt")
	}

	// Give one more poll cycle to confirm zero /next calls and zero TriggerError reports.
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	gotErrors := append([]string(nil), triggerErrors...)
	gotNext := nextCallsAfterClaim
	gotCalls := append([]string(nil), triggerCalls...)
	mu.Unlock()
	if len(gotErrors) != 0 {
		t.Fatalf("executor erroneously reported TriggerError on uncertain receipt: %v", gotErrors)
	}
	if gotNext != 0 {
		t.Fatalf("executor resumed /next (%d calls) after uncertain trigger receipt", gotNext)
	}
	if len(gotCalls) < 2 || gotCalls[0] != "upg_lost_reply_1" || gotCalls[1] != "upg_lost_reply_1" {
		t.Fatalf("expected idempotent retry with same requestId, got %v", gotCalls)
	}

	cancel()
	<-done
}

func TestExecutorUncertainTriggerDoesNotRetryAfterPanelTimeoutUnknown(t *testing.T) {
	statusPath := t.TempDir() + "/status-executor.json"
	var mu sync.Mutex
	panelState := "queued"
	var triggerCalls int
	var nextAfterClaim int
	var timeoutSyncs int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			mu.Lock()
			if panelState == "timeout_unknown" {
				nextAfterClaim++
			}
			mu.Unlock()
			w.WriteHeader(204)
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if panelState == "queued" {
				if req.ClaimInstall {
					// First claim succeeds, then panel enters timeout_unknown
					// before the next poll cycle.
					panelState = "timeout_unknown"
					_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
					return
				}
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     "upg_no_retry_unknown",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			timeoutSyncs++
			// In timeout_unknown, panel refuses ClaimInstall!
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: false, State: "timeout_unknown"})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", NewEngine(), RunOptions{
			Slots:             1,
			UpdaterStatusPath: statusPath,
			UpdaterAvailable:  func() bool { return true },
			UpdaterTrigger: func(_ context.Context, _ agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				mu.Lock()
				triggerCalls++
				mu.Unlock()
				return agentupdater.TriggerResponse{}, errors.New("本机更新器返回格式无效")
			},
		})
	}()

	// Wait until at least 2 syncs occurred under timeout_unknown.
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		syncs := timeoutSyncs
		mu.Unlock()
		if syncs >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	mu.Lock()
	gotTriggers := triggerCalls
	gotNext := nextAfterClaim
	gotSyncs := timeoutSyncs
	mu.Unlock()
	if gotSyncs < 2 {
		t.Fatalf("expected >= 2 timeout_unknown syncs, got %d", gotSyncs)
	}
	if gotTriggers != 1 {
		t.Fatalf("updater was retried after panel entered timeout_unknown (%d calls)", gotTriggers)
	}
	if gotNext != 0 {
		t.Fatalf("executor resumed /next (%d calls) during timeout_unknown", gotNext)
	}

	cancel()
	<-done
}

func TestExecutorRetriesTriggerErrorReportAfterTransient503(t *testing.T) {
	statusPath := t.TempDir() + "/status-executor.json"
	var mu sync.Mutex
	panelState := "queued"
	failAttempts := 0
	reportedOK := make(chan string, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		switch r.URL.Path {
		case "/api/executor/heartbeat":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/executor/next":
			w.WriteHeader(204)
		case "/api/executor/upgrade-sync":
			var req upgradeSyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if req.TriggerError != "" {
				failAttempts++
				if failAttempts == 1 {
					// Transient 503 on first failure report.
					w.WriteHeader(503)
					return
				}
				panelState = "failed"
				select {
				case reportedOK <- req.RequestID + ":" + req.TriggerError:
				default:
				}
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: "failed"})
				return
			}
			if req.ClaimInstall {
				panelState = "installing"
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
				return
			}
			if panelState == "queued" {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     "upg_503_retry_1",
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(upgradeSyncResponse{State: panelState})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, srv.URL, "exec_tok_0123456789abcdef0123456789abcdef", NewEngine(), RunOptions{
			Slots:             1,
			UpdaterStatusPath: statusPath,
			UpdaterAvailable:  func() bool { return true },
			UpdaterTrigger: func(_ context.Context, _ agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				return agentupdater.TriggerResponse{Accepted: false, ErrorCode: "status_write_failed", Message: "磁盘满"},
					&agentupdater.TriggerRejectedError{Code: "status_write_failed", Message: "磁盘满"}
			},
		})
	}()

	select {
	case msg := <-reportedOK:
		if msg != "upg_503_retry_1:磁盘满" {
			t.Fatalf("unexpected retried TriggerError report: %q", msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("executor lost definite TriggerError report after transient 503")
	}

	cancel()
	<-done
}

func TestExecutorSwitchesToReplacementUpgradeAfterCancelDuringDrain(t *testing.T) {
	var mu sync.Mutex
	jobDelivered := false
	releaseJob := make(chan struct{})
	jobDone := make(chan struct{})
	activeReqID := "upg_drain_A"
	drainingA := make(chan struct{})
	triggeredCh := make(chan agentupdater.TriggerRequest, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ExecutorLanesHeader, "quick")
		w.Header().Set(PanelAgentUpgradeHeader, "1")
		w.Header().Set(PanelAgentUpgradePendingHeader, "1")
		switch r.URL.Path {
		case "/api/executor/heartbeat":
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
					ID:       "job-switch-1",
					Lease:    "lease-switch-1",
					Deadline: time.Now().Add(time.Minute).UnixMilli(),
					Request:  Request{Kind: "fingerprint", SSH: SSH{Host: "198.51.100.3", Port: 22}},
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
			if req.DrainState == "draining" && req.RequestID == "upg_drain_A" {
				select {
				case <-drainingA:
				default:
					close(drainingA)
				}
			}
			if req.ClaimInstall {
				if req.RequestID == activeReqID {
					activeReqID = ""
					_ = json.NewEncoder(w).Encode(upgradeSyncResponse{InstallApproved: true, State: "installing"})
					return
				}
				// Old requestId A rejected; panel returns replacement command B!
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					InstallApproved: false,
					State:           "queued",
					Command: &upgradeSyncCommand{
						RequestID:     activeReqID,
						TargetVersion: "v9.9.9",
						State:         "queued",
					},
				})
				return
			}
			if activeReqID != "" {
				_ = json.NewEncoder(w).Encode(upgradeSyncResponse{
					State: "queued",
					Command: &upgradeSyncCommand{
						RequestID:     activeReqID,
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
			UpdaterAvailable: func() bool { return true },
			UpdaterTrigger: func(_ context.Context, req agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error) {
				triggeredCh <- req
				return agentupdater.TriggerResponse{Accepted: true, RequestID: req.RequestID}, nil
			},
		})
	}()

	// Wait until executor is draining A with the job active.
	select {
	case <-drainingA:
	case <-time.After(8 * time.Second):
		t.Fatal("executor never entered draining for upg_drain_A")
	}

	// Admin cancels A and immediately issues replacement upgrade B before job ends.
	mu.Lock()
	activeReqID = "upg_drain_B"
	mu.Unlock()
	close(releaseJob)

	select {
	case req := <-triggeredCh:
		if req.RequestID != "upg_drain_B" {
			t.Fatalf("expected replacement upgrade upg_drain_B, got %+v", req)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("executor stayed stuck claiming old upg_drain_A instead of switching to upg_drain_B")
	}

	cancel()
	<-done
}
