package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mozziexwz/node/internal/agentupdater"
	"github.com/mozziexwz/node/internal/buildinfo"
)

// Parallel slots and the quick lane. The executor declares its slots on
// every poll; a panel that supports the quick lane says so in a response
// header on heartbeat and next. Older panels ignore both.
const (
	ExecutorSlotsHeader  = "X-MSBOOST-Executor-Slots"
	ExecutorLanesHeader  = "X-MSBOOST-Executor-Lanes"
	MaxExecutorSlots     = 8
	DefaultExecutorSlots = 2
)

// ParseExecutorSlots reads MSBOOST_EXECUTOR_SLOTS. Empty means the default;
// anything else must be an integer from 1 to MaxExecutorSlots.
func ParseExecutorSlots(value string) (int, error) {
	if strings.TrimSpace(value) == "" {
		return DefaultExecutorSlots, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || n < 1 || n > MaxExecutorSlots {
		return 0, fmt.Errorf("MSBOOST_EXECUTOR_SLOTS must be an integer from 1 to %d", MaxExecutorSlots)
	}
	return n, nil
}

// RunOptions configures RunWithOptions.
type RunOptions struct {
	// Slots is the number of normal work loops (1–MaxExecutorSlots).
	Slots int
	// HealthPath, when set, receives an atomic JSON checkpoint after each
	// heartbeat attempt for local install/upgrade health verification.
	HealthPath string
	// UpdaterSocket and UpdaterStatusPath wire the local root agent-updater.
	UpdaterSocket     string
	UpdaterStatusPath string
	// DrainTimeout overrides DefaultUpgradeDrainTimeout (60m) in tests.
	DrainTimeout time.Duration
	// Test-only hooks for deterministic upgrade drain verification.
	UpdaterAvailable func() bool
	UpdaterTrigger   func(context.Context, agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error)
}

// Sent on every authenticated poll/heartbeat, not inferred from a release
// number. A v0.3.x executor must never receive a new relay/front task after
// the control plane starts requiring the mandatory SOCKS guard.
const FreeRelayGuardCapability = "free_relay_socks_guard"
const ScopedCleanupCapability = "scoped_relay_cleanup"
const executorCapabilitiesHeader = "X-MSBOOST-Executor-Capabilities"

// Newer capabilities use their own headers: older panels compare the header
// above for an exact value, so it must keep carrying only the guard.
const SSHKeyCapability = "ssh_key_auth"
const RelayCodeCapability = "relay_code_v1"
const SSHKeyHeader = "X-MSBOOST-SSH-Key"
const RelayCodeHeader = "X-MSBOOST-Relay-Code"

// NodeUpgradeCapability covers the "upgrade" and "fetch-config" tasks.
const NodeUpgradeCapability = "node_upgrade_v1"
const NodeUpgradeHeader = "X-MSBOOST-Node-Upgrade"

// NodeUDPCapability: the executor reads configurations that add a UDP binding
// on the TCP port, and asks the installer to serve UDP.
const NodeUDPCapability = "node_udp_v1"
const NodeUDPHeader = "X-MSBOOST-Node-UDP"

const GostUpgradeCapability = "gost_upgrade_v1"
const GostUpgradeHeader = "X-MSBOOST-Gost-Upgrade"

func setCapabilityHeaders(h http.Header) {
	h.Set(executorCapabilitiesHeader, FreeRelayGuardCapability)
	h.Set("X-MSBOOST-Scoped-Cleanup", "1")
	h.Set(SSHKeyHeader, "1")
	h.Set(RelayCodeHeader, "1")
	h.Set(RelayVerifyHeader, "1")
	if hasIPv6Route() {
		h.Set(RelayVerifyIPv6Header, "1")
	}
	h.Set(NodeUpgradeHeader, "1")
	h.Set(NodeUDPHeader, "1")
	h.Set(GostAccelerateHeader, "1")
	h.Set(GostUpgradeHeader, "1")
	h.Set("X-MSBOOST-Agent-Version", buildinfo.Version)
}

// Run is the single-slot form of RunWithOptions.
func Run(ctx context.Context, serverURL, token string, engine *Engine) error {
	return RunWithOptions(ctx, serverURL, token, engine, RunOptions{Slots: 1})
}

// RunWithOptions polls authenticated envelopes in parallel work loops. It
// never persists SSH credentials or logs task bodies. A lost completion ACK
// is safe to retry; a job is never re-executed. A rejected or expired result
// ends only that job; only a revoked token (401) stops the executor, after
// every slot finished delivering what it holds.
func RunWithOptions(ctx context.Context, serverURL, token string, engine *Engine, opts RunOptions) error {
	if opts.Slots < 1 || opts.Slots > MaxExecutorSlots {
		return fmt.Errorf("executor slots must be from 1 to %d", MaxExecutorSlots)
	}
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid server URL")
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || (u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
			return errors.New("executor requires HTTPS outside localhost")
		}
	}
	if len(token) < 32 {
		return errors.New("executor token missing or too short")
	}
	if engine == nil {
		engine = NewEngine()
	}
	drainTimeout := opts.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = DefaultUpgradeDrainTimeout
	}
	c := &executorClient{
		client:            &http.Client{Timeout: 35 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }},
		base:              strings.TrimRight(serverURL, "/"),
		token:             token,
		engine:            engine,
		slots:             opts.Slots,
		healthPath:        opts.HealthPath,
		updaterSocket:     opts.UpdaterSocket,
		updaterStatusPath: opts.UpdaterStatusPath,
		drainTimeout:      drainTimeout,
		updaterAvail:      opts.UpdaterAvailable,
		updaterTrigger:    opts.UpdaterTrigger,
		upgradeWake:       make(chan struct{}, 1),
		pending:           map[string]string{},
	}
	// Claims and heartbeats stop on revocation; executing jobs and result
	// deliveries keep the parent context so nothing in flight is cut off.
	claimCtx, stopClaims := context.WithCancel(ctx)
	defer stopClaims()
	c.stopClaims = stopClaims
	var loops sync.WaitGroup
	loops.Add(1)
	go func() { defer loops.Done(); c.heartbeats(claimCtx) }()
	loops.Add(1)
	go func() { defer loops.Done(); c.upgradeLoop(claimCtx) }()
	for i := 0; i < opts.Slots; i++ {
		loops.Add(1)
		go func() { defer loops.Done(); c.work(ctx, claimCtx, false) }()
	}
	loops.Add(1)
	go func() { defer loops.Done(); c.work(ctx, claimCtx, true) }()
	loops.Wait()
	if c.revoked.Load() {
		return errors.New("executor token rejected or disabled")
	}
	return ctx.Err()
}

