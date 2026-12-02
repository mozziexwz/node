package relayruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mozziexwz/node/internal/relayfirewall"
)

type process struct {
	rule            Rule
	epoch           string
	cmd             *exec.Cmd
	cancel          context.CancelFunc
	guard           *socksGuard
	ack             Ack
	traffic         Traffic
	expires         time.Time
	done            chan struct{}
	stopping        bool
	startedAt       int64
	readyAt         time.Time
	exitedAt        time.Time
	v2BillingPeriod string
	serviceReady    bool
	firewallStatus  string
	udpGuard        *udpGuard
	// Cumulative observer totals of the TCP [0] and UDP [1] services, each
	// input then output, and the TCP service's current connections.
	serviceBytes [2][2]int64
	connections  int64
}

// observed records one service's cumulative totals and returns the totals of
// the whole process; fresh is false for a snapshot to skip. Each service only
// grows within a process, so the sum only grows.
//
// Observer posts can arrive out of order. A snapshot of the same service that
// is behind the recorded one in both directions, but by less than half, is a
// late copy: it is skipped instead of being taken for a counter reset that
// would degrade the node's accounting for good. A larger drop, or one counter
// up while the other goes down, is a real reset and still reaches the traffic
// checks as a smaller sum. A negative counter is never stored: it yields -1.
func (p *process) observed(udp bool, input, output, connections int64) (in, out, conns int64, fresh bool) {
	i := 0
	if udp {
		i = 1
	}
	if input < 0 || output < 0 {
		return -1, -1, p.connections, true
	}
	last := p.serviceBytes[i]
	if (input < last[0] || output < last[1]) && input <= last[0] && output <= last[1] && input >= last[0]-last[0]/2 && output >= last[1]-last[1]/2 {
		return 0, 0, 0, false
	}
	if !udp {
		p.connections = connections
	}
	p.serviceBytes[i] = [2]int64{input, output}
	return saturatingTraffic(p.serviceBytes[0][0], p.serviceBytes[1][0]), saturatingTraffic(p.serviceBytes[0][1], p.serviceBytes[1][1]), p.connections, true
}

type runtimeState struct {
	mu                sync.Mutex
	cfg               Config
	processes         map[string]*process
	pending           map[string]Traffic
	journal           string
	observerToken     string
	observerURL       string
	v2                *v2RuntimeState
	v2Traffic         *v2TrafficState
	firewallReporting bool
}

func randomID() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func atomicPrivateJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".msboost-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}

type controlHTTPError struct{ Code int }

func (e controlHTTPError) Error() string {
	return fmt.Sprintf("control server returned HTTP %d", e.Code)
}

