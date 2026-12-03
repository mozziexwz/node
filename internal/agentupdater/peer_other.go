//go:build !linux

package agentupdater

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"time"
)

func configureInstallerCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 30 * time.Second
}

func defaultVerifyPeer(_ context.Context, _ net.Conn) (PeerIdentity, error) {
	return PeerIdentity{}, errors.New("agent-updater requires Linux SO_PEERCRED")
}

// Run is only supported on Linux systemd hosts.
func Run(_ context.Context) error {
	return errors.New("agent-updater requires Linux systemd socket activation")
}