type executorClient struct {
	client            *http.Client
	base              string
	token             string
	engine            *Engine
	slots             int
	healthPath        string
	updaterSocket     string
	updaterStatusPath string
	drainTimeout      time.Duration
	updaterAvail      func() bool
	updaterTrigger    func(context.Context, agentupdater.TriggerRequest) (agentupdater.TriggerResponse, error)
	stopClaims        context.CancelFunc
	revoked           atomic.Bool
	// quick is true while the panel's last response offered the quick lane.
	quick atomic.Bool
	// upgradePanelOK is true once the panel advertises X-MSBOOST-Agent-Upgrade: 1.
	upgradePanelOK atomic.Bool
	// upgradePending is true while the panel advertises a blocking upgrade via header.
	upgradePending atomic.Bool
	upgradeWake    chan struct{}
	// drainActive pauses new job claims while an upgrade waits for in-flight jobs.
	drainActive atomic.Bool
	activeJobs  atomic.Int32
	// progressOff is set once the panel answers 404 (an older panel).
	progressOff atomic.Bool
	mu          sync.Mutex
	pending     map[string]string // task ID -> lease awaiting result ACK
}

func (c *executorClient) request(ctx context.Context, method, path string, body []byte) *http.Request {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setCapabilityHeaders(req.Header)
	if c.updaterReady() {
		req.Header.Set(AgentUpgradeHeader, "1")
	}
	req.Header.Set(ExecutorSlotsHeader, strconv.Itoa(c.slots))
	return req
}

