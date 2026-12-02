package agentupdater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"
)

// Available reports whether the local updater socket exists and is a Unix socket.
func Available(socketPath string) bool {
	if socketPath == "" {
		return false
	}
	info, err := os.Lstat(socketPath)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSocket != 0 && info.Mode()&os.ModeSymlink == 0
}

// Trigger sends a strictly scoped upgrade request to the local root updater
// over AF_UNIX and waits for the synchronous acceptance/rejection response.
func Trigger(ctx context.Context, socketPath string, req TriggerRequest) (TriggerResponse, error) {
	if socketPath == "" {
		return TriggerResponse{}, errors.New("未配置本机更新器套接字")
	}
	var dialer net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(dialCtx, "unix", socketPath)
	if err != nil {
		return TriggerResponse{}, err
	}
	return TriggerOnConn(conn, req)
}

// TriggerOnConn exchanges a single TriggerRequest/TriggerResponse over conn.
func TriggerOnConn(conn net.Conn, req TriggerRequest) (TriggerResponse, error) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw, err := json.Marshal(req)
	if err != nil {
		return TriggerResponse{}, err
	}
	if _, err := conn.Write(raw); err != nil {
		return TriggerResponse{}, err
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	reply, err := io.ReadAll(io.LimitReader(conn, maxRequestBytes))
	if err != nil {
		return TriggerResponse{}, err
	}
	var resp TriggerResponse
	dec := json.NewDecoder(bytes.NewReader(reply))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		return TriggerResponse{}, errors.New("本机更新器返回格式无效")
	}
	if !resp.Accepted {
		msg := resp.Message
		if msg == "" {
			msg = "本机更新器拒绝升级请求"
		}
		return resp, errors.New(msg)
	}
	return resp, nil
}
