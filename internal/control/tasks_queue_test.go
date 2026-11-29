package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

const queueToken = "queue-test-executor-token-0123456789abcdefghij"

func queueFixture(t *testing.T) (*App, *TaskService, *User) {
	t.Helper()
	a, s, u := taskFixture(t)
	sum := sha256.Sum256([]byte(queueToken))
	if err := a.Store.Update(func(state *State) error {
		x, _ := LoadDoc[ExecutorRecord](state, "executors", "executor-test")
		x.TokenHash = hex.EncodeToString(sum[:])
		x.Capabilities = []string{executor.FreeRelayGuardCapability, executor.ScopedCleanupCapability, executor.SSHKeyCapability, executor.RelayCodeCapability, executor.RelayVerifyCapability, executor.NodeUpgradeCapability, executor.NodeUDPCapability}
		return SaveDoc(state, "executors", x.ID, x)
	}); err != nil {
		t.Fatal(err)
	}
	return a, s, u
}

func allCapabilityHeaders(h http.Header) {
	h.Set("X-MSBOOST-Executor-Capabilities", executor.FreeRelayGuardCapability)
	h.Set("X-MSBOOST-Scoped-Cleanup", "1")
	for _, name := range []string{executor.SSHKeyHeader, executor.RelayCodeHeader, executor.RelayVerifyHeader, executor.NodeUpgradeHeader, executor.NodeUDPHeader} {
		h.Set(name, "1")
	}
}

// queueEnvelope inserts a queued task and its envelope directly.
func queueEnvelope(t *testing.T, a *App, s *TaskService, u *User, id, kind string, queuedAt time.Time, priority int, host string) *taskEnvelope {
	t.Helper()
	request := executor.Request{Kind: kind, SSH: executor.SSH{Host: host, Port: 22}}
	deadline := queuedAt.Add(45 * time.Minute)
	if kind == "fingerprint" {
		deadline = queuedAt.Add(25 * time.Second)
	}
	e := &taskEnvelope{Job: executor.Job{ID: id, Lease: "lease-" + id, Request: request, Deadline: deadline.UnixMilli()}, UserID: u.ID, QueuedAt: queuedAt, Priority: priority}
	if err := a.Store.Update(func(state *State) error {
		if err := SaveDoc(state, "tasks", id, Task{ID: id, UserID: u.ID, Kind: kind, Host: host, State: "queued", Phase: "queued", Message: "等待执行机领取一次性任务", CreatedAt: queuedAt.UnixMilli(), UpdatedAt: queuedAt.UnixMilli()}); err != nil {
			return err
		}
		return saveTaskOperation(state, e)
	}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.envelopes[id] = e
	s.mu.Unlock()
	return e
}

// poll claims through the real handler; a short context ends an idle poll.
func poll(s *TaskService, lane string, slots int, wait time.Duration) *httptest.ResponseRecorder {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	path := "/api/executor/next"
	if lane != "" {
		path += "?lane=" + lane
	}
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+queueToken)
	allCapabilityHeaders(r.Header)
	if slots > 0 {
		r.Header.Set(executor.ExecutorSlotsHeader, strconv.Itoa(slots))
	}
	w := httptest.NewRecorder()
	s.next(w, r)
	return w
}

func claimedJob(t *testing.T, w *httptest.ResponseRecorder) executor.Job {
	t.Helper()
	var job executor.Job
	if w.Code != 200 || w.Body.Len() == 0 || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
		t.Fatalf("expected a claim, got %d %q", w.Code, w.Body.String())
	}
	return job
}

func loadTask(t *testing.T, a *App, id string) Task {
	t.Helper()
	var task Task
	if err := a.Store.View(func(s *State) error { task, _ = LoadDoc[Task](s, "tasks", id); return nil }); err != nil {
		t.Fatal(err)
	}
	return task
}

func TestTaskQueueClaimMessagesAndClaimedAt(t *testing.T) {
	for kind, want := range map[string]string{"dd": "正在准备 DD", "deploy": "正在安装节点", "relay-code": "执行机已领取，正在执行"} {
		a, s, u := queueFixture(t)
		queueEnvelope(t, a, s, u, "claim-"+kind, kind, time.Now(), taskPriorityInteractive, "8.8.8.8")
		job := claimedJob(t, poll(s, "", 1, time.Second))
		task := loadTask(t, a, job.ID)
		if task.State != "running" || task.ClaimedAt == 0 || strings.Contains(task.Message, "等待执行机领取") || !strings.Contains(task.Message, want) {
			t.Fatalf("%s claim: %+v", kind, task)
		}
	}
}

