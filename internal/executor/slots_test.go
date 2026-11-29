package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateRemote blocks every install until released, so tests can see slots
// run at the same time. Preflight answers at once.
type gateRemote struct {
	running atomic.Int32
	peak    atomic.Int32
	release chan struct{}
}

func (g *gateRemote) Run(ctx context.Context, s SSH, script string) ([]byte, error) {
	if script == debianPreflightScript {
		return []byte("MSBOOST_READY=1\n"), nil
	}
	n := g.running.Add(1)
	for {
		peak := g.peak.Load()
		if n <= peak || g.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	defer g.running.Add(-1)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	config, _ := RewriteClientConfig([]byte(sampleConfig), s.Host, 23456)
	return []byte("MSBOOST_CONFIG=" + base64.StdEncoding.EncodeToString(config) + "\nMSBOOST_BBR=enabled\n"), nil
}

func (g *gateRemote) Probe(ctx context.Context, host string, port int) (string, string, error) {
	return "SHA256:" + strings.Repeat("B", 43), "ssh-ed25519", nil
}

func gateEngine(remote Remote) *Engine {
	return &Engine{Remote: remote, TCPProbe: func(context.Context, string, int) string { return "reachable" }, UDPProbe: func(context.Context, []byte) string { return UDPNotTested }}
}

func deployJob(id, host string) Job {
	return Job{ID: id, Lease: "lease-" + id, Request: Request{Kind: "deploy", Mode: "fresh", SSH: testSSH(host)}, Script: testAsset(), Deadline: time.Now().Add(time.Minute).UnixMilli()}
}

func TestExecutorSlotsEngineExecuteIsRaceFree(t *testing.T) {
	// A zero Engine fills its defaults per call; concurrent calls must not
	// write shared fields (run with -race).
	shared := &Engine{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			shared.Execute(context.Background(), Job{ID: "x", Request: Request{Kind: "unsupported"}})
		}()
	}
	wg.Wait()
	if shared.Remote != nil || shared.TCPProbe != nil || shared.UDPProbe != nil || shared.Verifier != nil {
		t.Fatal("Execute wrote defaults into the shared Engine")
	}
}

func TestExecutorSlotsParseEnvironment(t *testing.T) {
	for value, want := range map[string]int{"": DefaultExecutorSlots, "1": 1, "8": 8, " 3 ": 3} {
		if got, err := ParseExecutorSlots(value); err != nil || got != want {
			t.Fatalf("%q: %d %v", value, got, err)
		}
	}
	for _, value := range []string{"0", "9", "-1", "two", "1.5"} {
		if _, err := ParseExecutorSlots(value); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
	if err := RunWithOptions(context.Background(), "http://127.0.0.1:1", strings.Repeat("t", 40), nil, RunOptions{Slots: 9}); err == nil {
		t.Fatal("invalid slot count started")
	}
}

// fakePanel serves next/heartbeat/result/progress for the client tests.
type fakePanel struct {
	t           *testing.T
	mu          sync.Mutex
	normal      []Job
	quick       []Job
	lanes       atomic.Bool
	results     map[string]int // task ID -> status answered
	reject      map[string]int // task ID -> status to answer on result
	delivered   chan string
	slotsSeen   atomic.Int32
	quickPolls  atomic.Int32
	progress    atomic.Int32
	progress404 bool
	revokeNext  atomic.Bool
	heartbeatAt chan time.Time
}

func newFakePanel(t *testing.T) *fakePanel {
	return &fakePanel{t: t, results: map[string]int{}, reject: map[string]int{}, delivered: make(chan string, 32), heartbeatAt: make(chan time.Time, 32)}
}

func (p *fakePanel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.lanes.Load() {
		w.Header().Set(ExecutorLanesHeader, "quick")
	}
	if n, err := strconv.Atoi(r.Header.Get(ExecutorSlotsHeader)); err == nil {
		p.slotsSeen.Store(int32(n))
	}
	switch r.URL.Path {
	case "/api/executor/heartbeat":
		select {
		case p.heartbeatAt <- time.Now():
		default:
		}
		w.WriteHeader(200)
	case "/api/executor/next":
		if p.revokeNext.Load() {
			w.WriteHeader(401)
			return
		}
		quick := r.URL.Query().Get("lane") == "quick"
		if quick {
			p.quickPolls.Add(1)
		}
		p.mu.Lock()
		queue := &p.normal
		if quick {
			queue = &p.quick
		}
		if len(*queue) == 0 {
			p.mu.Unlock()
			select {
			case <-time.After(1100 * time.Millisecond):
			case <-r.Context().Done():
			}
			w.WriteHeader(204)
			return
		}
		job := (*queue)[0]
		*queue = (*queue)[1:]
		p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(job)
	case "/api/executor/result":
		var out Result
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &out)
		p.mu.Lock()
		status := 200
		if s, ok := p.reject[out.ID]; ok {
			status = s
		}
		p.results[out.ID] = status
		p.mu.Unlock()
		w.WriteHeader(status)
		p.delivered <- out.ID
	case "/api/executor/progress":
		p.progress.Add(1)
		if p.progress404 {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(200)
	default:
		w.WriteHeader(404)
	}
}

func (p *fakePanel) push(quick bool, jobs ...Job) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if quick {
		p.quick = append(p.quick, jobs...)
	} else {
		p.normal = append(p.normal, jobs...)
	}
}