func call(ctx context.Context, cfg Config, token, path string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfg.ServerURL, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return controlHTTPError{Code: resp.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
}

// GostConfig contains fixed GOST v3 TCP forwarding, service-level byte limits,
// upstream source ACLs and the cumulative observer. No arbitrary config input
// or shell is accepted from an HTTP request.
func GostConfig(rule Rule, observerURL string) ([]byte, error) {
	return gostConfig(rule, observerURL, gostTLSFiles{})
}
func gostConfig(rule Rule, observerURL string, tlsFiles gostTLSFiles) ([]byte, error) {
	listen := fmt.Sprintf(":%d", rule.ListenPort)
	return gostConfigAt(rule, observerURL, tlsFiles, listen, listen)
}
func gostConfigAt(rule Rule, observerURL string, tlsFiles gostTLSFiles, listenAddress, udpListenAddress string) ([]byte, error) {
	if (rule.Protocol != "tcp" && rule.Protocol != "tls") || rule.ListenPort < 1 || rule.ListenPort > 65535 || rule.RateMbps < 1 || rule.RateMbps > 100000 || len(rule.Targets) < 1 || len(rule.Targets) > 8 {
		return nil, errors.New("invalid fixed forwarding rule")
	}
	if rule.Protocol == "tls" && (tlsFiles.certificate == "" || tlsFiles.key == "") {
		return nil, errors.New("TLS listener requires provisioned identity")
	}
	if len(rule.TargetTLS) > 0 && (len(rule.TargetTLS) != len(rule.Targets) || len(tlsFiles.cas) != len(rule.Targets)) {
		return nil, errors.New("TLS peer count mismatch")
	}
	if rule.Strategy != "round" && rule.Strategy != "rand" && rule.Strategy != "fifo" {
		return nil, errors.New("invalid selector strategy")
	}
	nodes := []map[string]any{}
	for i, target := range rule.Targets {
		host, p, err := net.SplitHostPort(target)
		if err != nil || host == "" {
			return nil, errors.New("invalid forwarding target")
		}
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid target port")
		}
		node := map[string]any{"name": fmt.Sprintf("target-%d", i), "addr": target}
		if len(rule.TargetTLS) > 0 {
			node["connector"] = map[string]any{"type": "forward"}
			node["dialer"] = map[string]any{"type": "tls", "tls": map[string]any{"caFile": tlsFiles.cas[i], "secure": true, "serverName": rule.TargetTLS[i].ServerName, "options": map[string]any{"minVersion": "VersionTLS12"}}}
		}
		nodes = append(nodes, node)
	}
	service := map[string]any{"name": rule.ID, "addr": listenAddress, "handler": map[string]any{"type": "tcp"}, "listener": map[string]any{"type": "tcp"}, "forwarder": map[string]any{"nodes": nodes, "selector": map[string]any{"strategy": rule.Strategy, "maxFails": 1, "failTimeout": "10s"}}, "limiter": "rate", "observer": "observer", "metadata": map[string]any{"enableStats": true, "observer.period": "1s", "observer.resetTraffic": false}}
	bytesPerSecond := rule.RateMbps * 1000000 / 8
	config := map[string]any{"services": []any{service}, "limiters": []any{map[string]any{"name": "rate", "limits": []string{fmt.Sprintf("$ %dB %dB", bytesPerSecond, bytesPerSecond)}}}, "observers": []any{map[string]any{"name": "observer", "plugin": map[string]any{"type": "http", "addr": observerURL, "timeout": "3s"}}}}
	if len(rule.TargetTLS) > 0 {
		delete(service, "forwarder")
		service["handler"] = map[string]any{"type": "tcp", "chain": "next"}
		config["chains"] = []any{map[string]any{"name": "next", "hops": []any{map[string]any{"name": "next-hop", "nodes": nodes, "selector": map[string]any{"strategy": rule.Strategy, "maxFails": 1, "failTimeout": "10s"}}}}}
	}
	if rule.Protocol == "tls" {
		service["listener"] = map[string]any{"type": "tls", "tls": map[string]any{"certFile": tlsFiles.certificate, "keyFile": tlsFiles.key, "options": map[string]any{"minVersion": "VersionTLS12"}}}
	}
	if len(rule.AllowedSources) > 0 {
		for _, ip := range rule.AllowedSources {
			if net.ParseIP(ip) == nil {
				return nil, errors.New("invalid upstream source IP")
			}
		}
		service["admission"] = "upstream"
		config["admissions"] = []any{map[string]any{"name": "upstream", "whitelist": true, "matchers": rule.AllowedSources}}
	}
	if rule.UDP {
		// Keepalive keeps one channel per client for Mieru's heartbeats; without
		// it GOST closes the channel after the first reply. Hops are plain UDP.
		// The limiter is separate: sharing TCP's starves UDP when both are used.
		udpNodes := make([]map[string]any, len(rule.Targets))
		for i, target := range rule.Targets {
			udpNodes[i] = map[string]any{"name": fmt.Sprintf("target-%d", i), "addr": target}
		}
		udp := map[string]any{"name": rule.ID + "/udp", "addr": udpListenAddress, "handler": map[string]any{"type": "udp"}, "listener": map[string]any{"type": "udp", "metadata": map[string]any{"keepalive": true, "ttl": "30s"}}, "forwarder": map[string]any{"nodes": udpNodes, "selector": map[string]any{"strategy": rule.Strategy, "maxFails": 1, "failTimeout": "10s"}}, "limiter": "rate-udp", "observer": "observer", "metadata": map[string]any{"enableStats": true, "observer.period": "1s", "observer.resetTraffic": false}}
		if admission, ok := service["admission"]; ok {
			udp["admission"] = admission
		}
		config["services"] = []any{service, udp}
		config["limiters"] = append(config["limiters"].([]any), map[string]any{"name": "rate-udp", "limits": []string{fmt.Sprintf("$ %dB %dB", bytesPerSecond, bytesPerSecond)}})
	}
	return json.MarshalIndent(config, "", "  ")
}