func TestTaskQueuePositionPriorityAndBusy(t *testing.T) {
	a, s, u := queueFixture(t)
	now := time.Now()
	// The only executor already runs one job in its single slot.
	running := queueEnvelope(t, a, s, u, "running-job", "deploy", now.Add(-time.Minute), taskPriorityInteractive, "8.8.4.4")
	claimedJob(t, poll(s, "", 1, time.Second))
	_ = running
	background := queueEnvelope(t, a, s, u, "background-verify", "relay-verify", now.Add(-50*time.Second), taskPriorityBackground, "9.9.9.9")
	first := queueEnvelope(t, a, s, u, "queued-1", "deploy", now.Add(-40*time.Second), taskPriorityInteractive, "1.0.0.1")
	second := queueEnvelope(t, a, s, u, "queued-2", "relay-inventory", now.Add(-30*time.Second), taskPriorityInteractive, "1.0.0.2")
	third := queueEnvelope(t, a, s, u, "queued-3", "relay-manage", now.Add(-20*time.Second), taskPriorityInteractive, "1.0.0.3")
	// A stale short check past its deadline is not counted.
	stale := queueEnvelope(t, a, s, u, "stale-fingerprint", "fingerprint", now.Add(-time.Minute), taskPriorityInteractive, "1.0.0.4")
	_ = stale
	executors := s.executorRecords()
	views := s.withQueue([]Task{loadTask(t, a, first.Job.ID), loadTask(t, a, second.Job.ID), loadTask(t, a, third.Job.ID), loadTask(t, a, background.Job.ID)}, executors)
	for i, want := range []int{0, 1, 2, 3} {
		if views[i].QueuePosition == nil || *views[i].QueuePosition != want || views[i].ExecutorsBusy == nil || !*views[i].ExecutorsBusy {
			t.Fatalf("view %d: position %v busy %v", i, views[i].QueuePosition, views[i].ExecutorsBusy)
		}
	}
	raw, _ := json.Marshal(views[0])
	if !strings.Contains(string(raw), `"queuePosition":0`) {
		t.Fatalf("position 0 omitted: %s", raw)
	}
	// Nothing about the queue is persisted.
	_ = a.Store.View(func(state *State) error {
		for _, doc := range state.Docs["tasks"] {
			if bytes.Contains(doc, []byte("queuePosition")) || bytes.Contains(doc, []byte("executorsBusy")) {
				t.Fatal("queue facts persisted")
			}
		}
		return nil
	})
	// With a second slot the interactive queue goes first, oldest first,
	// before the earlier background check.
	for _, want := range []string{"queued-1", "queued-2", "queued-3", "background-verify"} {
		job := claimedJob(t, poll(s, "", 8, time.Second))
		if job.ID != want {
			t.Fatalf("claimed %s, want %s", job.ID, want)
		}
	}
	// An executor without the needed capability does not count as able, and
	// with none able the queue does not read as busy.
	relay := queueEnvelope(t, a, s, u, "guarded-relay", "relay", time.Now(), taskPriorityInteractive, "1.0.0.7")
	incapable := []ExecutorRecord{{ID: "other", Status: "active", LastSeenAt: time.Now().UnixMilli(), Slots: 1}}
	view := s.withQueue([]Task{loadTask(t, a, relay.Job.ID)}, incapable)[0]
	if view.ExecutorsBusy == nil || *view.ExecutorsBusy || view.QueuePosition == nil || *view.QueuePosition != 0 {
		t.Fatalf("no able executor: position %v busy %v", view.QueuePosition, view.ExecutorsBusy)
	}
}

func TestTaskQueueTimeoutIsRetryable(t *testing.T) {
	a, s, u := queueFixture(t)
	old := time.Now().Add(-6 * time.Minute)
	for _, kind := range []string{"dd", "deploy"} {
		queueEnvelope(t, a, s, u, "unclaimed-"+kind, kind, old, taskPriorityInteractive, "8.8.8.8")
	}
	// A short check settles at its own deadline, long before five minutes.
	queueEnvelope(t, a, s, u, "short-check", "fingerprint", time.Now().Add(-30*time.Second), taskPriorityInteractive, "8.8.4.4")
	// A claimed job past its claim limit still ends as executor_offline.
	claimed := queueEnvelope(t, a, s, u, "claimed-dd", "dd", time.Now(), taskPriorityInteractive, "9.9.9.9")
	claimedJob(t, poll(s, "", 1, time.Second))
	s.mu.Lock()
	claimed.ClaimedAt = time.Now().Add(-46 * time.Minute)
	s.mu.Unlock()
	s.expire()
	for _, id := range []string{"unclaimed-dd", "unclaimed-deploy", "short-check"} {
		task := loadTask(t, a, id)
		if task.State != "interrupted" || task.Phase != "queue_timeout" || task.ErrorCode != "queue_timeout" || task.NeedsReview || !strings.Contains(task.Message, "可以直接重新提交") {
			t.Fatalf("%s: %+v", id, task)
		}
	}
	task := loadTask(t, a, "claimed-dd")
	if task.State != "unknown" || task.ErrorCode != "executor_offline" || !task.NeedsReview {
		t.Fatalf("claimed dd timeout: %+v", task)
	}
	if executor.ValidPhase("queue_timeout") {
		t.Fatal("executors must not be able to report queue_timeout")
	}
	_ = a.Store.View(func(state *State) error {
		o, _ := LoadDoc[taskOperation](state, "task_operations", "unclaimed-dd")
		if o.Status != "resolved" {
			t.Fatalf("unclaimed operation left busy: %+v", o)
		}
		return nil
	})
}

