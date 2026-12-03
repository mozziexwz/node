package agentupdater

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSemverAndRequestValidation(t *testing.T) {
	for _, valid := range []string{"v0.0.0", "v2.20.0", "v2.20.1", "v10.20.30"} {
		if !IsStableVersion(valid) {
			t.Fatalf("expected valid semver %q", valid)
		}
	}
	for _, invalid := range []string{"", "2.20.0", "v02.20.0", "v2.020.0", "v2.20.0-dev", "v2.20", "v2.20.0.1", "v-1.0.0"} {
		if IsStableVersion(invalid) {
			t.Fatalf("expected invalid semver %q", invalid)
		}
	}
	if cmp, err := CompareSemver("v2.20.0", "v2.20.1"); err != nil || cmp != -1 {
		t.Fatalf("expected -1, got %d, %v", cmp, err)
	}
	if cmp, err := CompareSemver("v2.21.0", "v2.20.99"); err != nil || cmp != 1 {
		t.Fatalf("expected +1, got %d, %v", cmp, err)
	}
	if cmp, err := CompareSemver("v2.20.0", "v2.20.0"); err != nil || cmp != 0 {
		t.Fatalf("expected 0, got %d, %v", cmp, err)
	}
	if !ValidRequestID("upg_0123456789abcdef") || ValidRequestID("short") || ValidRequestID("bad/id/123456") {
		t.Fatal("ValidRequestID check failed")
	}
}

