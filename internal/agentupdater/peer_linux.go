//go:build linux

package agentupdater

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const managedAgentBinary = "/usr/local/bin/msboost-agent"

// configureInstallerCmd sends SIGTERM first on timeout so install-agent.sh can
// run its EXIT rollback trap cleanly before Go escalates to SIGKILL after 30s.
func configureInstallerCmd(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(unix.SIGTERM)
	}
	cmd.WaitDelay = 30 * time.Second
}

func defaultVerifyPeer(ctx context.Context, conn net.Conn) (PeerIdentity, error) {
	uconn, ok := conn.(*net.UnixConn)
	if !ok {
		return PeerIdentity{}, errors.New("仅支持本机 Unix 套接字连接")
	}
	raw, err := uconn.SyscallConn()
	if err != nil {
		return PeerIdentity{}, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return PeerIdentity{}, err
	}
	if credErr != nil || cred == nil || cred.Pid <= 1 {
		return PeerIdentity{}, errors.New("无法核验对端进程凭据")
	}
	pid := int(cred.Pid)

	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return PeerIdentity{}, errors.New("无法读取对端可执行文件路径")
	}
	replaced := false
	switch exe {
	case managedAgentBinary:
	case managedAgentBinary + " (deleted)":
		replaced = true
	default:
		return PeerIdentity{}, errors.New("对端不是受管 msboost-agent 进程")
	}

	// Derive the trusted role exclusively from systemd's active MainPID; never
	// trust a role claimed by the caller.
	for _, role := range []string{"relay", "executor"} {
		mainPID, active, err := systemdUnitMainPID(ctx, "msboost-"+role+".service")
		if err == nil && active && mainPID == pid {
			return PeerIdentity{Role: role, PID: pid, ExeReplaced: replaced}, nil
		}
	}
	return PeerIdentity{}, errors.New("对端 PID 不匹配任何运行中的受管 MSBOOST 服务")
}

func systemdUnitMainPID(ctx context.Context, unit string) (int, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/bin/systemctl", "show", unit, "--property=ActiveState", "--property=MainPID").Output()
	if err != nil {
		return 0, false, err
	}
	active := false
	pid := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			active = v == "active"
		case "MainPID":
			pid, _ = strconv.Atoi(v)
		}
	}
	return pid, active, nil
}

// systemdActivatedListener retrieves fd 3 passed by systemd socket activation
// (LISTEN_PID == current PID and LISTEN_FDS >= 1).
func systemdActivatedListener() (net.Listener, error) {
	listenPID, _ := strconv.Atoi(os.Getenv("LISTEN_PID"))
	listenFDs, _ := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if listenPID != os.Getpid() || listenFDs < 1 {
		return nil, errors.New("msboost-agent-updater 必须由 systemd socket 激活启动")
	}
	f := os.NewFile(uintptr(3), "msboost-agent-updater.sock")
	if f == nil {
		return nil, errors.New("无效的 systemd 监听套接字")
	}
	defer f.Close()
	return net.FileListener(f)
}

// Run starts the socket-activated Linux root updater service.
func Run(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("msboost-agent-updater 仅支持以 root 运行")
	}
	ln, err := systemdActivatedListener()
	if err != nil {
		return err
	}
	srv, err := NewServer(ServerConfig{Listener: ln})
	if err != nil {
		_ = ln.Close()
		return err
	}
	return srv.Serve(ctx)
}