func (s *runtimeState) persistLocked() error { return atomicPrivateJSON(s.journal, s.pending) }
func (s *runtimeState) observer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Query().Get("token") != s.observerToken {
		http.Error(w, "forbidden", 403)
		return
	}
	var in struct {
		Events []struct {
			Kind    string `json:"kind"`
			Service string `json:"service"`
			Type    string `json:"type"`
			Status  struct {
				State   string `json:"state"`
				Message string `json:"msg"`
			} `json:"status"`
			Stats struct {
				InputBytes   int64 `json:"inputBytes"`
				OutputBytes  int64 `json:"outputBytes"`
				CurrentConns int64 `json:"currentConns"`
			} `json:"stats"`
		} `json:"events"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "invalid event", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, event := range in.Events {
		id, udp := strings.CutSuffix(event.Service, "/udp")
		p := s.processes[id]
		if p == nil || r.URL.Query().Get("epoch") != p.epoch || udp && !p.rule.UDP {
			continue
		}
		if event.Kind != "service" {
			continue
		}
		switch event.Type {
		case "status":
			// Only the TCP service decides the rule's state; UDP is best effort.
			if p.stopping || udp {
				continue
			}
			switch event.Status.State {
			case "running":
				p.serviceReady = true
				p.ack.State = "ready"
				p.ack.Message = "GOST listener bound; public reachability not independently verified"
				s.refreshFirewallLocked(p)
				if p.ack.State == "ready" && p.readyAt.IsZero() {
					p.readyAt = time.Now()
				}
			case "failed":
				p.readyAt = time.Time{}
				p.ack.State = "failed"
				p.ack.Message = "GOST service failed"
			case "closed":
				// A service event cannot prove the child has exited.
				p.readyAt = time.Time{}
				p.ack.State = "failed"
			}
		case "stats":
			input, output, connections, fresh := p.observed(udp, event.Stats.InputBytes, event.Stats.OutputBytes, event.Stats.CurrentConns)
			if !fresh {
				continue
			}
			// Statistics come only from a running service. If GOST's single
			// "running" event was missed, the TCP service's statistics prove
			// it is listening, so the rule does not stay pending for good.
			if !udp && !p.stopping && !p.serviceReady && p.ack.State == "pending" {
				p.serviceReady = true
				p.ack.State = "ready"
				p.ack.Message = "GOST listener bound; public reachability not independently verified"
				s.refreshFirewallLocked(p)
				if p.ack.State == "ready" && p.readyAt.IsZero() {
					p.readyAt = time.Now()
				}
			}
			if s.cfg.OfflinePolicy == KeepLast {
				s.recordV2TrafficLocked(p, input, output, connections, time.Now().UnixMilli())
				if input >= p.traffic.InputBytes && output >= p.traffic.OutputBytes && connections >= 0 {
					p.traffic.InputBytes, p.traffic.OutputBytes, p.traffic.Connections = input, output, connections
				}
				continue
			}
			if input < p.traffic.InputBytes || output < p.traffic.OutputBytes {
				continue
			}
			p.traffic.Sequence++
			p.traffic.InputBytes = input
			p.traffic.OutputBytes = output
			p.traffic.Connections = connections
			s.pending[p.epoch] = p.traffic
		}
	}
	if s.cfg.OfflinePolicy != KeepLast {
		if err := s.persistLocked(); err != nil {
			http.Error(w, "journal unavailable", 503)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"ok":true}`)
}