// observeLanes re-reads the quick-lane offer from every heartbeat and next
// answer. A panel that stops sending it (for example after a downgrade)
// disables the quick lane at once; a job already claimed still finishes.
func (c *executorClient) observeLanes(response *http.Response) {
	if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusNoContent {
		c.quick.Store(response.Header.Get(ExecutorLanesHeader) == "quick")
		c.upgradePanelOK.Store(response.Header.Get(PanelAgentUpgradeHeader) == "1")
		pending := response.Header.Get(PanelAgentUpgradePendingHeader) == "1"
		c.upgradePending.Store(pending)
		if pending && c.upgradeWake != nil {
			select {
			case c.upgradeWake <- struct{}{}:
			default:
			}
		}
	}
}

func (c *executorClient) revoke() {
	if c.revoked.CompareAndSwap(false, true) {
		log.Print("executor token rejected or disabled; finishing deliveries in progress before exit")
	}
	c.stopClaims()
}

// heartbeats sends one at start, so the quick lane is known within a second,
// then every 20 seconds: one empty heartbeat, or one per result awaiting ACK.
func (c *executorClient) heartbeats(ctx context.Context) {
	recordHealth := func(status string) {
		if c.healthPath == "" {
			return
		}
		_ = writeExecutorHealth(c.healthPath, ExecutorHealth{
			InvocationID: os.Getenv("INVOCATION_ID"),
			ServerURL:    c.base,
			Version:      buildinfo.Version,
			Status:       status,
			ObservedAt:   time.Now().UnixMilli(),
		})
	}
	send := func(status map[string]any) bool {
		body, _ := json.Marshal(status)
		response, err := c.client.Do(c.request(ctx, http.MethodPost, "/api/executor/heartbeat", body))
		if err != nil {
			recordHealth("sync_error")
			return false
		}
		c.observeLanes(response)
		code := response.StatusCode
		response.Body.Close()
		switch code {
		case http.StatusOK, http.StatusNoContent:
			recordHealth("online")
			return true
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusConflict:
			recordHealth("auth_error")
			return false
		default:
			recordHealth("sync_error")
			return false
		}
	}
	for {
		c.mu.Lock()
		waiting := make(map[string]string, len(c.pending))
		for id, lease := range c.pending {
			waiting[id] = lease
		}
		c.mu.Unlock()
		ok := true
		if len(waiting) == 0 {
			ok = send(map[string]any{})
		}
		for id, lease := range waiting {
			if !send(map[string]any{"taskId": id, "lease": lease, "waitingResult": true}) {
				ok = false
			}
		}
		wait := 20 * time.Second
		if !ok {
			wait = 5 * time.Second
		}
		if !waitContext(ctx, wait) {
			return
		}
	}
}

// work is one claim loop. The quick loop claims only short read-only jobs
// and idles while the panel does not offer the quick lane.
func (c *executorClient) work(ctx, claimCtx context.Context, quick bool) {
	path := "/api/executor/next"
	if quick {
		path += "?lane=quick"
	}
	for claimCtx.Err() == nil {
		if c.drainActive.Load() {
			if !waitContext(claimCtx, 500*time.Millisecond) {
				return
			}
			continue
		}
		if quick && !c.quick.Load() {
			if !waitContext(claimCtx, time.Second) {
				return
			}
			continue
		}
		started := time.Now()
		resp, err := c.client.Do(c.request(claimCtx, http.MethodGet, path, nil))
		if err != nil {
			if !waitContext(claimCtx, 3*time.Second) {
				return
			}
			continue
		}
		c.observeLanes(resp)
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			c.revoke()
			return
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			// A full executor gets an immediate 204; do not spin on it.
			if resp.StatusCode != http.StatusNoContent || time.Since(started) < time.Second {
				if !waitContext(claimCtx, 3*time.Second) {
					return
				}
			}
			continue
		}
		var job Job
		err = json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&job)
		resp.Body.Close()
		if err != nil {
			continue
		}
		c.activeJobs.Add(1)
		result := c.execute(ctx, job)
		body, _ := json.Marshal(result)
		c.mu.Lock()
		c.pending[result.ID] = result.Lease
		c.mu.Unlock()
		// A per-job memory outbox. No SSH secrets or result configuration is
		// written to disk. Never replay execution.
		err = deliverResult(ctx, c.client, c.base, c.token, body, resultRetryPolicy{maxAge: 30 * time.Minute, now: time.Now, wait: waitContext})
		c.mu.Lock()
		delete(c.pending, result.ID)
		c.mu.Unlock()
		c.activeJobs.Add(-1)
		switch {
		case errors.Is(err, errResultUnauthorized):
			c.revoke()
			return
		case err != nil && ctx.Err() == nil:
			// Only this job ends; the slot keeps working.
			log.Printf("task %s: %v", job.ID, err)
		}
	}
}

