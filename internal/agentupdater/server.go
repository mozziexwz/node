package agentupdater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	maxRequestBytes   = 4096
	maxSumsBytes      = 64 << 10
	maxSigBytes       = 1024
	maxAssetBytes     = 64 << 20
	maxInstallerBytes = 1 << 20
)

// TriggerRequest is the strictly bounded payload sent by a sandboxed agent to
// the local root updater over AF_UNIX. The updater never trusts a caller-chosen
// role, download URL, checksum, server URL, or shell option.
type TriggerRequest struct {
	RequestID      string `json:"requestId"`
	TargetVersion  string `json:"targetVersion"`
	RunningVersion string `json:"runningVersion"`
}

// TriggerResponse is returned synchronously before the asynchronous download
// and install runs, so restarting the calling agent does not abort the reply.
type TriggerResponse struct {
	Accepted  bool   `json:"accepted"`
	RequestID string `json:"requestId,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
	Message   string `json:"message,omitempty"`
}

// PeerIdentity is derived by the updater from kernel SO_PEERCRED + systemd
// MainPID + /proc/<pid>/exe, never from caller-supplied JSON.
type PeerIdentity struct {
	Role        string // "executor" or "relay"
	PID         int
	ExeReplaced bool // true when /proc/<pid>/exe ends with " (deleted)" (other role already updated disk binary)
}

// PeerVerifier authenticates a Unix socket connection before any bytes are read.
type PeerVerifier func(ctx context.Context, conn net.Conn) (PeerIdentity, error)

// InstallerRunner executes the verified install-agent.sh --updater-upgrade command.
// Returned error should be non-nil when install-agent.sh fails; rolledBack reports
// whether rollback guidance/recovery occurred.
type InstallerRunner func(ctx context.Context, role, installerPath, agentPath, agentSHA256 string) (rolledBack bool, err error)

// ServerConfig configures the socket-activated root updater.
type ServerConfig struct {
	Listener           net.Listener
	StatusDir          string
	BaseURL            string
	PublicKeys         []ed25519.PublicKey
	Arch               string
	HTTPClient         *http.Client
	DiskVersion        func(ctx context.Context) (string, error)
	VerifyPeer         PeerVerifier
	RunInstaller       InstallerRunner
	IdleTimeout        time.Duration
	AllowDevRunningVer bool // test-only: allow runningVersion == "dev"
}

// Server serves verified local upgrade trigger requests and runs them serially.
// It never acquires /run/msboost-agent-install/install.lock; install-agent.sh
// is the sole holder of install.lock across install, health check, and rollback.
type Server struct {
	cfg     ServerConfig
	mu      sync.Mutex
	busy    bool
	active  map[string]string // role -> active requestId
	wg      sync.WaitGroup
	lastAct time.Time
}

func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Listener == nil {
		return nil, errors.New("listener is required")
	}
	if cfg.StatusDir == "" {
		cfg.StatusDir = DefaultStatusDir
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = ReleaseBaseURL()
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if len(cfg.PublicKeys) == 0 {
		keys, err := ReleasePublicKeys()
		if err != nil {
			return nil, err
		}
		cfg.PublicKeys = keys
	}
	if cfg.Arch == "" {
		cfg.Arch = runtime.GOARCH
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout: 180 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				if req.URL.Scheme != "https" && !strings.HasPrefix(cfg.BaseURL, "http://127.0.0.1:") {
					return errors.New("refusing non-HTTPS redirect")
				}
				return nil
			},
		}
	}
	if cfg.DiskVersion == nil {
		cfg.DiskVersion = defaultDiskVersion
	}
	if cfg.VerifyPeer == nil {
		cfg.VerifyPeer = defaultVerifyPeer
	}
	if cfg.RunInstaller == nil {
		cfg.RunInstaller = defaultRunInstaller
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Second
	}
	return &Server{cfg: cfg, active: map[string]string{}, lastAct: time.Now()}, nil
}

func defaultDiskVersion(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/local/bin/msboost-agent", "--version").Output()
	if err != nil {
		return "", errors.New("无法读取本机受管 Agent 版本")
	}
	return strings.TrimSpace(string(out)), nil
}

func defaultRunInstaller(ctx context.Context, role, installerPath, agentPath, agentSHA256 string) (bool, error) {
	// Wait briefly if another manual install holds install.lock, instead of
	// holding install.lock ourselves (which would deadlock install-agent.sh).
	cctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "/usr/bin/env", "bash", installerPath,
		"--updater-upgrade",
		"--capability", role,
		"--agent", agentPath,
		"--agent-sha256", agentSHA256,
	)
	configureInstallerCmd(cmd)
	cmd.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C",
		"MSBOOST_UPDATER_SELF=1",
	}
	return runInstallerCommand(cmd)
}

func runInstallerCommand(cmd *exec.Cmd) (bool, error) {
	var out bytes.Buffer
	lw := &limitedWriter{w: &out, n: 64 << 10}
	// Share one synchronized writer pointer so os/exec uses a single pipe for
	// both streams and direct concurrent Write calls stay serialized.
	cmd.Stdout = lw
	cmd.Stderr = lw
	err := cmd.Run()
	if err == nil {
		return false, nil
	}
	text := lw.String()
	rolledBack := strings.Contains(text, "已尝试恢复原文件与服务") || strings.Contains(text, "已尝试回滚")
	return rolledBack, errors.New(extractSafeInstallerError(text))
}

type limitedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
	n  int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w.Len() < l.n {
		remain := l.n - l.w.Len()
		if len(p) > remain {
			_, _ = l.w.Write(p[:remain])
		} else {
			_, _ = l.w.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.String()
}

func extractSafeInstallerError(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "错误：") {
			// Strip any accidental secret-like token substring just in case.
			return sanitizeMessage(strings.TrimPrefix(line, "错误："))
		}
	}
	return "安装脚本执行失败，请查看本机服务日志"
}

// Serve accepts verified connections until ctx cancels or the server has been
// idle for IdleTimeout with no in-flight upgrade work.
func (s *Server) Serve(ctx context.Context) error {
	defer s.wg.Wait()
	type acceptRes struct {
		conn net.Conn
		err  error
	}
	ch := make(chan acceptRes, 1)
	acceptOnce := func() {
		go func() {
			conn, err := s.cfg.Listener.Accept()
			ch <- acceptRes{conn, err}
		}()
	}
	acceptOnce()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = s.cfg.Listener.Close()
			return ctx.Err()
		case <-ticker.C:
			s.mu.Lock()
			idle := !s.busy && time.Since(s.lastAct) >= s.cfg.IdleTimeout
			s.mu.Unlock()
			if idle {
				_ = s.cfg.Listener.Close()
				return nil
			}
		case res := <-ch:
			if res.err != nil {
				if ctx.Err() != nil || errors.Is(res.err, net.ErrClosed) {
					return nil
				}
				return res.err
			}
			s.handleConn(ctx, res.conn)
			acceptOnce()
		}
	}
}

func writeTriggerResponse(conn net.Conn, resp TriggerResponse) {
	raw, _ := json.Marshal(resp)
	raw = append(raw, '\n')
	_, _ = conn.Write(raw)
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	// Authenticate the peer BEFORE reading any request bytes.
	peer, err := s.cfg.VerifyPeer(ctx, conn)
	if err != nil || (peer.Role != "executor" && peer.Role != "relay") {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "unauthorized_peer", Message: "拒绝非受管进程调用更新器"})
		return
	}

	raw, err := io.ReadAll(io.LimitReader(conn, maxRequestBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > maxRequestBytes {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "invalid_request", Message: "升级请求为空或超出大小限制"})
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req TriggerRequest
	if err := dec.Decode(&req); err != nil {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "invalid_request", Message: "升级请求格式无效"})
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "invalid_request", Message: "升级请求含多余数据"})
		return
	}
	if !ValidRequestID(req.RequestID) {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "invalid_request", Message: "升级请求编号无效"})
		return
	}
	if _, err := ParseSemver(req.TargetVersion); err != nil {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "invalid_version", Message: "目标版本必须为固定稳定版本 vX.Y.Z"})
		return
	}
	if cmp, err := CompareSemver(req.TargetVersion, MinUpgradeVersion); err != nil || cmp < 0 {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, ErrorCode: "version_below_floor", Message: "目标版本低于最小支持版本 " + MinUpgradeVersion})
		return
	}

	// Deduplicate already-handled requestId for this role BEFORE version checks
	// so a retried delivery after a completed upgrade remains idempotent.
	statusPath := StatusPathForRole(s.cfg.StatusDir, peer.Role)
	if prev, err := ReadStatus(statusPath); err == nil && prev.RequestID == req.RequestID && prev.TargetVersion == req.TargetVersion {
		writeTriggerResponse(conn, TriggerResponse{Accepted: true, RequestID: req.RequestID, Message: "该升级请求已处理"})
		return
	}

	// Validate running version & disk version against downgrade and dual-role rules.
	fromVer, errCode, errMsg := s.validateVersionTransition(ctx, peer, req)
	if errCode != "" {
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, RequestID: req.RequestID, ErrorCode: errCode, Message: errMsg})
		return
	}

	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, RequestID: req.RequestID, ErrorCode: "updater_busy", Message: "本机已有升级正在执行，请稍后重试"})
		return
	}
	s.busy = true
	s.active[peer.Role] = req.RequestID
	s.lastAct = time.Now()
	s.wg.Add(1)
	s.mu.Unlock()

	now := time.Now().UnixMilli()
	if err := WriteStatus(statusPath, Status{
		RequestID:     req.RequestID,
		Role:          peer.Role,
		FromVersion:   fromVer,
		TargetVersion: req.TargetVersion,
		State:         StateDownloading,
		Phase:         "downloading",
		StartedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		s.mu.Lock()
		s.busy = false
		delete(s.active, peer.Role)
		s.lastAct = time.Now()
		s.mu.Unlock()
		s.wg.Done()
		log.Printf("agent-updater: failed to persist initial status for %s (%s): %v", peer.Role, req.RequestID, err)
		writeTriggerResponse(conn, TriggerResponse{Accepted: false, RequestID: req.RequestID, ErrorCode: "status_write_failed", Message: "写入本机升级状态失败，已拒绝启动升级"})
		return
	}
	writeTriggerResponse(conn, TriggerResponse{Accepted: true, RequestID: req.RequestID})

	go func() {
		defer func() {
			s.mu.Lock()
			s.busy = false
			delete(s.active, peer.Role)
			s.lastAct = time.Now()
			s.mu.Unlock()
			s.wg.Done()
		}()
		s.executeUpgrade(ctx, peer.Role, fromVer, req, now, statusPath)
	}()
}

// validateVersionTransition distinguishes on-disk binary version from the
// caller's running version:
//   - When the caller is executing the current on-disk binary (!peer.ExeReplaced),
//     the on-disk version IS the caller's version; target must be strictly greater.
//   - When the other role on a dual-role host already replaced the shared binary
//     (peer.ExeReplaced), the caller is still running an older unlinked inode;
//     allow targetVersion > runningVersion AND targetVersion >= diskVersion so the
//     second role can catch up without ever downgrading the shared disk binary.
func (s *Server) validateVersionTransition(ctx context.Context, peer PeerIdentity, req TriggerRequest) (fromVersion, errCode, errMsg string) {
	diskVer, err := s.cfg.DiskVersion(ctx)
	if err != nil {
		return "", "disk_version_unavailable", err.Error()
	}
	diskStable := IsStableVersion(diskVer)
	runningVer := strings.TrimSpace(req.RunningVersion)

	if !peer.ExeReplaced {
		if diskStable {
			cmp, err := CompareSemver(req.TargetVersion, diskVer)
			if err != nil || cmp <= 0 {
				return "", "version_not_newer", fmt.Sprintf("目标版本 %s 必须高于当前运行版本 %s", req.TargetVersion, diskVer)
			}
			return diskVer, "", ""
		}
		if s.cfg.AllowDevRunningVer && runningVer != "" {
			return runningVer, "", ""
		}
		return "", "unrecognized_current_version", "当前 Agent 版本不是正式发布版本，请通过 SSH 手动升级"
	}

	// Dual-role catch-up path: caller's binary was replaced by the other role.
	if !IsStableVersion(runningVer) {
		if !s.cfg.AllowDevRunningVer {
			return "", "invalid_running_version", "无法确认当前角色运行版本，请通过 SSH 手动升级"
		}
	} else {
		if cmp, err := CompareSemver(req.TargetVersion, runningVer); err != nil || cmp <= 0 {
			return "", "version_not_newer", fmt.Sprintf("目标版本 %s 必须高于当前角色运行版本 %s", req.TargetVersion, runningVer)
		}
	}
	if diskStable {
		if cmp, err := CompareSemver(req.TargetVersion, diskVer); err != nil || cmp < 0 {
			return "", "downgrade_blocked", fmt.Sprintf("禁止降级：本机共享程序已升级至 %s，不能降至 %s", diskVer, req.TargetVersion)
		}
	}
	return runningVer, "", ""
}

func (s *Server) executeUpgrade(ctx context.Context, role, fromVer string, req TriggerRequest, startedAt int64, statusPath string) {
	failStatus := func(code, msg string, rolledBack bool) {
		if err := WriteStatus(statusPath, Status{
			RequestID:     req.RequestID,
			Role:          role,
			FromVersion:   fromVer,
			TargetVersion: req.TargetVersion,
			State:         StateFailed,
			Phase:         code,
			RolledBack:    rolledBack,
			ErrorCode:     code,
			Message:       msg,
			StartedAt:     startedAt,
			UpdatedAt:     time.Now().UnixMilli(),
		}); err != nil {
			log.Printf("agent-updater: CRITICAL failed to persist failed status for %s (%s): %v", role, req.RequestID, err)
		}
	}

	if len(s.cfg.PublicKeys) == 0 {
		failStatus("missing_signing_key", "未内置发布验签公钥，拒绝执行自动升级", false)
		return
	}
	if s.cfg.Arch != "amd64" && s.cfg.Arch != "arm64" {
		failStatus("unsupported_arch", "当前仅支持 amd64/arm64 架构自动升级", false)
		return
	}

	stage, err := os.MkdirTemp("", "msboost-updater-*")
	if err != nil {
		failStatus("stage_failed", "无法创建升级暂存目录", false)
		return
	}
	defer os.RemoveAll(stage)
	_ = os.Chmod(stage, 0700)

	base := s.cfg.BaseURL + "/" + req.TargetVersion
	sumsRaw, err := s.downloadBytes(ctx, base+"/SHA256SUMS", maxSumsBytes)
	if err != nil {
		failStatus("download_failed", "下载 SHA256SUMS 失败，原服务未受影响", false)
		return
	}
	sigRaw, err := s.downloadBytes(ctx, base+"/SHA256SUMS.sig", maxSigBytes)
	if err != nil {
		failStatus("signature_missing", "下载发布签名 SHA256SUMS.sig 失败，原服务未受影响", false)
		return
	}
	if err := VerifyReleaseSignature(s.cfg.PublicKeys, req.TargetVersion, sumsRaw, sigRaw); err != nil {
		failStatus("signature_invalid", err.Error()+"，原服务未受影响", false)
		return
	}
	sums, err := ParseSHA256SUMS(sumsRaw)
	if err != nil {
		failStatus("checksum_invalid", "解析校验清单失败，原服务未受影响", false)
		return
	}

	agentAsset := "msboost-agent-linux-" + s.cfg.Arch
	installerExpected, ok1 := sums["install-agent.sh"]
	agentExpected, ok2 := sums[agentAsset]
	if !ok1 || !ok2 {
		failStatus("checksum_missing", "校验清单缺少安装脚本或目标架构程序，原服务未受影响", false)
		return
	}

	installerPath := filepath.Join(stage, "install-agent.sh")
	if err := s.downloadFile(ctx, base+"/install-agent.sh", installerPath, maxInstallerBytes, 0600); err != nil {
		failStatus("download_failed", "下载安装脚本失败，原服务未受影响", false)
		return
	}
	if got, err := FileSHA256(installerPath); err != nil || got != installerExpected {
		failStatus("checksum_mismatch", "安装脚本 SHA-256 校验不匹配，原服务未受影响", false)
		return
	}

	agentPath := filepath.Join(stage, agentAsset)
	if err := s.downloadFile(ctx, base+"/"+agentAsset, agentPath, maxAssetBytes, 0700); err != nil {
		failStatus("download_failed", "下载 Agent 程序失败，原服务未受影响", false)
		return
	}
	if got, err := FileSHA256(agentPath); err != nil || got != agentExpected {
		failStatus("checksum_mismatch", "Agent 程序 SHA-256 校验不匹配，原服务未受影响", false)
		return
	}

	if err := WriteStatus(statusPath, Status{
		RequestID:     req.RequestID,
		Role:          role,
		FromVersion:   fromVer,
		TargetVersion: req.TargetVersion,
		State:         StateInstalling,
		Phase:         "installing",
		StartedAt:     startedAt,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		log.Printf("agent-updater: failed to persist installing status for %s (%s), aborting before installer run: %v", role, req.RequestID, err)
		failStatus("status_write_failed", "无法写入安装阶段状态，已中止安装，原服务未受影响", false)
		return
	}

	rolledBack, err := s.cfg.RunInstaller(ctx, role, installerPath, agentPath, agentExpected)
	if err != nil {
		log.Printf("agent-updater: %s upgrade %s -> %s failed (rolledBack=%v): %v", role, fromVer, req.TargetVersion, rolledBack, err)
		failStatus("install_failed", err.Error(), rolledBack)
		return
	}

	if err := WriteStatus(statusPath, Status{
		RequestID:     req.RequestID,
		Role:          role,
		FromVersion:   fromVer,
		TargetVersion: req.TargetVersion,
		State:         StateInstalled,
		Phase:         "installed",
		StartedAt:     startedAt,
		UpdatedAt:     time.Now().UnixMilli(),
	}); err != nil {
		// Installation already completed, but terminal state could not be
		// persisted (e.g. disk full or read-only). Leave control plane without
		// StateInstalled so it requires verification instead of guessing success.
		log.Printf("agent-updater: CRITICAL failed to persist installed status for %s (%s); result stays unknown until verified: %v", role, req.RequestID, err)
	}
}

func (s *Server) downloadBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, errors.New("响应过大或读取失败")
	}
	return data, nil
}

func (s *Server) downloadFile(ctx context.Context, rawURL, dst string, maxBytes int64, mode os.FileMode) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil || n > maxBytes {
		_ = os.Remove(dst)
		return errors.New("文件下载失败或超过大小上限")
	}
	return nil
}
