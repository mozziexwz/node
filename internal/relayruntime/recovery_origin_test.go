package relayruntime

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRecoveryOriginRetry(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(dir, "relay.env")
	initial := "MSBOOST_SERVER_URL=https://old.example\nOTHER=value\n"
	write := func(raw string) {
		if err := os.WriteFile(env, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(initial)
	p := V2RecoveryPlan{AgentID: "agent-test-v2", PlanID: "plan-test-001", RecoveryID: "recovery-test-001", PlanSequence: 1, ExpectedServerURL: "https://old.example", ServerURL: "https://new.example"}
	finish, e := recoveryOriginChange(env, dir, p)
	if e != nil {
		t.Fatal(e)
	}
	ok := V2RecoveryResult{PlanID: p.PlanID, RecoveryID: p.RecoveryID, PlanSequence: 1}
	if finish(V2RecoveryResult{}) == nil {
		t.Fatal("unrelated acknowledgement accepted")
	}
	write(initial + "OTHER2=changed\n")
	if finish(ok) == nil {
		t.Fatal("edit overwritten")
	}
	write(initial)
	for i := 0; i < 2; i++ {
		finish, e = recoveryOriginChange(env, dir, p)
		if e != nil {
			t.Fatal(e)
		}
		if e = finish(ok); e != nil {
			t.Fatal(e)
		}
	}
	b, _ := os.ReadFile(env)
	if string(b) != "MSBOOST_SERVER_URL=https://new.example\nOTHER=value\n" {
		t.Fatal("wrong environment")
	}
	copies, _ := filepath.Glob(filepath.Join(dir, "origin-*.json"))
	if len(copies) != 1 {
		t.Fatal("missing backup")
	}
	write(initial + initial)
	if _, e = recoveryOriginChange(env, dir, p); e == nil {
		t.Fatal("duplicate address")
	}
	if runtime.GOOS == "linux" {
		link := env + ".link"
		if err := os.Symlink(env, link); err != nil {
			t.Fatal(err)
		}
		if _, e = recoveryOriginChange(link, dir, p); e == nil {
			t.Fatal("link")
		}
	}
}
