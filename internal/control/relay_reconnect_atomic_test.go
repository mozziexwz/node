package control

import (
	"testing"
	"time"
)

func TestReconnectRefusesAmbiguousStopBeforePrompt(t *testing.T) {
	f, snaps := recoveryFixture(t)
	if err := f.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[UserRule](s, "user_rules", f.user.ID+":route")
		r.UserID = "second"
		return SaveDoc(s, "user_rules", "second:route", r)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Store.View(func(s *State) error {
		rep, _, err := f.app.evaluateReconnectReport(s, f.agents[0], snaps[0], time.Now().UnixMilli())
		if err != nil {
			return err
		}
		_, err = reconnectSelections(rep, func(RelayRecoveryDifference) (string, error) {
			t.Fatal("ambiguous rule offered STOP")
			return "stop", nil
		})
		if err == nil {
			t.Fatal("ambiguous selection allowed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReconnectAtomicRetry(t *testing.T) {
	f, snaps := recoveryFixture(t)
	ag := f.agents[0]
	ag.Enabled = false
	ag.ReconcileState = "recovery_required"
	if err := f.app.Store.Update(func(s *State) error {
		r, _ := LoadDoc[Route](s, "routes", "route")
		r.Enabled = false
		if err := SaveDoc(s, "routes", "route", r); err != nil {
			return err
		}
		if err := SaveDoc(s, "relay_recovery_route_states", "route", map[string]bool{"enabled": true}); err != nil {
			return err
		}
		return SaveDoc(s, "relay_agents", ag.ID, ag)
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	var report RelayRecoveryReport
	if err := f.app.Store.View(func(s *State) error {
		var err error
		report, _, err = f.app.evaluateReconnectReport(s, ag, snaps[0], now)
		return err
	}); err != nil || !report.Differences[0].CanAdopt {
		t.Fatal(err, report)
	}
	before := recoveryState(t, f.app)
	stop := recoveryInput(snaps[0], "stop")
	for _, digest := range []string{"", "outdated", report.reconnectDigest} {
		if _, err := f.app.prepareRecoveryChecked(stop, now, true, digest); err == nil || before != recoveryState(t, f.app) {
			t.Fatal("old STOP accepted or state changed")
		}
	}
	input := recoveryInput(snaps[0], "adopt")
	input.Snapshot.AccountingDegraded = true
	input.Fingerprint = recoveryDigest(input.Snapshot)
	var degraded RelayRecoveryReport
	if err := f.app.Store.View(func(s *State) error {
		var err error
		degraded, _, err = f.app.evaluateReconnectReport(s, ag, input.Snapshot, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.prepareRecoveryChecked(input, now, true, degraded.reconnectDigest); err == nil || before != recoveryState(t, f.app) {
		t.Fatal("partial activation on failed prepare")
	}
	input = recoveryInput(snaps[0], "adopt")
	plan, err := f.app.prepareRecoveryChecked(input, now, true, report.reconnectDigest)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := f.app.prepareRecoveryChecked(input, now, true, "")
	if err != nil || retry.PlanID != plan.PlanID || retry.Token != plan.Token {
		t.Fatal("committed plan changed on retry", err)
	}
	if err := f.app.Store.View(func(s *State) error {
		r, _ := LoadDoc[Route](s, "routes", "route")
		a, _ := LoadDoc[RelayAgent](s, "relay_agents", ag.ID)
		if !a.Enabled || !r.Enabled {
			t.Fatal("activation missing")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
