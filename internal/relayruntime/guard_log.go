package relayruntime

import (
	"log"
	"sync"
	"time"
)

// rejectLogInterval bounds how often one rule's guard may log refused
// sources: a scan or a misconfigured upstream must not flood the journal.
var rejectLogInterval = 30 * time.Second

// rejectLog notes connections and datagrams a guard refused because their
// source is not admitted for the rule. It writes at most one line per rule
// and protocol per interval, with the count since the previous line and the
// latest source, so an administrator can see why an upstream cannot connect.
// It stays on this node: nothing is reported to the control plane.
type rejectLog struct {
	rule, protocol string
	mu             sync.Mutex
	last           time.Time
	count          int
	print          func(format string, args ...any)
}

func newRejectLog(rule, protocol string) *rejectLog {
	return &rejectLog{rule: rule, protocol: protocol, print: log.Printf}
}

func (l *rejectLog) note(source string) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count++
	if !l.last.IsZero() && now.Sub(l.last) < rejectLogInterval {
		return
	}
	l.print("relay rule %s %s: refused %d connection(s) from sources not admitted for this rule since the last report; latest from %s", l.rule, l.protocol, l.count, source)
	l.last, l.count = now, 0
}
