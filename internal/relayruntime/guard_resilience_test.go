package relayruntime

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// flakyListener fails Accept a few times with a transient error, such as a
// process running out of file descriptors, before accepting normally.
type flakyListener struct {
	net.Listener
	mu       sync.Mutex
	failures int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.failures > 0 {
		l.failures--
		l.mu.Unlock()
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}
	}
	l.mu.Unlock()
	return l.Listener.Accept()
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	return probe.Addr().(*net.TCPAddr).Port
}

// A transient Accept error used to end the guard's loop for good: the public
// port closed while GOST and its ACK still looked healthy.
func TestSocksGuardSurvivesTransientAcceptErrors(t *testing.T) {
	g, err := newSocksGuard(Rule{ID: "rule-transient", ListenPort: freeTCPPort(t)}, "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	g.listener = &flakyListener{Listener: g.listener, failures: 4}
	g.permits = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.serve(ctx)
	defer g.wait()
	defer g.close()
	conn, err := net.DialTimeout("tcp", g.listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for len(g.permits) != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(g.permits) != 1 {
		t.Fatal("guard stopped accepting after transient errors")
	}
	select {
	case <-g.done:
		t.Fatal("guard exited after transient accept errors")
	default:
	}
	g.close()
	select {
	case <-g.done:
	case <-time.After(3 * time.Second):
		t.Fatal("closed guard did not stop")
	}
}

func TestAcceptBackoffIsBounded(t *testing.T) {
	delay := time.Duration(0)
	for i := 0; i < 20; i++ {
		delay = acceptBackoff(delay)
	}
	if acceptBackoff(0) != 5*time.Millisecond || delay != time.Second {
		t.Fatalf("backoff %v", delay)
	}
}

// Refused sources are logged at most once per rule and interval, with the
// count since the previous line and the latest source.
func TestRejectLogIsRateLimited(t *testing.T) {
	var lines []string
	l := newRejectLog("rule-log", "TCP")
	l.print = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	for i := 0; i < 5; i++ {
		l.note(fmt.Sprintf("198.51.100.%d:4000", i+1))
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "refused 1 connection") {
		t.Fatalf("burst not limited: %q", lines)
	}
	l.last = time.Now().Add(-rejectLogInterval - time.Second)
	l.note("198.51.100.9:4000")
	if len(lines) != 2 || !strings.Contains(lines[1], "refused 5 connection") || !strings.Contains(lines[1], "198.51.100.9:4000") || !strings.Contains(lines[1], "rule-log TCP") {
		t.Fatalf("second window line wrong: %q", lines)
	}
}

func TestSocksGuardLogsRefusedSources(t *testing.T) {
	g, err := newSocksGuard(Rule{ID: "rule-refused", ListenPort: freeTCPPort(t), AllowedSources: []string{"192.0.2.1"}}, "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	logged := make(chan string, 4)
	g.rejects.print = func(format string, args ...any) { logged <- fmt.Sprintf(format, args...) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.serve(ctx)
	defer g.wait()
	defer g.close()
	// Dial IPv4 loopback explicitly: the wildcard listen address resolves to
	// [::1] on Linux runners, and the check below looks for the IPv4 source.
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", g.listener.Addr().(*net.TCPAddr).Port), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case line := <-logged:
		if !strings.Contains(line, "rule-refused TCP") || !strings.Contains(line, "127.0.0.1:") {
			t.Fatalf("log line %q", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refused source not logged")
	}
}
