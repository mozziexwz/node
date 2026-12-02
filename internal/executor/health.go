package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const executorHealthFile = "executor-health.json"

// ExecutorHealth is a local-only checkpoint written after each heartbeat
// attempt so install-agent.sh can prove the newly started process authenticated
// with the control plane before committing an install or in-place upgrade.
// It contains no tokens, SSH secrets, or task data.
type ExecutorHealth struct {
	InvocationID string `json:"invocationId"`
	ServerURL    string `json:"serverUrl"`
	Version      string `json:"version"`
	Status       string `json:"status"`
	ObservedAt   int64  `json:"observedAt"`
}

func writeExecutorHealth(path string, report ExecutorHealth) error {
	if path == "" {
		return nil
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".msboost-exec-health-*")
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

func strictExecutorJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

// CheckExecutorHealth verifies that the systemd process identified by
// invocation has completed a fresh authenticated heartbeat against origin.
func CheckExecutorHealth(dir, invocation, origin string) error {
	if len(invocation) != 32 || origin == "" {
		return errors.New("无法取得本次执行机服务启动编号")
	}
	path := filepath.Join(dir, executorHealthFile)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4096 {
		return errors.New("尚未取得本次执行机连接检查结果")
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("无法读取本次执行机连接检查结果")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	var report ExecutorHealth
	now := time.Now().UnixMilli()
	if err != nil || len(raw) > 4096 || strictExecutorJSON(raw, &report) != nil || report.InvocationID != invocation || report.ServerURL != origin || report.ObservedAt > now+2000 || now-report.ObservedAt > 25000 {
		return errors.New("当前执行机进程尚未完成可核验的控制面心跳，旧缓存不能作为成功依据")
	}
	switch report.Status {
	case "online":
		return nil
	case "auth_error":
		return errors.New("执行机令牌认证失败或已被停用，请核对后台执行机状态")
	default:
		return errors.New("当前执行机进程尚未完成认证心跳，请检查与控制面的 HTTPS 连接")
	}
}
