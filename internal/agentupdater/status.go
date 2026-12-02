package agentupdater

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultSocketPath = "/run/msboost-agent-updater/control.sock"
	DefaultStatusDir  = "/var/lib/msboost-agent-updater"

	StateDownloading = "downloading"
	StateInstalling  = "installing"
	StateInstalled   = "installed"
	StateFailed      = "failed"
)

// StatusPathForRole returns the world-readable (0644) status file path written
// by the root updater and read by the sandboxed agent of that role.
func StatusPathForRole(dir, role string) string {
	if dir == "" {
		dir = DefaultStatusDir
	}
	return filepath.Join(dir, "status-"+role+".json")
}

// Status records the latest updater outcome for one role. It never contains
// tokens, SSH credentials, environment dumps, or raw command output.
type Status struct {
	RequestID     string `json:"requestId"`
	Role          string `json:"role"`
	FromVersion   string `json:"fromVersion"`
	TargetVersion string `json:"targetVersion"`
	State         string `json:"state"`
	Phase         string `json:"phase,omitempty"`
	RolledBack    bool   `json:"rolledBack,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
	Message       string `json:"message,omitempty"`
	StartedAt     int64  `json:"startedAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

func sanitizeMessage(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' || r < 0x20 {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	runes := []rune(s)
	if len(runes) > 240 {
		s = string(runes[:240])
	}
	return s
}

// WriteStatus atomically writes st to path with mode 0644 so sandboxed
// DynamicUser agents can read it without write permissions.
func WriteStatus(path string, st Status) error {
	if path == "" {
		return errors.New("status path is required")
	}
	st.Message = sanitizeMessage(st.Message)
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".status-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0644); err == nil {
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

// ReadStatus safely reads and strictly decodes a status file written by updater.
// Returns os.ErrNotExist when no upgrade status has been written yet.
func ReadStatus(path string) (*Status, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 8192 {
		return nil, errors.New("升级状态文件类型或大小无效")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(raw) > 8192 {
		return nil, errors.New("无法读取升级状态文件")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var st Status
	if err := dec.Decode(&st); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("升级状态文件含多余数据")
	}
	return &st, nil
}
