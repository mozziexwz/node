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

// TriggerRejectedError indicates the local updater definitely did NOT accept
// the request (either it was never sent because the socket could not be dialed,
// or the updater returned an explicit Accepted:false response). Any other error
// after writing the request (such as EOF, timeout, or malformed reply) has an
// uncertain outcome because the updater may have already accepted and started.
type TriggerRejectedError struct {
	Code    string
	Message string
	Err     error
}

func (e *TriggerRejectedError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "本机更新器拒绝升级请求"
}

func (e *TriggerRejectedError) Unwrap() error { return e.Err }

// IsDefiniteTriggerRejection reports whether err proves the local updater did
// not accept the upgrade request.
func IsDefiniteTriggerRejection(err error) bool {
	var rej *TriggerRejectedError
	return errors.As(err, &rej)
}

// TriggerRejectionCode returns the updater error code if err is a definite
// rejection, or "".
func TriggerRejectionCode(err error) string {
	var rej *TriggerRejectedError
	if errors.As(err, &rej) {
		return rej.Code
	}
	return ""
}

// Trigger sends a strictly scoped upgrade request to the local root updater
// over AF_UNIX and waits for the synchronous acceptance/rejection response.
func Trigger(ctx context.Context, socketPath string, req TriggerRequest) (TriggerResponse, error) {
	if socketPath == "" {
		return TriggerResponse{}, &TriggerRejectedError{Code: "no_socket", Message: "未配置本机更新器套接字"}
	}
	var dialer net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dialer.DialContext(dialCtx, "unix", socketPath)
	if err != nil {
		return TriggerResponse{}, &TriggerRejectedError{Code: "dial_failed", Err: err}
	}
	return TriggerOnConn(conn, req)
}

// TriggerOnConn exchanges a single TriggerRequest/TriggerResponse over conn.
func TriggerOnConn(conn net.Conn, req TriggerRequest) (TriggerResponse, error) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	raw, err := json.Marshal(req)
	if err != nil {
		return TriggerResponse{}, &TriggerRejectedError{Code: "marshal_failed", Err: err}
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
		return resp, &TriggerRejectedError{Code: resp.ErrorCode, Message: msg}
	}
	return resp, nil
}
