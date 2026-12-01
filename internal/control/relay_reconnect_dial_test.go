package control

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
)

// An IPv6 node the wizard's container cannot route to gets a specific
// explanation; any other failure keeps the general one.
func TestRelayReconnectDialErrorExplainsMissingIPv6(t *testing.T) {
	unreachable := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	if err := relayReconnectDialError("2001:4860:4860::8888", unreachable); !strings.Contains(err.Error(), "IPv4") {
		t.Fatalf("IPv6 unreachable: %v", err)
	}
	for host, cause := range map[string]error{"8.8.8.8": unreachable, "2001:4860:4860::8888": errors.New("connection refused")} {
		if err := relayReconnectDialError(host, cause); strings.Contains(err.Error(), "IPv6") {
			t.Fatalf("%s %v: %v", host, cause, err)
		}
	}
}