func waitDelivered(t *testing.T, p *fakePanel, want int, within time.Duration) []string {
	t.Helper()
	var ids []string
	deadline := time.After(within)
	for len(ids) < want {
		select {
		case id := <-p.delivered:
			ids = append(ids, id)
		case <-deadline:
			t.Fatalf("delivered %v, want %d results", ids, want)
		}
	}
	return ids
}

func TestExecutorSlotsParallelIsolationAndRevocation(t *testing.T) {
	panel := newFakePanel(t)
	panel.lanes.Store(true)
	server := httptest.NewServer(panel)
	defer server.Close()
	remote := &gateRemote{release: make(chan struct{})}
	// Slot A's result is rejected with 409; slot B must still deliver, and
	// the executor keeps claiming afterwards.
	panel.reject["job-a"] = 409
	panel.push(false, deployJob("job-a", "8.8.8.8"), deployJob("job-b", "1.1.1.1"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, server.URL, strings.Repeat("t", 40), gateEngine(remote), RunOptions{Slots: 2})
	}()
	// The first heartbeat goes out at start, not after 20 seconds.
	select {
	case <-panel.heartbeatAt:
	case <-time.After(2 * time.Second):
		t.Fatal("no initial heartbeat")
	}
	for i := 0; i < 100 && remote.running.Load() < 2; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if remote.running.Load() != 2 {
		t.Fatalf("two slots did not run in parallel: %d", remote.running.Load())
	}
	// Both slots are busy: the quick lane still finishes a fingerprint check.
	panel.push(true, Job{ID: "quick-fp", Lease: "lease-quick", Request: Request{Kind: "fingerprint", SSH: SSH{Host: "8.8.4.4", Port: 22}}, Deadline: time.Now().Add(25 * time.Second).UnixMilli()})
	if id := waitDelivered(t, panel, 1, 5*time.Second)[0]; id != "quick-fp" {
		t.Fatalf("quick lane delivered %s", id)
	}
	close(remote.release)
	got := waitDelivered(t, panel, 2, 5*time.Second)
	if !(got[0] == "job-a" || got[1] == "job-a") || !(got[0] == "job-b" || got[1] == "job-b") {
		t.Fatalf("deliveries %v", got)
	}
	select {
	case err := <-done:
		t.Fatalf("a rejected result stopped the executor: %v", err)
	default:
	}
	// The slot that got 409 keeps claiming.
	panel.push(false, deployJob("job-c", "9.9.9.9"))
	if id := waitDelivered(t, panel, 1, 5*time.Second)[0]; id != "job-c" {
		t.Fatalf("after a rejection the slot delivered %s", id)
	}
	if panel.slotsSeen.Load() != 2 || panel.progress.Load() == 0 {
		t.Fatalf("slots header %d, progress reports %d", panel.slotsSeen.Load(), panel.progress.Load())
	}
	// Only a revoked token (401) stops the executor.
	panel.revokeNext.Store(true)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "rejected") {
			t.Fatalf("revocation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("401 did not stop the executor")
	}
}

