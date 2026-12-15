package control

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
)

func validBackupID(id string) bool {
	if id == "" || len(id) > 100 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (b *BackupService) deleteBackup(w http.ResponseWriter, r *http.Request) {
	if !b.admin(w, r) {
		return
	}
	var input struct {
		Confirm string `json:"confirm"`
	}
	if Decode(r, &input) != nil || input.Confirm != "DELETE_LOCAL" {
		Fail(w, 400, "请确认仅删除这份本机备份；不会删除远程副本或历史记录")
		return
	}
	if !b.mu.TryLock() {
		Fail(w, 409, "备份或恢复正在进行，当前禁止删除")
		return
	}
	defer b.mu.Unlock()
	if err := b.removeLocalBackup(r.PathValue("id")); err != nil {
		Fail(w, 409, err.Error())
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true, "scope": "local", "message": "本机副本已删除，历史记录和远程副本保留。已删除的本机文件不能从本站撤销。"})
}

// A single pass validates copies outside the shared store mutex. Only
// metadata and file identities are checked again during the short commit.
type backupReview struct {
	records []BackupRecord
	plan    BackupPlan
	digest  string
	files   map[string]os.FileInfo
	valid   map[string]bool
}

var errBackupChanged = errors.New("备份清单、保留策略或文件已变化，请重新检查")

func backupInventory(s *State) string {
	return recoveryDigest([]any{s.Docs["backups"], s.Docs["backup_plans"]["default"]})
}
func (b *BackupService) localPath(id string) string {
	return filepath.Join(b.app.Config.DataDir, "backups", id+".msb")
}
func sameBackupFile(file string, old os.FileInfo) bool {
	info, e := os.Lstat(file)
	if old == nil {
		return os.IsNotExist(e)
	}
	return e == nil && info.Mode() == old.Mode() && info.Size() == old.Size() && info.ModTime().Equal(old.ModTime()) && os.SameFile(info, old)
}
func (b *BackupService) reviewCopies(verify func(BackupRecord) bool) (*backupReview, error) {
	return b.reviewLocalCopies("", verify)
}

func (r *backupReview) minimum() int {
	if r.plan.MinCopies < 1 {
		return 3
	}
	return r.plan.MinCopies
}

// For single deletion, verify the target first. A missing or damaged copy
// cannot reduce the valid count. For retention, inspect every copy.
func (b *BackupService) reviewLocalCopies(target string, verify func(BackupRecord) bool) (*backupReview, error) {
	r := &backupReview{files: map[string]os.FileInfo{}, valid: map[string]bool{}}
	err := b.app.Store.View(func(s *State) error {
		if backupOperationPending(s) {
			return errBackupChanged
		}
		r.digest = backupInventory(s)
		if raw, ok := s.Docs["backup_plans"]["default"]; ok && !backupPauseDecode(raw, &r.plan) {
			return errBackupChanged
		}
		for key, raw := range s.Docs["backups"] {
			var rec BackupRecord
			if !backupPauseDecode(raw, &rec) || key != rec.ID || !validBackupID(key) {
				return errBackupChanged
			}
			if rec.Targets["local"] != "removed" {
				r.records = append(r.records, rec)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if target != "" {
		found := false
		for i, rec := range r.records {
			if rec.ID != target {
				continue
			}
			if rec.Protected {
				return nil, errors.New("该副本为受保护的恢复前回滚备份，不能从网页删除")
			}
			r.records[0], r.records[i] = r.records[i], r.records[0]
			found = true
			break
		}
		if !found {
			return nil, errors.New("备份记录不存在或本机副本已删除")
		}
	}
	for _, rec := range r.records {
		file := b.localPath(rec.ID)
		info, e := os.Lstat(file)
		if e != nil && !os.IsNotExist(e) {
			return nil, e
		}
		r.files[rec.ID] = info
		if info != nil && info.Mode().IsRegular() && verify(rec) {
			r.valid[rec.ID] = true
		}
		if !sameBackupFile(file, info) {
			return nil, errBackupChanged
		}
		if target != "" && (!r.valid[target] || len(r.valid) > r.minimum()) {
			break
		}
	}
	return r, nil
}
func (b *BackupService) removeLocalBackup(id string) error {
	if !validBackupID(id) {
		return errors.New("备份标识无效")
	}
	review, e := b.reviewLocalCopies(id, b.verifiedLocalBackup)
	if e != nil {
		return e
	}
	return b.removeReviewed(review, []string{id})
}

// The caller holds b.mu. Stage the complete batch and roll it back if
// any rename, metadata write or transaction commit fails.
func (b *BackupService) removeReviewed(r *backupReview, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	type move struct{ from, to string }
	var moves []move
	err := b.app.Store.Update(func(s *State) error {
		if backupOperationPending(s) || backupInventory(s) != r.digest {
			return errBackupChanged
		}
		for id, info := range r.files {
			if !sameBackupFile(b.localPath(id), info) {
				return errBackupChanged
			}
		}
		minimum := r.minimum()
		remaining := len(r.valid)
		for _, id := range ids {
			info, known := r.files[id]
			rec, ok := LoadDoc[BackupRecord](s, "backups", id)
			if !validBackupID(id) || !ok || !known || rec.ID != id || rec.Targets["local"] == "removed" {
				return errors.New("备份记录不存在或本机副本已删除")
			}
			if rec.Protected {
				return errors.New("该副本为受保护的恢复前回滚备份，不能从网页删除")
			}
			if r.valid[id] {
				remaining--
				if remaining < minimum {
					return errors.New("删除后有效本机副本少于保留策略的最少份数，请先创建更多有效备份")
				}
			}
			if info != nil {
				if !info.Mode().IsRegular() {
					return errors.New("备份路径不是普通文件，拒绝删除")
				}
				file := b.localPath(id)
				tmp := filepath.Join(filepath.Dir(file), ".deleting-"+ID())
				if e := os.Rename(file, tmp); e != nil {
					return errors.New("无法隔离待删除备份，请检查存储权限")
				}
				moves = append(moves, move{file, tmp})
				if !sameBackupFile(tmp, info) {
					return errBackupChanged
				}
			}
			if rec.Targets == nil {
				rec.Targets = map[string]string{}
			}
			rec.Targets["local"], rec.Status = "removed", "local_removed"
			contentAudit(s, "system", "backup.delete_local", id)
			if e := SaveDoc(s, "backups", id, rec); e != nil {
				return e
			}
		}
		return nil
	})
	for _, m := range moves {
		if err != nil {
			if !sameBackupFile(m.from, nil) || os.Rename(m.to, m.from) != nil {
				err = errors.New("删除失败且文件回迁失败；原文件仍在 backups/.deleting-* 私有隔离文件中，请人工检查")
			}
		}
	}
	if err != nil {
		return err
	}
	return cleanupQuarantined(len(moves), func(i int) error { return os.Remove(moves[i].to) })
}

func cleanupQuarantined(count int, remove func(int) error) error {
	failed := 0
	for i := 0; i < count; i++ {
		if remove(i) != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("本机副本已移除，仍有 %d 个私有隔离文件无法删除，请检查 backups/.deleting-* 和存储权限", failed)
	}
	return nil
}