func (s *runtimeState) refreshFirewallLocked(p *process) {
	if s.cfg.FirewallStatusPath == "" || p == nil || !p.serviceReady || p.stopping || processDone(p) || p.ack.State == "failed" {
		return
	}
	p.firewallStatus = relayfirewall.Check(s.cfg.FirewallStatusPath, os.Getpid(), relayfirewall.ProcessStart(os.Getpid()), p.rule.ListenPort, time.Now())
	if p.firewallStatus == "ready" {
		p.ack.State = "ready"
		p.ack.Message = "Listener and local firewall ready; public reachability not independently verified"
		if p.readyAt.IsZero() {
			p.readyAt = time.Now()
		}
	} else {
		// Keep an already-running forward alive if maintenance evidence becomes
		// stale. Never restart its listener just to repair a firewall or report.
		p.ack.State = "pending"
		p.ack.Message = "Waiting for local firewall maintenance; check msboost-relay-firewall.service"
	}
}
func (s *runtimeState) stopLocked(id string) {
	p := s.processes[id]
	if p == nil {
		return
	}
	if p.stopping {
		return
	}
	select {
	case <-p.done:
		p.stopping = true
		p.ack.State = "stopped"
		return
	default:
	}
	p.cancel()
	if p.guard != nil {
		p.guard.close()
	}
	if p.udpGuard != nil {
		p.udpGuard.close()
	}
	p.stopping = true
	p.ack.State = "stopping"
	p.ack.Message = "rule removed or lease expired"
}
func (s *runtimeState) startLocked(ctx context.Context, rule Rule) error {
	prepared, err := s.prepareProcess(rule)
	if err != nil {
		return err
	}
	return s.startPreparedLocked(ctx, rule, prepared)
}

type preparedProcess struct {
	epoch, path    string
	cleanupTLS     func()
	backend        net.Listener
	backendAddr    string
	udpBackend     *net.UDPConn
	udpBackendAddr string
}

// releaseBackends frees the reserved loopback ports just before GOST binds them.
func (p *preparedProcess) releaseBackends() {
	if p.backend != nil {
		_ = p.backend.Close()
		p.backend = nil
	}
	if p.udpBackend != nil {
		_ = p.udpBackend.Close()
		p.udpBackend = nil
	}
}

func (p *preparedProcess) cleanup() {
	p.releaseBackends()
	p.cleanupTLS()
	_ = os.Remove(p.path)
}

// publicPortsLocked lists the public ports of every other rule this node
// runs or is configured to run.
func (s *runtimeState) publicPortsLocked(except string) []int {
	var ports []int
	for id, p := range s.processes {
		if id != except && p != nil {
			ports = append(ports, p.rule.ListenPort)
		}
	}
	if s.v2 != nil {
		for id, record := range s.v2.disk.Records {
			if id != except && record.Command.Rule != nil {
				ports = append(ports, record.Command.Rule.ListenPort)
			}
		}
	}
	return ports
}

