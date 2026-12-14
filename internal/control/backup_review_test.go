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
