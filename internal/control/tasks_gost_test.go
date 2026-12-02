package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mozziexwz/node/internal/executor"
)

var gostAdmin = &User{ID: "gost-admin", Role: "admin", Status: "active"}

func addPreferredExecutor(t *testing.T, a *App, slots int) {
	t.Helper()
	if err := a.Store.Update(func(s *State) error {
		return SaveDoc(s, "executors", "preferred", ExecutorRecord{ID: "preferred", Name: "Preferred", Status: "active", LastSeenAt: time.Now().UnixMilli(), Slots: slots, RelayPriority: "preferred", Capabilities: []string{executor.FreeRelayGuardCapability, executor.RelayCodeCapability, executor.RelayVerifyCapability, executor.NodeUDPCapability, executor.SSHKeyCapability}})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRelayPriorityGraceForPreferredExecutors(t *testing.T) {
	a, s, u := queueFixture(t)
	addPreferredExecutor(t, a, 1)
	_ = a.Store.Update(func(state *State) error {
		state.Settings["gostMirrors"] = []string{"https://ghfast.top/"}
		x, _ := LoadDoc[ExecutorRecord](state, "executors", "executor-test")
		x.RelayPushEnabled = true
		return SaveDoc(state, "executors", x.ID, x)
	})
	queueEnvelope(t, a, s, u, "fresh-relay", "relay", time.Now(), taskPriorityInteractive, "1.0.0.1")
	if w := poll(s, "", 2, 600*time.Millisecond); w.Body.Len() != 0 {
		t.Fatalf("normal executor took a fresh relay from a free preferred one: %s", w.Body.String())
	}
	// Non-relay work is not held back.
	queueEnvelope(t, a, s, u, "plain-deploy", "deploy", time.Now(), taskPriorityInteractive, "1.0.0.2")
	if job := claimedJob(t, poll(s, "", 2, time.Second)); job.ID != "plain-deploy" || job.GostReport || job.GostMirrors != nil {
		t.Fatalf("claimed %+v", job)
	}
	// After the grace period the normal executor takes it, with options.
	s.mu.Lock()
	s.envelopes["fresh-relay"].QueuedAt = time.Now().Add(-3 * time.Second)
	s.mu.Unlock()
	job := claimedJob(t, poll(s, "", 2, time.Second))
	if job.ID != "fresh-relay" || !job.GostReport || !job.RelayPush || strings.Join(job.GostMirrors, ",") != "https://ghfast.top/" {
		t.Fatalf("relay delivery options: %+v", job)
	}
	// A full preferred executor does not hold anything back.
	queueEnvelope(t, a, s, u, "busy-preferred", "relay", time.Now(), taskPriorityInteractive, "1.0.0.3")
	s.mu.Lock()
	s.envelopes["occupy"] = &taskEnvelope{Job: executor.Job{ID: "occupy", Request: executor.Request{Kind: "deploy"}, Deadline: time.Now().Add(time.Hour).UnixMilli()}, AgentID: "preferred", ClaimedAt: time.Now(), QueuedAt: time.Now()}
	s.mu.Unlock()
	if job := claimedJob(t, poll(s, "", 3, time.Second)); job.ID != "busy-preferred" {
		t.Fatalf("claimed %s", job.ID)
	}
}

func TestRelayPriorityExecutorOptions(t *testing.T) {
	a, s, _ := queueFixture(t)
	patchExecutor := func(body map[string]any) int {
		w := httptest.NewRecorder()
		r := taskRequest(t, gostAdmin, "PATCH", "/api/admin/executors/executor-test", "", body)
		r.SetPathValue("id", "executor-test")
		s.editExecutor(w, r)
		return w.Code
	}
	if code := patchExecutor(map[string]any{"relayPushEnabled": true, "relayPriority": "preferred"}); code != 200 {
		t.Fatalf("patch: %d", code)
	}
	if code := patchExecutor(map[string]any{"relayPriority": "urgent"}); code != 400 {
		t.Fatalf("invalid priority: %d", code)
	}
	_ = a.Store.View(func(state *State) error {
		x, _ := LoadDoc[ExecutorRecord](state, "executors", "executor-test")
		if !x.RelayPushEnabled || x.RelayPriority != "preferred" {
			t.Fatalf("options not saved: %+v", x)
		}
		audits := 0
		for _, entry := range ListDocs[map[string]any](state, "audit") {
			if entry["action"] == "executor.relay_options" {
				audits++
			}
		}
		if audits != 1 {
			t.Fatalf("option audits: %d", audits)
		}
		return nil
	})
	if code := patchExecutor(map[string]any{"relayPriority": "normal"}); code != 200 {
		t.Fatal("reset priority")
	}
	w := httptest.NewRecorder()
	s.listExecutors(w, taskRequest(t, gostAdmin, "GET", "/api/admin/executors", "", nil))
	if !strings.Contains(w.Body.String(), `"relayPushEnabled":true`) || strings.Contains(w.Body.String(), `"relayPriority":"preferred"`) {
		t.Fatalf("executor list: %s", w.Body.String())
	}
}

func TestGostDownloadMirrorSettings(t *testing.T) {
	a, mux, _ := commerceTestApp(t)
	a.RegisterIdentity(mux)
	put := func(value any) *httptest.ResponseRecorder {
		return commerceTestRequest(mux, gostAdmin, "PUT", "/api/admin/settings", map[string]any{"gostMirrors": value})
	}
	if w := put([]string{"https://ghfast.top/", "https://mirror.example.com:8443/"}); w.Code != 200 || !strings.Contains(w.Body.String(), "mirror.example.com:8443") {
		t.Fatalf("valid mirrors: %d %s", w.Code, w.Body.String())
	}
	for _, bad := range []any{[]string{"http://ghfast.top/"}, []string{"https://ghfast.top/x"}, []string{"https://ghfast.top/", "https://ghfast.top/"}, "https://ghfast.top/", make([]string, 11)} {
		if w := put(bad); w.Code != 400 {
			t.Fatalf("accepted %v: %d", bad, w.Code)
		}
	}
	if w := commerceTestRequest(mux, nil, "GET", "/api/settings", nil); strings.Contains(w.Body.String(), "gostMirrors") {
		t.Fatal("mirror list exposed publicly")
	}
	w := commerceTestRequest(mux, gostAdmin, "GET", "/api/admin/settings", nil)
	if !strings.Contains(w.Body.String(), `"gostMirrors":["https://ghfast.top/","https://mirror.example.com:8443/"]`) || !strings.Contains(w.Body.String(), "gostMirrorDefaults") {
		t.Fatalf("admin settings: %s", w.Body.String())
	}
	if w := put([]string{}); w.Code != 200 || !strings.Contains(w.Body.String(), `"gostMirrors":[]`) {
		t.Fatalf("clearing mirrors: %s", w.Body.String())
	}
}

func postResult(t *testing.T, s *TaskService, out executor.Result) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(out)
	r := httptest.NewRequest(http.MethodPost, "/api/executor/result", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+queueToken)
	w := httptest.NewRecorder()
	s.result(w, r)
	return w
}

func TestGostDownloadReportsAndStats(t *testing.T) {
	a, s, u := queueFixture(t)
	queueEnvelope(t, a, s, u, "relay-report", "relay", time.Now().Add(-5*time.Second), taskPriorityInteractive, "1.0.0.1")
	job := claimedJob(t, poll(s, "", 1, time.Second))
	bad := executor.Result{ID: job.ID, Lease: job.Lease, State: "failed", Phase: "download", ErrorCode: "download_failed", GostDownload: &executor.GostDownloadReport{Source: "mirror:evil host", DurationMs: 10}}
	if w := postResult(t, s, bad); w.Code != 400 {
		t.Fatalf("invalid report accepted: %d", w.Code)
	}
	report := &executor.GostDownloadReport{Attempts: []executor.GostAttempt{{Source: "direct", Result: "slow"}, {Source: "push", Result: "err"}, {Source: "mirror:ghfast.top", Result: "sha"}}, DurationMs: 61000}
	if w := postResult(t, s, executor.Result{ID: job.ID, Lease: job.Lease, State: "failed", Phase: "download", ErrorCode: "download_failed", GostDownload: report}); w.Code != 200 {
		t.Fatalf("report: %d %s", w.Code, w.Body.String())
	}
	task := loadTask(t, a, job.ID)
	if task.GostDownload == nil || len(task.GostDownload.Attempts) != 3 {
		t.Fatalf("task report: %+v", task.GostDownload)
	}
	// Reports belong to relay installs only.
	queueEnvelope(t, a, s, u, "deploy-report", "deploy", time.Now(), taskPriorityInteractive, "1.0.0.2")
	deploy := claimedJob(t, poll(s, "", 1, time.Second))
	if w := postResult(t, s, executor.Result{ID: deploy.ID, Lease: deploy.Lease, State: "failed", Phase: "install", ErrorCode: "install_failed", GostDownload: &executor.GostDownloadReport{Source: "cache"}}); w.Code != 400 {
		t.Fatalf("deploy carried a GOST report: %d", w.Code)
	}
	// Stats aggregate and stay bounded; five failed fallbacks raise an alert.
	_ = a.Store.Update(func(state *State) error {
		// Synthetic events are stamped just before the job's own report, so
		// it stays the newest whatever time passed since it was recorded
		// (the race detector made a time.Now() anchor push it out).
		var now int64
		for _, event := range ListDocs[gostStatEvent](state, gostStatsCollection) {
			if event.TaskID == job.ID {
				now = event.CreatedAt
			}
		}
		if now == 0 {
			t.Fatal("job report was not recorded")
		}
		for i := 0; i < 600; i++ {
			event := gostStatEvent{ID: fmt.Sprintf("event-%04d", i), Kind: "relay", Source: "cache", DurationMs: 10, CreatedAt: now - int64(600-i)}
			if i >= 595 {
				event.Source = "mirror:cdn.gh-proxy.org"
				event.Attempts = []executor.GostAttempt{{Source: "direct", Result: "timeout"}, {Source: "mirror:ghfast.top", Result: "http"}, {Source: "mirror:cdn.gh-proxy.org", Result: "ok"}}
			}
			if err := SaveDoc(state, gostStatsCollection, event.ID, event); err != nil {
				return err
			}
			pruneBounded(state, gostStatsCollection, gostStatsRetain, gostStatsSlack)
		}
		if n := len(state.Docs[gostStatsCollection]); n > gostStatsRetain+gostStatsSlack {
			t.Fatalf("stats unbounded: %d", n)
		}
		for _, raw := range state.Docs[gostStatsCollection] {
			if bytes.Contains(raw, []byte("password")) || bytes.Contains(raw, []byte("1.0.0.1")) {
				t.Fatal("stats hold sensitive data")
			}
		}
		return nil
	})
	w := httptest.NewRecorder()
	s.gostStats(w, taskRequest(t, gostAdmin, "GET", "/api/admin/gost-download-stats", "", nil))
	var body struct {
		Last20 []gostSourceStats `json:"last20"`
		Alerts []string          `json:"alerts"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("stats: %d %s", w.Code, w.Body.String())
	}
	found := map[string]gostSourceStats{}
	for _, stat := range body.Last20 {
		found[stat.Source] = stat
	}
	if found["mirror:cdn.gh-proxy.org"].Hits != 5 || found["direct"].Failures["timeout"] != 5 || found["cache"].Hits != 14 || found["push"].Failures["err"] != 1 || found["mirror:ghfast.top"].SuccessRate != 0 || !found["mirror:ghfast.top"].Alert {
		t.Fatalf("stats: %+v", found)
	}
	if len(body.Alerts) != 1 || body.Alerts[0] != "mirror:ghfast.top" {
		t.Fatalf("alerts: %v", body.Alerts)
	}
	member := httptest.NewRecorder()
	s.gostStats(member, taskRequest(t, u, "GET", "/api/admin/gost-download-stats", "", nil))
	if member.Code != 403 {
		t.Fatalf("member read stats: %d", member.Code)
	}
}

func TestGostDownloadMirrorProbeTargetsOneExecutor(t *testing.T) {
	a, s, _ := queueFixture(t)
	call := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := taskRequest(t, gostAdmin, "POST", "/api/admin/executors/executor-test/probe-gost-mirrors", "", map[string]any{})
		r.SetPathValue("id", "executor-test")
		s.probeGostMirrors(w, r)
		return w
	}
	if w := call(); w.Code != 409 {
		t.Fatalf("probe on an executor without the capability: %d", w.Code)
	}
	_ = a.Store.Update(func(state *State) error {
		x, _ := LoadDoc[ExecutorRecord](state, "executors", "executor-test")
		x.Capabilities = append(x.Capabilities, executor.GostAccelerateCapability)
		state.Settings["gostMirrors"] = []string{"https://ghfast.top/"}
		return SaveDoc(state, "executors", x.ID, x)
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call() }()
	var job executor.Job
	for i := 0; i < 50 && job.ID == ""; i++ {
		r := httptest.NewRequest(http.MethodGet, "/api/executor/next?lane=quick", nil)
		r.Header.Set("Authorization", "Bearer "+queueToken)
		allCapabilityHeaders(r.Header)
		r.Header.Set(executor.GostAccelerateHeader, "1")
		w := httptest.NewRecorder()
		s.next(w, r)
		if w.Code == 200 && w.Body.Len() > 0 {
			_ = json.Unmarshal(w.Body.Bytes(), &job)
		} else {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if job.Request.Kind != "gost-mirror-probe" || strings.Join(job.GostMirrors, ",") != "https://ghfast.top/" {
		t.Fatalf("probe job: %+v", job)
	}
	if w := postResult(t, s, executor.Result{ID: job.ID, Lease: job.Lease, State: "succeeded", Phase: "complete", MirrorProbe: []executor.MirrorProbeResult{{Mirror: "https://ghfast.top/", OK: true, Status: 206, Ms: 120}}}); w.Code != 200 {
		t.Fatalf("probe result: %d %s", w.Code, w.Body.String())
	}
	w := <-done
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":206`) || !strings.Contains(w.Body.String(), "执行机视角") {
		t.Fatalf("probe response: %d %s", w.Code, w.Body.String())
	}
	// Another executor never claims a targeted envelope.
	s.mu.Lock()
	s.envelopes["targeted"] = &taskEnvelope{Job: executor.Job{ID: "targeted", Request: executor.Request{Kind: "gost-mirror-probe"}, Deadline: time.Now().Add(time.Minute).UnixMilli()}, QueuedAt: time.Now(), TargetAgent: "someone-else"}
	s.mu.Unlock()
	if w := poll(s, "quick", 1, 400*time.Millisecond); w.Body.Len() != 0 {
		t.Fatal("targeted probe claimed by another executor")
	}
	// The probe result vocabulary is closed.
	if validMirrorProbe("gost-mirror-probe", []executor.MirrorProbeResult{{Mirror: "http://x/", OK: true}}) == nil || validMirrorProbe("relay", []executor.MirrorProbeResult{{Mirror: "https://ghfast.top/", OK: true}}) == nil {
		t.Fatal("invalid probe results accepted")
	}
}