func (s *runtimeState) prepareProcess(rule Rule) (*preparedProcess, error) {
	epoch := randomID()
	if _, err := parseGuardSources(rule.AllowedSources); err != nil {
		return nil, err
	}
	others := s.publicPortsLocked(rule.ID)
	backend, err := reserveGuardBackend(rule.ListenPort, others...)
	if err != nil {
		return nil, err
	}
	prepared := &preparedProcess{epoch: epoch, cleanupTLS: func() {}, backend: backend, backendAddr: backend.Addr().String()}
	backendRule := rule
	backendRule.ListenPort = backend.Addr().(*net.TCPAddr).Port
	if rule.UDP {
		// A UDP port GOST cannot bind would end the whole process, TCP included,
		// so it is reserved here like the TCP one.
		if prepared.udpBackend, err = reserveUDPBackend(rule.ListenPort, others...); err != nil {
			prepared.releaseBackends()
			return nil, err
		}
		prepared.udpBackendAddr = prepared.udpBackend.LocalAddr().String()
	}
	if rule.Protocol == "tls" {
		// Terminate inter-node TLS in the Agent guard, then screen the cleartext
		// before passing it to loopback-only GOST. The externally pinned node
		// identity remains unchanged.
		if _, err := tls.X509KeyPair([]byte(rule.TLSCertificate), []byte(rule.TLSPrivateKey)); err != nil {
			prepared.releaseBackends()
			return nil, errors.New("invalid TLS node identity")
		}
		backendRule.Protocol = "tcp"
		backendRule.TLSCertificate, backendRule.TLSPrivateKey = "", ""
	}
	// The public guard enforces the original source ACL. GOST must be reachable
	// only from that local guard, never directly from the network.
	backendRule.AllowedSources = []string{"127.0.0.1"}
	raw, cleanupTLS, err := prepareGostConfig(backendRule, s.observerURL+"&epoch="+epoch, s.cfg.StateDir, prepared.backendAddr, prepared.udpBackendAddr)
	if err != nil {
		prepared.releaseBackends()
		cleanupTLS()
		return nil, err
	}
	prepared.cleanupTLS = cleanupTLS
	prepared.path = filepath.Join(s.cfg.StateDir, "rule-"+epoch+".json")
	if err = os.WriteFile(prepared.path, raw, 0600); err != nil {
		prepared.releaseBackends()
		cleanupTLS()
		return nil, err
	}
	return prepared, nil
}

func (s *runtimeState) startPreparedLocked(ctx context.Context, rule Rule, prepared *preparedProcess) error {
	epoch, path, cleanupTLS := prepared.epoch, prepared.path, prepared.cleanupTLS
	guard, err := newSocksGuard(rule, prepared.backendAddr)
	if err != nil {
		prepared.cleanup()
		return err
	}
	var udp *udpGuard
	if rule.UDP {
		if udp, err = newUDPGuard(rule, prepared.udpBackendAddr); err != nil {
			guard.close()
			prepared.cleanup()
			return err
		}
	}
	prepared.releaseBackends()
	child, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(child, s.cfg.GostBinary, "-C", path)
	protectChild(cmd)
	p := &process{rule: rule, epoch: epoch, cmd: cmd, cancel: cancel, guard: guard, udpGuard: udp, ack: Ack{ID: rule.ID, Version: rule.Version, State: "pending"}, traffic: Traffic{ID: rule.ID, Version: rule.Version, Epoch: epoch, EntitlementVersion: rule.EntitlementVersion}, expires: time.Now().Add(30 * time.Second), done: make(chan struct{}), startedAt: time.Now().UnixMilli()}
	s.processes[rule.ID] = p
	// Logging is not forwarded to the control plane; target details are private.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		guard.close()
		if udp != nil {
			udp.close()
		}
		cleanupTLS()
		cancel()
		os.Remove(path)
		p.ack.State = "failed"
		p.ack.Message = "cannot start GOST; check binary and permissions"
		close(p.done)
		return err
	}
	guard.serve(child)
	if udp != nil {
		udp.serve(child)
	}
	go func() {
		// The guard owns the public port. If it ever stops while GOST still
		// runs, end the process: it then reports failed and reconciliation
		// starts the rule again, instead of a "ready" rule nobody can reach.
		select {
		case <-guard.done:
			cancel()
		case <-p.done:
		}
	}()
	go func() {
		err := cmd.Wait()
		guard.close()
		guard.wait()
		if udp != nil {
			udp.close()
			udp.wait()
		}
		cleanupTLS()
		os.Remove(path)
		s.mu.Lock()
		p.exitedAt = time.Now()
		if p.stopping {
			p.ack.State = "stopped"
		} else {
			p.ack.State = "failed"
			if err == nil {
				p.ack.Message = "GOST exited unexpectedly"
			} else {
				p.ack.Message = "GOST exited; check port conflicts and configuration"
			}
		}
		close(p.done)
		s.mu.Unlock()
	}()
	return nil
}

