package control

import (
	"os"
	"testing"
	"time"
)

func TestBackupReviewConcurrentAccessAndRollback(t *testing.T) {
	a, _, _ := commerceTestApp(t)
	b := NewBackupService(a)
	raw := backupSnapshot(t, a, b)
	ids := []string{}
	for i := 0; i < 3; i++ {
		rec, err := b.write(raw)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.ID)
		if err = a.Store.Update(func(s *State) error {
			if err := SaveDoc(s, "backups", rec.ID, rec); err != nil {
				return err
			}
			return SaveDoc(s, "backup_plans", "default", BackupPlan{MinCopies: 1})
		}); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	r, err := b.reviewCopies(func(rec BackupRecord) bool {
		calls++
		done := make(chan error, 1)
		go func() { done <- a.Store.View(func(*State) error { return nil }) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("database blocked during verification")
		}
		return b.verifiedLocalBackup(rec)
	})
	if err != nil || calls != 3 || len(r.valid) != 3 {
		t.Fatal(err, calls)
	}
	if b.removeReviewed(r, []string{ids[0], ids[0]}) == nil {
		t.Fatal("duplicate delete")
	}
	for _, id := range ids {
		if !sameBackupFile(b.localPath(id), r.files[id]) {
			t.Fatal("rollback did not restore original")
		}
	}
	p := b.localPath(ids[1])
	if err := os.Rename(p, p+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if b.removeReviewed(r, ids[:1]) == nil {
		t.Fatal("file replacement ignored")
	}
	r, err = b.reviewCopies(b.verifiedLocalBackup)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Store.Update(func(s *State) error { return SaveDoc(s, "backup_plans", "default", BackupPlan{MinCopies: 2}) }); err != nil {
		t.Fatal(err)
	}
	if b.removeReviewed(r, ids[:1]) == nil {
		t.Fatal("policy change ignored")
	}
}

func TestSingleDeleteVerifiesOnlyRequiredBackups(t *testing.T) {
	a, _, _ := commerceTestApp(t)
	b := NewBackupService(a)
	raw := backupSnapshot(t, a, b)
	var ids []string
	for i := 0; i < 6; i++ {
		rec, e := b.write(raw)
		if e != nil {
			t.Fatal(e)
		}
		ids = append(ids, rec.ID)
		rec.Protected = i == 0
		if e = a.Store.Update(func(s *State) error {
			if e := SaveDoc(s, "backups", rec.ID, rec); e != nil {
				return e
			}
			return SaveDoc(s, "backup_plans", "default", BackupPlan{MinCopies: 2})
		}); e != nil {
			t.Fatal(e)
		}
	}
	for _, tc := range []struct {
		id      string
		calls   int
		damaged bool
	}{{"absent", 0, false}, {ids[0], 0, false}, {ids[1], 3, false}, {ids[2], 1, true}} {
		calls := 0
		review, e := b.reviewLocalCopies(tc.id, func(rec BackupRecord) bool {
			calls++
			if calls == 1 && rec.ID != tc.id {
				t.Fatal("did not start with target")
			}
			return !tc.damaged && b.verifiedLocalBackup(rec)
		})
		if (e != nil) != (tc.calls == 0) || calls != tc.calls {
			t.Fatalf("calls=%d want %d, %v", calls, tc.calls, e)
		}
		if tc.calls == 3 && len(review.valid) != 3 {
			t.Fatal("insufficient evidence")
		}
	}
	calls := 0
	if e := cleanupQuarantined(4, func(i int) error {
		calls++
		if i == 0 || i == 2 {
			return os.ErrPermission
		}
		return nil
	}); e == nil || calls != 4 {
		t.Fatal("cleanup stopped on first error or hid failure")
	}
}