func TestEd25519ReleaseSignatureAndCrossVersionReplay(t *testing.T) {
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sums := []byte(strings.Repeat("a", 64) + "  install-agent.sh\n" + strings.Repeat("b", 64) + "  msboost-agent-linux-amd64\n")
	sig1, err := SignRelease(priv1, "v2.20.1", sums)
	if err != nil {
		t.Fatal(err)
	}

	// Valid signature verified with primary or rotated key set.
	if err := VerifyReleaseSignature([]ed25519.PublicKey{pub1, pub2}, "v2.20.1", sums, sig1); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	sig2, _ := SignRelease(priv2, "v2.20.1", sums)
	if err := VerifyReleaseSignature([]ed25519.PublicKey{pub1, pub2}, "v2.20.1", sums, sig2); err != nil {
		t.Fatalf("rotation key signature rejected: %v", err)
	}

	// Cross-version replay must fail even with identical SHA256SUMS bytes.
	if err := VerifyReleaseSignature([]ed25519.PublicKey{pub1}, "v2.20.2", sums, sig1); err == nil {
		t.Fatal("cross-version signature replay was accepted")
	}
	// Tampered SHA256SUMS must fail.
	tampered := append([]byte(nil), sums...)
	tampered[0] = 'c'
	if err := VerifyReleaseSignature([]ed25519.PublicKey{pub1}, "v2.20.1", tampered, sig1); err == nil {
		t.Fatal("tampered SHA256SUMS was accepted")
	}
	// Empty key set fails closed.
	if err := VerifyReleaseSignature(nil, "v2.20.1", sums, sig1); err == nil {
		t.Fatal("empty public key set accepted signature")
	}
	// Wrong key fails.
	pub3, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := VerifyReleaseSignature([]ed25519.PublicKey{pub3}, "v2.20.1", sums, sig1); err == nil {
		t.Fatal("signature verified under unrelated key")
	}
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func fakeReleaseServer(t *testing.T, priv ed25519.PrivateKey, version, arch string, installerBytes, agentBytes []byte, tamperSig bool) *httptest.Server {
	t.Helper()
	agentName := "msboost-agent-linux-" + arch
	sums := fmt.Sprintf("%s  install-agent.sh\n%s  %s\n", sha256Hex(installerBytes), sha256Hex(agentBytes), agentName)
	sig, err := SignRelease(priv, version, []byte(sums))
	if err != nil {
		t.Fatal(err)
	}
	if tamperSig {
		sig = []byte(SignaturePrefix + " " + strings.Repeat("0", 128) + "\n")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/"+version+"/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sums))
	})
	mux.HandleFunc("/"+version+"/SHA256SUMS.sig", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(sig)
	})
	mux.HandleFunc("/"+version+"/install-agent.sh", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(installerBytes)
	})
	mux.HandleFunc("/"+version+"/"+agentName, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(agentBytes)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func waitStatus(t *testing.T, path, wantState string) *Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := ReadStatus(path); err == nil && st.State == wantState {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err := ReadStatus(path)
	t.Fatalf("status did not reach %s (got %+v, err=%v)", wantState, st, err)
	return nil
}

func TestServerDualRoleUpgradeSignatureCheckAndRollback(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	releaseSrv := fakeReleaseServer(t, priv, "v2.20.1", "amd64", []byte("#!/usr/bin/env bash\nexit 0\n"), []byte("synthetic-agent-v2201"), false)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	statusDir := t.TempDir()
	var mu sync.Mutex
	diskVer := "v2.20.0"
	currentPeer := PeerIdentity{Role: "executor", PID: 1001, ExeReplaced: false}
	peerErr := error(nil)
	var installedRoles []string
	failNextInstall := false

	srv, err := NewServer(ServerConfig{
		Listener:    ln,
		StatusDir:   statusDir,
		BaseURL:     releaseSrv.URL,
		PublicKeys:  []ed25519.PublicKey{pub},
		Arch:        "amd64",
		IdleTimeout: 30 * time.Second,
		DiskVersion: func(context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			return diskVer, nil
		},
		VerifyPeer: func(context.Context, net.Conn) (PeerIdentity, error) {
			mu.Lock()
			defer mu.Unlock()
			return currentPeer, peerErr
		},
		RunInstaller: func(_ context.Context, role, installerPath, agentPath, agentSHA string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if failNextInstall {
				failNextInstall = false
				return true, errors.New("本次进程未完成认证同步，已尝试回滚")
			}
			installedRoles = append(installedRoles, role)
			diskVer = "v2.20.1"
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()

	dial := func(req TriggerRequest) (TriggerResponse, error) {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return TriggerOnConn(conn, req)
	}

	// 1. Unauthorized peer rejected BEFORE reading body (connection closed or error response).
	mu.Lock()
	peerErr = errors.New("not managed")
	mu.Unlock()
	if resp, err := dial(TriggerRequest{RequestID: "upg_unauth_01", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err == nil || resp.Accepted {
		t.Fatalf("expected unauthorized peer rejection, got resp=%+v err=%v", resp, err)
	}
	if _, err := ReadStatus(StatusPathForRole(statusDir, "executor")); !os.IsNotExist(err) {
		t.Fatalf("unauthorized peer wrote status file: %v", err)
	}
	mu.Lock()
	peerErr = nil
	mu.Unlock()

	// 2. Downgrade / same-version rejected.
	if resp, err := dial(TriggerRequest{RequestID: "upg_same_001", TargetVersion: "v2.20.0", RunningVersion: "v2.20.0"}); err == nil || resp.ErrorCode != "version_not_newer" {
		t.Fatalf("expected version_not_newer, got resp=%+v err=%v", resp, err)
	}

	// 3. First role (executor) upgrades v2.20.0 -> v2.20.1.
	if _, err := dial(TriggerRequest{RequestID: "upg_exec_001", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err != nil {
		t.Fatalf("executor upgrade failed to trigger: %v", err)
	}
	execStatusPath := StatusPathForRole(statusDir, "executor")
	st := waitStatus(t, execStatusPath, StateInstalled)
	if st.Role != "executor" || st.TargetVersion != "v2.20.1" || st.FromVersion != "v2.20.0" {
		t.Fatalf("unexpected executor status: %+v", st)
	}
	// Verify status file permissions on Unix (0644) and absence of secrets.
	raw, _ := os.ReadFile(execStatusPath)
	if strings.Contains(string(raw), "TOKEN") || strings.Contains(string(raw), "PASSWORD") {
		t.Fatalf("status file contains secret markers: %s", string(raw))
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(execStatusPath); err != nil || info.Mode().Perm() != 0644 {
			t.Fatalf("expected 0644 status file, got %v %v", info.Mode().Perm(), err)
		}
	}

	// Idempotent duplicate requestId returns accepted without re-running installer.
	if _, err := dial(TriggerRequest{RequestID: "upg_exec_001", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err != nil {
		t.Fatalf("duplicate requestId should be idempotent: %v", err)
	}

	// 4. Dual-role second role (relay) is still running old v2.20.0 (ExeReplaced=true)
	// while disk binary is already v2.20.1: must be ALLOWED to upgrade to v2.20.1,
	// and must still be BLOCKED from downgrading below diskVer!
	mu.Lock()
	currentPeer = PeerIdentity{Role: "relay", PID: 2002, ExeReplaced: true}
	mu.Unlock()
	if resp, err := dial(TriggerRequest{RequestID: "upg_relay_down", TargetVersion: "v2.20.0", RunningVersion: "v2.19.0"}); err == nil || resp.ErrorCode != "downgrade_blocked" {
		t.Fatalf("expected downgrade_blocked for dual-role downgrade, got resp=%+v err=%v", resp, err)
	}

	// Simulate relay upgrade failure + rollback first.
	mu.Lock()
	failNextInstall = true
	mu.Unlock()
	if _, err := dial(TriggerRequest{RequestID: "upg_relay_fail", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err != nil {
		t.Fatalf("relay upgrade trigger failed: %v", err)
	}
	relayStatusPath := StatusPathForRole(statusDir, "relay")
	failedSt := waitStatus(t, relayStatusPath, StateFailed)
	if !failedSt.RolledBack || failedSt.ErrorCode != "install_failed" {
		t.Fatalf("expected rolledBack failed status, got %+v", failedSt)
	}

	// Now retry relay with new requestId -> succeeds while diskVer is already v2.20.1!
	if _, err := dial(TriggerRequest{RequestID: "upg_relay_ok1", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err != nil {
		t.Fatalf("dual-role relay catch-up upgrade failed to trigger: %v", err)
	}
	okSt := waitStatus(t, relayStatusPath, StateInstalled)
	if okSt.Role != "relay" || okSt.TargetVersion != "v2.20.1" {
		t.Fatalf("unexpected relay installed status: %+v", okSt)
	}

	// 5. After relay catches up (ExeReplaced=false), re-requesting v2.20.1 is rejected.
	mu.Lock()
	currentPeer = PeerIdentity{Role: "relay", PID: 2003, ExeReplaced: false}
	mu.Unlock()
	if resp, err := dial(TriggerRequest{RequestID: "upg_relay_dup2", TargetVersion: "v2.20.1", RunningVersion: "v2.20.1"}); err == nil || resp.ErrorCode != "version_not_newer" {
		t.Fatalf("expected version_not_newer after catch-up, got resp=%+v err=%v", resp, err)
	}

	mu.Lock()
	gotRoles := append([]string(nil), installedRoles...)
	mu.Unlock()
	if len(gotRoles) != 2 || gotRoles[0] != "executor" || gotRoles[1] != "relay" {
		t.Fatalf("unexpected installed roles: %v", gotRoles)
	}
	cancel()
	<-done
}

func TestServerRejectsTamperedSignatureBeforeInstallerRuns(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	releaseSrv := fakeReleaseServer(t, priv, "v2.20.1", "amd64", []byte("#!/usr/bin/env bash\nexit 0\n"), []byte("bad"), true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	statusDir := t.TempDir()
	installerRan := false
	srv, err := NewServer(ServerConfig{
		Listener:    ln,
		StatusDir:   statusDir,
		BaseURL:     releaseSrv.URL,
		PublicKeys:  []ed25519.PublicKey{pub},
		Arch:        "amd64",
		IdleTimeout: 10 * time.Second,
		DiskVersion: func(context.Context) (string, error) { return "v2.20.0", nil },
		VerifyPeer: func(context.Context, net.Conn) (PeerIdentity, error) {
			return PeerIdentity{Role: "relay", PID: 1234}, nil
		},
		RunInstaller: func(context.Context, string, string, string, string) (bool, error) {
			installerRan = true
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TriggerOnConn(conn, TriggerRequest{RequestID: "upg_tamper_01", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); err != nil {
		t.Fatal(err)
	}
	st := waitStatus(t, StatusPathForRole(statusDir, "relay"), StateFailed)
	if st.ErrorCode != "signature_invalid" {
		t.Fatalf("expected signature_invalid, got %+v", st)
	}
	if installerRan {
		t.Fatal("installer ran despite invalid Ed25519 signature")
	}
}

func TestServerRejectsTriggerWhenInitialStatusWriteFails(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	releaseSrv := fakeReleaseServer(t, priv, "v2.20.1", "amd64", []byte("#!/usr/bin/env bash\nexit 0\n"), []byte("ok"), false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Point StatusDir at a regular file so WriteStatus fails deterministically.
	blockerFile := t.TempDir() + "/not-a-dir"
	if err := os.WriteFile(blockerFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	installerRan := false
	srv, err := NewServer(ServerConfig{
		Listener:    ln,
		StatusDir:   blockerFile,
		BaseURL:     releaseSrv.URL,
		PublicKeys:  []ed25519.PublicKey{pub},
		Arch:        "amd64",
		IdleTimeout: 10 * time.Second,
		DiskVersion: func(context.Context) (string, error) { return "v2.20.0", nil },
		VerifyPeer: func(context.Context, net.Conn) (PeerIdentity, error) {
			return PeerIdentity{Role: "executor", PID: 4321}, nil
		},
		RunInstaller: func(context.Context, string, string, string, string) (bool, error) {
			installerRan = true
			return false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx) }()

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := TriggerOnConn(conn, TriggerRequest{RequestID: "upg_status_fail_1", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"})
	if err == nil || resp.Accepted || resp.ErrorCode != "status_write_failed" {
		t.Fatalf("expected status_write_failed rejection, got resp=%+v err=%v", resp, err)
	}
	if installerRan {
		t.Fatal("installer ran despite failed initial status write")
	}
	if !IsDefiniteTriggerRejection(err) || TriggerRejectionCode(err) != "status_write_failed" {
		t.Fatalf("expected definite TriggerRejectedError(status_write_failed), got %T %v", err, err)
	}

	// Corrupted reply after request write MUST NOT be classified as a definite rejection.
	c1, c2 := net.Pipe()
	go func() {
		var tmp TriggerRequest
		_ = json.NewDecoder(c2).Decode(&tmp)
		_, _ = c2.Write([]byte("not-json"))
		_ = c2.Close()
	}()
	if _, rerr := TriggerOnConn(c1, TriggerRequest{RequestID: "upg_corrupt_reply", TargetVersion: "v2.20.1", RunningVersion: "v2.20.0"}); rerr == nil || IsDefiniteTriggerRejection(rerr) {
		t.Fatalf("corrupted reply should be uncertain (not definite rejection), got %T %v", rerr, rerr)
	}
}