func TestTaskQueueBackgroundVerifyWithdrawnOnTimeout(t *testing.T) {
	a, s, u := queueFixture(t)
	config, _ := executor.RewriteClientConfig([]byte(relayTestConfig), "8.8.4.4", 20000)
	ctx, cancel := context.WithTimeout(withTaskPriority(context.Background(), taskPriorityBackground), 300*time.Millisecond)
	defer cancel()
	_, err := s.VerifyRoute(ctx, u.ID, config, executor.VerifyOptions{Mode: "log"})
	if err == nil {
		t.Fatal("timed-out check reported a result")
	}
	s.mu.Lock()
	left := len(s.envelopes)
	s.mu.Unlock()
	if left != 0 {
		t.Fatal("unclaimed background check left in the queue")
	}
	_ = a.Store.View(func(state *State) error {
		for _, task := range ListDocs[Task](state, "tasks") {
			if task.Kind == "relay-verify" && (task.State != "interrupted" || task.Phase != "queue_timeout") {
				t.Fatalf("withdrawn check: %+v", task)
			}
		}
		return nil
	})
}

func TestExecutorProgressAcceptsOnlyOwnRunningPhases(t *testing.T) {
	a, s, u := queueFixture(t)
	queueEnvelope(t, a, s, u, "progress-job", "deploy", time.Now(), taskPriorityInteractive, "8.8.8.8")
	job := claimedJob(t, poll(s, "", 1, time.Second))
	send := func(lease, phase string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"taskId": job.ID, "lease": lease, "phase": phase})
		r := httptest.NewRequest(http.MethodPost, "/api/executor/progress", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+queueToken)
		w := httptest.NewRecorder()
		s.progress(w, r)
		return w
	}
	if w := send("wrong-lease", "install"); w.Code != 409 {
		t.Fatalf("wrong lease: %d", w.Code)
	}
	if w := send(job.Lease, "reboot"); w.Code != 400 {
		t.Fatalf("phase of another kind: %d", w.Code)
	}
	if w := send(job.Lease, "freeform text"); w.Code != 400 {
		t.Fatalf("unknown phase: %d", w.Code)
	}
	if w := send(job.Lease, "install"); w.Code != 200 {
		t.Fatalf("valid progress: %d %s", w.Code, w.Body.String())
	}
	task := loadTask(t, a, job.ID)
	if task.Phase != "install" || task.Message != taskProgressMessages["install"] {
		t.Fatalf("progress not applied: %+v", task)
	}
	// After waiting_result no late report moves the task back.
	_ = a.Store.Update(func(state *State) error {
		v, _ := LoadDoc[Task](state, "tasks", job.ID)
		v.Phase = "waiting_result"
		return SaveDoc(state, "tasks", v.ID, v)
	})
	if w := send(job.Lease, "preflight"); w.Code != 200 || !strings.Contains(w.Body.String(), `"ignored":true`) || loadTask(t, a, job.ID).Phase != "waiting_result" {
		t.Fatalf("late progress regressed the task: %d %s", w.Code, w.Body.String())
	}
	codes := map[int]int{}
	for i := 0; i < taskProgressLimit+2; i++ {
		codes[send(job.Lease, "install").Code]++
	}
	if codes[429] == 0 {
		t.Fatalf("progress limit not enforced: %v", codes)
	}
	// An unknown task (or a finished one) is refused.
	body, _ := json.Marshal(map[string]string{"taskId": "missing", "lease": "x", "phase": "install"})
	r := httptest.NewRequest(http.MethodPost, "/api/executor/progress", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+queueToken)
	w := httptest.NewRecorder()
	s.progress(w, r)
	if w.Code != 409 {
		t.Fatalf("unknown task progress: %d", w.Code)
	}
}

