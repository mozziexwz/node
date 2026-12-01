package relayruntime

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

// Spoofed sources open sessions the backend never answers. They expire after
// a short time and are evicted first when the table is full, so they cannot
// hold every slot against real clients.
func TestUDPGuardExpiresAndEvictsUnansweredSessionsFirst(t *testing.T) {
	g := &udpGuard{sessions: map[netip.AddrPort]*udpSession{}, started: time.Now().Add(-time.Hour)}
	open := func(port uint16, seenAgo time.Duration, replied bool) netip.AddrPort {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		client := netip.AddrPortFrom(netip.MustParseAddr("198.51.100.7"), port)
		session := &udpSession{conn: conn}
		session.seen.Store(g.elapsed() - int64(seenAgo))
		session.replied.Store(replied)
		g.sessions[client] = session
		return client
	}
	answeredOld := open(1001, 60*time.Second, true)
	unansweredRecent := open(1002, 5*time.Second, false)
	unansweredStale := open(1003, 20*time.Second, false)

	g.sweepLocked(g.elapsed())
	if _, ok := g.sessions[unansweredStale]; ok {
		t.Fatal("unanswered session outlived its short limit")
	}
	if _, ok := g.sessions[answeredOld]; !ok {
		t.Fatal("answered session expired before the idle limit")
	}

	g.evictLocked()
	if _, ok := g.sessions[unansweredRecent]; ok {
		t.Fatal("eviction kept an unanswered session over an answered one")
	}
	if _, ok := g.sessions[answeredOld]; !ok {
		t.Fatal("eviction removed the answered session first")
	}
	g.evictLocked()
	if len(g.sessions) != 0 {
		t.Fatal("least recent answered session not evicted when no other remains")
	}
}
