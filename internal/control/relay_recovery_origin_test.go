package control

import (
	"errors"
	"github.com/mozziexwz/node/internal/relayruntime"
	"testing"
	"time"
)

func testReceipt(p relayruntime.V2RecoveryPlan) relayruntime.V2RecoveryResult {
	return relayruntime.V2RecoveryResult{AgentID: p.AgentID, PlanID: p.PlanID, RecoveryID: p.RecoveryID, PlanSequence: p.PlanSequence, OriginReceipt: p.OriginReceipt()}
}
func confirmTestOrigin(t *testing.T, a *App, p relayruntime.V2RecoveryPlan) {
	t.Helper()
	if p.ExpectedServerURL != p.ServerURL {
		if e := a.confirmRecoveryOrigin(testReceipt(p)); e != nil {
			t.Fatal(e)
		}
	}
}
func TestOriginReceiptRequiredDespiteLiveSync(t *testing.T) {
	f, snaps := recoveryFixture(t)
	var plans []relayruntime.V2RecoveryPlan
	for i, snap := range snaps {
		p, e := f.app.prepareRelayRecovery(recoveryInput(snap, "adopt"), time.Now().UnixMilli())
		if e != nil {
			t.Fatal(e)
		}
		plans = append(plans, p)
		observeRuntimeOnly(t, f, i, p)
		observeRuntimeOnly(t, f, i, p)
	}
	finish := func() error {
		return f.app.finalizeRelayRecovery("OLD_CONTROL_ISOLATED_AND_FINANCES_REVIEWED "+plans[0].ControlEpoch, time.Now().UnixMilli())
	}
	if !errors.Is(finish(), errOriginPending) {
		t.Fatal("finished without origin evidence")
	}
	for i, p := range plans {
		if e := f.app.Store.View(func(s *State) error {
			record, _ := LoadDoc[relayRecoveryPrepared](s, "relay_v2_recovery_prepared", p.AgentID)
			if record.VerifiedAt == 0 || f.app.recoveryOriginReady(record) {
				t.Fatal("ongoing sync prevents retry")
			}
			return nil
		}); e != nil {
			t.Fatal(e)
		}
		retry, e := f.app.prepareRecoveryChecked(recoveryInput(snaps[i], "adopt"), time.Now().UnixMilli(), true, "")
		if e != nil || retry.Token != p.Token || retry.PlanID != p.PlanID {
			t.Fatal("retry changed plan", e)
		}
		for _, mutate := range []func(*relayruntime.V2RecoveryResult){
			func(r *relayruntime.V2RecoveryResult) { r.AgentID = "other" },
			func(r *relayruntime.V2RecoveryResult) { r.PlanSequence++ },
			func(r *relayruntime.V2RecoveryResult) { r.OriginReceipt = "" },
			func(r *relayruntime.V2RecoveryResult) {
				other := p
				other.ServerURL = "https://wrong.example"
				r.OriginReceipt = other.OriginReceipt()
			},
		} {
			r := testReceipt(p)
			mutate(&r)
			if f.app.confirmRecoveryOrigin(r) == nil {
				t.Fatal("accepted stale or missing receipt")
			}
		}
		confirmTestOrigin(t, f.app, p)
		confirmTestOrigin(t, f.app, p)
		if i == 0 && finish() == nil {
			t.Fatal("some receipts missing")
		}
	}
	if e := finish(); e != nil {
		t.Fatal(e)
	}
}
func TestOriginHoldCannotSkipPendingAddress(t *testing.T) {
	f, snaps := recoveryFixture(t)
	sn := snaps[0]
	p, e := f.app.prepareRelayRecovery(recoveryInput(sn, "hold"), time.Now().UnixMilli())
	if e != nil {
		t.Fatal(e)
	}
	observeRuntimeOnly(t, f, 0, p)
	sn.ServerURL = p.ServerURL
	sn.ControlEpoch = p.ControlEpoch
	sn.PlanSequence = p.PlanSequence
	sn.Revision = p.Revision
	sn.CapturedAt = time.Now().UnixMilli()
	next := recoveryInput(sn, "adopt")
	if _, e = f.app.prepareRelayRecovery(next, time.Now().UnixMilli()); !errors.Is(e, errOriginPending) {
		t.Fatal("hold skipped pending address", e)
	}
	confirmTestOrigin(t, f.app, p)
	p2, e := f.app.prepareRelayRecovery(next, time.Now().UnixMilli())
	if e != nil || p2.PlanSequence != 2 {
		t.Fatal(e)
	}
	if e := f.app.Store.View(func(s *State) error {
		r, _ := LoadDoc[relayRecoveryPrepared](s, "relay_v2_recovery_prepared", p.AgentID)
		if !f.app.recoveryOriginReady(r) {
			t.Fatal("same origin incorrectly held")
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	if f.app.confirmRecoveryOrigin(testReceipt(p)) == nil {
		t.Fatal("late receipt")
	}
}