func TestExecutorSlotsLanesAndWriteSkipping(t *testing.T) {
	a, s, u := queueFixture(t)
	now := time.Now()
	queueEnvelope(t, a, s, u, "slot-1", "deploy", now.Add(-3*time.Second), taskPriorityInteractive, "1.0.0.1")
	queueEnvelope(t, a, s, u, "slot-2", "deploy", now.Add(-2*time.Second), taskPriorityInteractive, "1.0.0.2")
	queueEnvelope(t, a, s, u, "slot-3", "deploy", now.Add(-time.Second), taskPriorityInteractive, "1.0.0.3")
	first := poll(s, "", 2, time.Second)
	if first.Header().Get(executor.ExecutorLanesHeader) != "quick" {
		t.Fatal("next did not offer the quick lane")
	}
	claimedJob(t, first)
	claimedJob(t, poll(s, "", 2, time.Second))
	started := time.Now()
	full := poll(s, "", 2, 3*time.Second)
	if full.Code != 204 || time.Since(started) > time.Second || full.Header().Get(executor.ExecutorLanesHeader) != "quick" {
		t.Fatalf("full executor: %d after %v", full.Code, time.Since(started))
	}
	// The quick lane serves only fingerprints and holds one at a time.
	queueEnvelope(t, a, s, u, "quick-1", "fingerprint", time.Now(), taskPriorityInteractive, "1.0.0.9")
	queueEnvelope(t, a, s, u, "quick-2", "fingerprint", time.Now().Add(time.Millisecond), taskPriorityInteractive, "1.0.0.8")
	if job := claimedJob(t, poll(s, "quick", 2, time.Second)); job.ID != "quick-1" {
		t.Fatalf("quick lane claimed %s", job.ID)
	}
	if w := poll(s, "quick", 2, time.Second); w.Code != 204 {
		t.Fatalf("second quick job while one is held: %d %s", w.Code, w.Body.String())
	}
	// The slot count is recorded and shown with the occupancy.
	_ = a.Store.View(func(state *State) error {
		record, _ := LoadDoc[ExecutorRecord](state, "executors", "executor-test")
		if record.Slots != 2 {
			t.Fatalf("slots not recorded: %+v", record)
		}
		return nil
	})
	w := httptest.NewRecorder()
	s.listExecutors(w, taskRequest(t, &User{ID: "admin", Role: "admin", Status: "active"}, "GET", "/api/admin/executors", "", nil))
	if !strings.Contains(w.Body.String(), `"slots":2`) || !strings.Contains(w.Body.String(), `"activeTasks":2`) {
		t.Fatalf("admin executor list: %s", w.Body.String())
	}
	// Repeated polls within 15 seconds with unchanged facts skip the write.
	writes := a.Store.Writes()
	for i := 0; i < 3; i++ {
		poll(s, "", 2, 50*time.Millisecond)
	}
	if a.Store.Writes() != writes {
		t.Fatalf("idle polls rewrote the state: %d -> %d", writes, a.Store.Writes())
	}
	// Heartbeats offer the quick lane too.
	r := httptest.NewRequest(http.MethodPost, "/api/executor/heartbeat", nil)
	r.Header.Set("Authorization", "Bearer "+queueToken)
	hw := httptest.NewRecorder()
	s.heartbeat(hw, r)
	if hw.Code != 200 || hw.Header().Get(executor.ExecutorLanesHeader) != "quick" {
		t.Fatalf("heartbeat lanes: %d %v", hw.Code, hw.Header())
	}
	// Creation still refuses a second write task for the same server.
	w = httptest.NewRecorder()
	s.create(w, taskRequest(t, u, "POST", "/api/tasks", "busy-host-key", executor.Request{Kind: "deploy", Mode: "fresh", SSH: executor.SSH{Host: "1.0.0.1", Port: 22, User: "root", Password: "x-password-123", Fingerprint: taskSSHFixture().Fingerprint}}))
	if w.Code != 409 {
		t.Fatalf("second write task for a busy server: %d %s", w.Code, w.Body.String())
	}
}

func TestTaskQueueCreateReportsBusyExecutors(t *testing.T) {
	a, s, u := queueFixture(t)
	queueEnvelope(t, a, s, u, "occupying", "deploy", time.Now().Add(-time.Second), taskPriorityInteractive, "1.0.0.1")
	claimedJob(t, poll(s, "", 1, time.Second))
	w := httptest.NewRecorder()
	s.create(w, taskRequest(t, u, "POST", "/api/tasks", "queued-create-key", executor.Request{Kind: "deploy", Mode: "fresh", SSH: taskSSHFixture()}))
	if w.Code != 202 {
		t.Fatalf("create while busy: %d %s", w.Code, w.Body.String())
	}
	var created taskResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.QueuePosition == nil || *created.QueuePosition != 0 || created.ExecutorsBusy == nil || !*created.ExecutorsBusy {
		t.Fatalf("create response lacks queue facts: %s", w.Body.String())
	}
}
