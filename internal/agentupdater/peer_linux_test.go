//go:build linux

package agentupdater

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// TestLinuxSO_PEERCREDRejectsUnmanagedCaller verifies against a real Linux
// AF_UNIX socket that defaultVerifyPeer inspects SO_PEERCRED and rejects any
// caller whose executable is not /usr/local/bin/msboost-agent and whose PID
// does not match an active managed systemd unit MainPID.
func TestLinuxSO_PEERCREDRejectsUnmanagedCaller(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	errCh := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()
		_, vErr := defaultVerifyPeer(context.Background(), conn)
		errCh <- vErr
	}()

	client, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	select {
	case vErr := <-errCh:
		if vErr == nil {
			t.Fatal("defaultVerifyPeer unexpectedly accepted unmanaged test process")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for peer verification")
	}
}