func TestExecutorSlotsRevocationWaitsForDeliveries(t *testing.T) {
	panel := newFakePanel(t)
	server := httptest.NewServer(panel)
	defer server.Close()
	remote := &gateRemote{release: make(chan struct{})}
	panel.push(false, deployJob("slow-job", "8.8.8.8"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunWithOptions(ctx, server.URL, strings.Repeat("t", 40), gateEngine(remote), RunOptions{Slots: 2})
	}()
	for i := 0; i < 100 && remote.running.Load() < 1; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	panel.revokeNext.Store(true)
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("exited before the running job delivered: %v", err)
	default:
	}
	close(remote.release)
	if id := waitDelivered(t, panel, 1, 5*time.Second)[0]; id != "slow-job" {
		t.Fatalf("delivered %s", id)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("executor did not exit after the last delivery")
	}
}

func TestExecutorSlotsQuickLaneFollowsPanelHeader(t *testing.T) {
	panel := newFakePanel(t)
	panel.progress404 = true
	server := httptest.NewServer(panel)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = RunWithOptions(ctx, server.URL, strings.Repeat("t", 40), gateEngine(&gateRemote{release: closedChannel()}), RunOptions{Slots: 1})
	}()
	time.Sleep(700 * time.Millisecond)
	if panel.quickPolls.Load() != 0 {
		t.Fatal("quick lane used without the panel's offer")
	}
	panel.lanes.Store(true)
	for i := 0; i < 200 && panel.quickPolls.Load() == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if panel.quickPolls.Load() == 0 {
		t.Fatal("quick lane not enabled after the offer")
	}
	panel.lanes.Store(false)
	time.Sleep(2500 * time.Millisecond)
	before := panel.quickPolls.Load()
	time.Sleep(2 * time.Second)
	if after := panel.quickPolls.Load(); after > before+1 {
		t.Fatalf("quick lane kept polling after the offer stopped: %d -> %d", before, after)
	}
	// An older panel answers 404 to progress; the job still completes.
	panel.push(false, deployJob("old-panel-job", "8.8.8.8"))
	if id := waitDelivered(t, panel, 1, 5*time.Second)[0]; id != "old-panel-job" {
		t.Fatalf("delivered %s", id)
	}
	panel.mu.Lock()
	status := panel.results["old-panel-job"]
	panel.mu.Unlock()
	if status != 200 {
		t.Fatalf("result status %d", status)
	}
}

func closedChannel() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func TestExecutorProgressReportsStepBoundaries(t *testing.T) {
	var mu sync.Mutex
	var phases []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		phases = append(phases, in["phase"])
		mu.Unlock()
		if in["taskId"] != "progress-job" || in["lease"] != "lease-progress-job" {
			t.Errorf("progress for the wrong task: %v", in)
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	// The engine reports its boundaries in order through the job context.
	var seen []string
	ctx := WithProgress(context.Background(), func(phase string) { seen = append(seen, phase) })
	if r := gateEngine(&gateRemote{release: closedChannel()}).Execute(ctx, deployJob("progress-job", "8.8.8.8")); r.State != "succeeded" || strings.Join(seen, ",") != "preflight,install,self_test" {
		t.Fatalf("engine phases %v, result %+v", seen, r)
	}
	// The client sends them while the job runs; reports still in flight when
	// the job ends are cancelled.
	release := make(chan struct{})
	go func() { time.Sleep(500 * time.Millisecond); close(release) }()
	c := &executorClient{client: server.Client(), base: server.URL, token: strings.Repeat("t", 40), engine: gateEngine(&gateRemote{release: release}), slots: 1, pending: map[string]string{}}
	result := c.execute(context.Background(), deployJob("progress-job", "8.8.8.8"))
	if result.State != "succeeded" {
		t.Fatalf("job: %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(phases) < 2 || phases[0] != "preflight" || phases[1] != "install" {
		t.Fatalf("phases sent %v", phases)
	}
}
