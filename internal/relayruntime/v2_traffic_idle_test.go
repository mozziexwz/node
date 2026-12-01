package relayruntime

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// An idle rule's observer reports the same totals every second for each
// service. Those ticks change nothing durable and must not rewrite (and
// fsync) the journal; real usage and acknowledgements still do.
func TestV2TrafficIdleTicksDoNotRewriteJournal(t *testing.T) {
	s, p, now := trafficV2Fixture(t)
	journal := filepath.Join(s.cfg.StateDir, "traffic-v2-journal.json")
	s.recordV2TrafficLocked(p, 100, 200, 1, now+1000)
	assertTrafficV2Checkpoint(t, s, false)
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	for i := int64(2); i < 10; i++ {
		s.recordV2TrafficLocked(p, 100, 200, 1, now+i*1000)
	}
	batch := s.v2TrafficBatchLocked()
	if err := s.acknowledgeV2TrafficLocked(batch, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatal("idle observer ticks or an empty acknowledgement rewrote the journal")
	}
	s.recordV2TrafficLocked(p, 150, 250, 1, now+11000)
	assertTrafficV2Checkpoint(t, s, false)
	if err := s.acknowledgeV2TrafficLocked(s.v2TrafficBatchLocked(), []V2TrafficAck{{RuleID: p.rule.ID, Epoch: batch[0].Epoch, Sequence: 2}}); err != nil {
		t.Fatal(err)
	}
	assertTrafficV2Checkpoint(t, s, false)
	if len(s.v2Traffic.Pending) != 0 {
		t.Fatal("acknowledged sample retained")
	}
}

// Observer posts can arrive out of order: a late copy of an older snapshot
// must not be taken for a counter reset, which would degrade the node's
// accounting for good. A real reset still degrades.
func TestObservedSkipsLateSnapshotsButNotResets(t *testing.T) {
	s, p, now := trafficV2Fixture(t)
	record := func(input, output int64, at int64) bool {
		in, out, conns, fresh := p.observed(false, input, output, 1)
		if fresh {
			s.recordV2TrafficLocked(p, in, out, conns, at)
		}
		return fresh
	}
	record(1000, 2000, now+1000)
	record(1200, 2400, now+2000)
	if record(1100, 2300, now+3000) {
		t.Fatal("late snapshot taken as current")
	}
	if s.v2AccountingDegradedLocked() || p.serviceBytes[0] != [2]int64{1200, 2400} {
		t.Fatal("late snapshot degraded accounting or rewound the service counters")
	}
	record(1300, 2500, now+4000)
	if s.v2AccountingDegradedLocked() {
		t.Fatal("normal growth after a late snapshot degraded accounting")
	}
	// One counter up while the other goes down is not a late copy.
	if !record(1400, 2000, now+5000) || !s.v2AccountingDegradedLocked() {
		t.Fatal("inconsistent counters not treated as a reset")
	}
	assertTrafficV2Checkpoint(t, s, true)

	s2, p2, now2 := trafficV2Fixture(t)
	in, out, conns, _ := p2.observed(false, 1000, 2000, 1)
	s2.recordV2TrafficLocked(p2, in, out, conns, now2+1000)
	in, out, conns, fresh := p2.observed(false, 10, 20, 1)
	if !fresh {
		t.Fatal("reset to near zero skipped as a late snapshot")
	}
	s2.recordV2TrafficLocked(p2, in, out, conns, now2+2000)
	if !s2.v2AccountingDegradedLocked() {
		t.Fatal("counter reset not degraded")
	}
}

// A negative counter must never wrap into a MaxInt64 total that would be
// billed; it is invalid and degrades accounting instead.
func TestNegativeCountersNeverWrap(t *testing.T) {
	if saturatingTraffic(-1, 5) != -1 || saturatingTraffic(5, -1) != -1 || saturatingTraffic(math.MaxInt64, 1) != math.MaxInt64 || saturatingTraffic(2, 3) != 5 {
		t.Fatal("saturatingTraffic mishandles negative or overflowing counters")
	}
	s, p, now := trafficV2Fixture(t)
	in, out, conns, _ := p.observed(false, 100, 200, 1)
	s.recordV2TrafficLocked(p, in, out, conns, now+1000)
	in, out, conns, fresh := p.observed(true, -5, 10, 0)
	if !fresh || in != -1 || out != -1 {
		t.Fatalf("negative UDP counter produced totals %d/%d", in, out)
	}
	s.recordV2TrafficLocked(p, in, out, conns, now+2000)
	if !s.v2AccountingDegradedLocked() || p.serviceBytes[1] != [2]int64{0, 0} {
		t.Fatal("negative counter accepted or stored")
	}
	for _, sample := range s.v2Traffic.Pending {
		if sample.InputBytes != 100 || sample.OutputBytes != 200 {
			t.Fatalf("negative counter reached a billed sample: %+v", sample)
		}
	}
}

// A new entitlement version on the same grant starts a new sample, like a
// new billing period, so usage is never reported under the old entitlement.
func TestV2TrafficEntitlementChangeStartsNewSample(t *testing.T) {
	s, p, now := trafficV2Fixture(t)
	s.recordV2TrafficLocked(p, 100, 200, 1, now+1000)
	p.rule.EntitlementVersion = 2
	s.recordV2TrafficLocked(p, 110, 220, 1, now+2000)
	s.recordV2TrafficLocked(p, 120, 230, 1, now+3000)
	assertTrafficV2Checkpoint(t, s, false)
	found := false
	for _, sample := range s.v2Traffic.Pending {
		if sample.EntitlementVersion == 2 {
			found = sample.InputBytes == 10 && sample.OutputBytes == 10 && !sample.Uncertain
		}
	}
	if len(s.v2Traffic.Pending) != 3 || !found {
		t.Fatalf("entitlement change mixed into the old sample: %+v", s.v2Traffic.Pending)
	}
}