func Run(ctx context.Context, cfg Config) error {
	if cfg.OfflinePolicy == "" {
		cfg.OfflinePolicy = KeepLast
	}
	if cfg.OfflinePolicy != KeepLast {
		return errors.New("offline policy must be keep_last; upgrade legacy nodes before connecting")
	}
	if runtime.GOOS != "linux" {
		return errors.New("production relay runtime requires Linux process-death protection")
	}
	parsed, err := url.Parse(cfg.ServerURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Scheme != "https" && !(parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || net.ParseIP(parsed.Hostname()) != nil && net.ParseIP(parsed.Hostname()).IsLoopback())) {
		return errors.New("relay control URL must use HTTPS (HTTP only on loopback)")
	}
	if cfg.OfflinePolicy == KeepLast && (parsed.Opaque != "" || parsed.ForceQuery || parsed.RawPath != "" || parsed.Path != "" && parsed.Path != "/") {
		return errors.New("v2 control URL must be an origin")
	}
	if cfg.StateDir == "" {
		return errors.New("relay state directory is required")
	}
	if err := ensureV2StateDir(cfg.StateDir); err != nil {
		return err
	}
	if cfg.OfflinePolicy == KeepLast {
		unlock, err := lockV2StateDir(cfg.StateDir)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if cfg.GostBinary == "" {
		cfg.GostBinary = "gost"
	}
	if _, err = exec.LookPath(cfg.GostBinary); err != nil {
		return errors.New("GOST v3 binary is required")
	}
	if err = os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return err
	}
	tokenPath := filepath.Join(cfg.StateDir, "relay-token.json")
	var token struct {
		Token   string `json:"token"`
		AgentID string `json:"agentId"`
	}
	if cfg.OfflinePolicy == KeepLast {
		// A root-authorized recovery persists credential and epoch together with
		// runtime intent. Prefer that atomic checkpoint over the original token
		// file, including after a crash between persistence and the live swap.
		var trusted v2DiskState
		if err := readV2PrivateJSON(filepath.Join(cfg.StateDir, v2StateFile), &trusted); err == nil {
			if trusted.ManagementToken != "" {
				if trusted.Schema != ProtocolV2 || trusted.OfflinePolicy != KeepLast || !validV2ID(trusted.AgentID) || !validRecoveryOrigin(trusted.ServerURL) || !validRecoveryToken(trusted.ManagementToken) || validateV2RecoveryCheckpoint(trusted) != nil {
					return errors.New("invalid trusted v2 credential checkpoint")
				}
				cfg.ServerURL, token.AgentID, token.Token = trusted.ServerURL, trusted.AgentID, trusted.ManagementToken
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot read trusted v2 credential checkpoint")
		}
		if token.Token == "" {
			if err := readV2PrivateJSON(tokenPath, &token); err != nil && !errors.Is(err, os.ErrNotExist) {
				return errors.New("v2 token file is not trusted private state")
			}
		}
	}
	if token.Token == "" {
		if cfg.EnrollmentToken == "" {
			return errors.New("first registration needs --enrollment-token")
		}
		var attempt struct {
			RequestID string `json:"requestId"`
		}
		attemptPath := filepath.Join(cfg.StateDir, "relay-enrollment.json")
		if err := readV2PrivateJSON(attemptPath, &attempt); errors.Is(err, os.ErrNotExist) {
			attempt.RequestID = randomID()
			if err := writeV2PrivateJSON(attemptPath, attempt); err != nil {
				return err
			}
		} else if err != nil || !validV2ID(attempt.RequestID) {
			return errors.New("invalid registration retry state")
		}
		if err := call(ctx, cfg, "", "/api/relay-agent/register", map[string]string{"enrollmentToken": cfg.EnrollmentToken, "requestId": attempt.RequestID}, &token); err != nil {
			return err
		}
		writeToken := atomicPrivateJSON
		if cfg.OfflinePolicy == KeepLast {
			writeToken = writeV2PrivateJSON
		}
		if err := writeToken(tokenPath, token); err != nil {
			return err
		}
	}
	return runV2(ctx, cfg, token.AgentID, token.Token)
}