// execute runs one job with its own progress reporter, which is cancelled
// as soon as the job returns.
func (c *executorClient) execute(ctx context.Context, job Job) Result {
	deadline := time.UnixMilli(job.Deadline)
	if time.Until(deadline) > 45*time.Minute {
		deadline = time.Now().Add(45 * time.Minute)
	}
	jobCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	progressCtx, stopProgress := context.WithCancel(jobCtx)
	phases := make(chan string, 8)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for phase := range phases {
			c.reportProgress(progressCtx, job, phase)
		}
	}()
	jobCtx = WithProgress(jobCtx, func(phase string) {
		select {
		case phases <- phase:
		default:
		}
	})
	result := c.engine.Execute(jobCtx, job)
	stopProgress()
	close(phases)
	<-sent
	return result
}

// reportProgress is best effort: five seconds, no retry, never blocking the
// job or changing its result. An older panel answers 404 and is not asked
// again.
func (c *executorClient) reportProgress(ctx context.Context, job Job, phase string) {
	if c.progressOff.Load() || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"taskId": job.ID, "lease": job.Lease, "phase": phase})
	response, err := c.client.Do(c.request(ctx, http.MethodPost, "/api/executor/progress", body))
	if err != nil {
		return
	}
	if response.StatusCode == http.StatusNotFound {
		c.progressOff.Store(true)
	}
	response.Body.Close()
}

var (
	errResultUnauthorized = errors.New("result delivery unauthorized; executor token revoked")
	errResultRejected     = errors.New("result delivery rejected; remote operation was not repeated; check the original task and VPS before releasing its hold")
)

type resultRetryPolicy struct {
	maxAge time.Duration
	now    func() time.Time
	wait   func(context.Context, time.Duration) bool
}

func deliverResult(ctx context.Context, client *http.Client, base, token string, body []byte, p resultRetryPolicy) error {
	deadline := p.now().Add(p.maxAge)
	delay := time.Second
	for ctx.Err() == nil {
		remaining := deadline.Sub(p.now())
		if remaining <= 0 {
			break
		}
		requestCtx, cancel := context.WithTimeout(ctx, remaining)
		req, _ := http.NewRequestWithContext(requestCtx, http.MethodPost, base+"/api/executor/result", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		cancel()
		if err == nil {
			status := response.StatusCode
			response.Body.Close()
			if status == http.StatusOK {
				return nil
			}
			if status == http.StatusUnauthorized {
				return errResultUnauthorized
			}
			if status == 403 || status == 409 || status == 400 || status == 413 {
				return errResultRejected
			}
		}
		remaining = deadline.Sub(p.now())
		if delay > remaining {
			delay = remaining
		}
		if delay <= 0 || !p.wait(ctx, delay) {
			break
		}
		delay *= 2
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("result delivery expired after 30 minutes; remote operation was not repeated; check the task and VPS, and recover configuration from the VPS if needed")
}
func RequestlessJob(j Job) Job { j.Request = Request{}; j.Script = Asset{}; return j }
func waitContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
