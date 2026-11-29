package control

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

var blobAdmin = &User{ID: "blob-admin", Role: "admin", Status: "active"}

func withIdentity(r *http.Request, u *User) context.Context {
	return context.WithValue(r.Context(), authContextKey{}, &requestIdentity{user: u})
}

func blobFixture(t *testing.T) (*App, *http.ServeMux, *BackupService, string) {
	t.Helper()
	a, mux, _ := commerceTestApp(t)
	a.RegisterContent(mux)
	backups := NewBackupService(a)
	if err := a.Store.Update(func(s *State) error {
		s.Users[blobAdmin.ID] = &User{ID: blobAdmin.ID, Email: "1000@qq.com", Role: "admin", Status: "active"}
		return SaveDoc(s, "articles", "article", Article{ID: "article", Title: "附件", Published: true, Public: true})
	}); err != nil {
		t.Fatal(err)
	}
	return a, mux, backups, "article"
}

func uploadBlob(t *testing.T, mux http.Handler, article, name string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("file", name)
	_, _ = part.Write(data)
	_ = form.Close()
	r := httptest.NewRequest("POST", "/api/admin/articles/"+article+"/attachments", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	r = r.WithContext(withIdentity(r, blobAdmin))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func downloadBlob(mux http.Handler, article, id string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/api/articles/"+article+"/attachments/"+id, nil)
	r = r.WithContext(withIdentity(r, blobAdmin))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func blobRows(t *testing.T, a *App) int {
	t.Helper()
	var n int
	if err := a.Store.db.QueryRow("SELECT COUNT(*) FROM attachment_blobs").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAttachmentBlobsUploadDownloadDelete(t *testing.T) {
	a, mux, _, article := blobFixture(t)
	data := bytes.Repeat([]byte("body-"), 2000)
	w := uploadBlob(t, mux, article, "notes.txt", data)
	if w.Code != 201 {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	var meta Attachment
	_ = json.Unmarshal(w.Body.Bytes(), &meta)
	_ = a.Store.View(func(s *State) error {
		raw := s.Docs["attachments"][meta.ID]
		if bytes.Contains(raw, []byte("Ym9keS")) || !bytes.Contains(raw, []byte(`"storedInTable":true`)) {
			t.Fatalf("body still inline in the state: %s", raw)
		}
		return nil
	})
	if blobRows(t, a) != 1 {
		t.Fatal("body not in the table")
	}
	if got := downloadBlob(mux, article, meta.ID); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), data) {
		t.Fatalf("download: %d", got.Code)
	}
	// Zero-byte attachments work in both layouts.
	empty := uploadBlob(t, mux, article, "empty.txt", nil)
	var emptyMeta Attachment
	_ = json.Unmarshal(empty.Body.Bytes(), &emptyMeta)
	if got := downloadBlob(mux, article, emptyMeta.ID); empty.Code != 201 || got.Code != 200 || got.Body.Len() != 0 {
		t.Fatalf("empty attachment: %d %d", empty.Code, got.Code)
	}
	r := httptest.NewRequest("DELETE", "/api/admin/articles/"+article+"/attachments/"+meta.ID, nil)
	r = r.WithContext(withIdentity(r, blobAdmin))
	del := httptest.NewRecorder()
	mux.ServeHTTP(del, r)
	if del.Code != 200 || blobRows(t, a) != 1 {
		t.Fatalf("delete: %d rows=%d", del.Code, blobRows(t, a))
	}
	// Deleting the article removes the remaining body too.
	r = httptest.NewRequest("DELETE", "/api/admin/articles/"+article, nil)
	r = r.WithContext(withIdentity(r, blobAdmin))
	del = httptest.NewRecorder()
	mux.ServeHTTP(del, r)
	if del.Code != 200 || blobRows(t, a) != 0 {
		t.Fatalf("article delete: %d rows=%d", del.Code, blobRows(t, a))
	}
}

func TestAttachmentBlobsFailedWritesLeaveNothingHalfDone(t *testing.T) {
	a, mux, _, article := blobFixture(t)
	if _, err := a.Store.db.Exec("CREATE TRIGGER blob_test_fail BEFORE UPDATE ON control_state BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	if w := uploadBlob(t, mux, article, "a.txt", []byte("never saved")); w.Code == 201 {
		t.Fatal("upload succeeded while the state write failed")
	}
	if _, err := a.Store.db.Exec("DROP TRIGGER blob_test_fail"); err != nil {
		t.Fatal(err)
	}
	if blobRows(t, a) != 0 {
		t.Fatal("a failed upload left a body behind")
	}
	w := uploadBlob(t, mux, article, "kept.txt", []byte("kept"))
	var meta Attachment
	_ = json.Unmarshal(w.Body.Bytes(), &meta)
	if _, err := a.Store.db.Exec("CREATE TRIGGER blob_test_fail BEFORE UPDATE ON control_state BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("DELETE", "/api/admin/articles/"+article+"/attachments/"+meta.ID, nil)
	r = r.WithContext(withIdentity(r, blobAdmin))
	mux.ServeHTTP(httptest.NewRecorder(), r)
	if _, err := a.Store.db.Exec("DROP TRIGGER blob_test_fail"); err != nil {
		t.Fatal(err)
	}
	if blobRows(t, a) != 1 || downloadBlob(mux, article, meta.ID).Code != 200 {
		t.Fatal("a failed delete removed the body")
	}
}

func TestAttachmentBlobsMigrationBackupAndRestore(t *testing.T) {
	a, mux, backups, article := blobFixture(t)
	// Legacy inline attachments, including an empty one.
	inline := map[string][]byte{"legacy-a": []byte("legacy body a"), "legacy-b": []byte("legacy body b same len"), "legacy-empty": {}}
	if err := a.Store.Update(func(s *State) error {
		art, _ := LoadDoc[Article](s, "articles", article)
		for id, data := range inline {
			meta := Attachment{ID: id, Name: id + ".txt", Size: len(data), Type: "text/plain"}
			art.Attachments = append(art.Attachments, meta)
			if err := SaveDoc(s, "attachments", id, attachmentObject{ArticleID: article, Metadata: meta, Bytes: data}); err != nil {
				return err
			}
		}
		return SaveDoc(s, "articles", article, art)
	}); err != nil {
		t.Fatal(err)
	}
	fresh := uploadBlob(t, mux, article, "fresh.txt", []byte("table body"))
	var freshMeta Attachment
	_ = json.Unmarshal(fresh.Body.Bytes(), &freshMeta)
	// Mixed layout: a backup carries every body inline and validates.
	var before []byte
	if err := a.Store.View(func(s *State) error {
		var err error
		before, err = backups.pack(s)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := backups.unpack(before)
	if err != nil || validateRestoreReferences(snapshot) != nil {
		t.Fatalf("mixed backup invalid: %v", err)
	}
	if object, _ := LoadDoc[attachmentObject](snapshot, "attachments", freshMeta.ID); string(object.Bytes) != "table body" || object.StoredInTable {
		t.Fatalf("table body not inlined: %+v", object)
	}
	// Migration moves inline bodies in batches and can resume.
	moved, err := a.migrateAttachments(2)
	if err != nil || moved != 2 {
		t.Fatalf("first batch: %d %v", moved, err)
	}
	a.migrateAllAttachments(t.Context())
	_ = a.Store.View(func(s *State) error {
		for id := range inline {
			raw := s.Docs["attachments"][id]
			if !bytes.Contains(raw, []byte(`"storedInTable":true`)) {
				t.Fatalf("%s not migrated: %s", id, raw)
			}
		}
		return nil
	})
	for id, data := range inline {
		if got := downloadBlob(mux, article, id); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), data) {
			t.Fatalf("%s after migration: %d", id, got.Code)
		}
	}
	// Concurrent backup and deletion: the backup holds either the complete
	// attachment or none of it.
	var wg sync.WaitGroup
	var during []byte
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = a.Store.View(func(s *State) error { during, _ = backups.pack(s); return nil })
	}()
	go func() {
		defer wg.Done()
		r := httptest.NewRequest("DELETE", "/api/admin/articles/"+article+"/attachments/legacy-a", nil)
		r = r.WithContext(withIdentity(r, blobAdmin))
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}()
	wg.Wait()
	if snap, err := backups.unpack(during); err != nil || validateRestoreReferences(snap) != nil {
		t.Fatalf("concurrent backup inconsistent: %v", err)
	}
	// Restoring the earlier backup puts every body back byte for byte and
	// leaves no orphaned rows.
	if err := a.Store.Update(func(s *State) error { s.Settings["maintenance"] = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Update(func(s *State) error {
		inlined, err := inlineAttachmentDocs(s)
		if err != nil {
			return err
		}
		s.Docs["attachments"] = inlined
		merged, _, err := mergeSafeRestore(s, snapshot)
		if err != nil {
			return err
		}
		blobs := s.blobs
		*s = *merged
		s.blobs = blobs
		return deleteOrphanBlobs(s)
	}); err != nil {
		t.Fatal(err)
	}
	if blobRows(t, a) != 0 {
		t.Fatalf("orphaned bodies after restore: %d", blobRows(t, a))
	}
	for id, data := range map[string][]byte{"legacy-a": inline["legacy-a"], freshMeta.ID: []byte("table body")} {
		if got := downloadBlob(mux, article, id); got.Code != 200 || !bytes.Equal(got.Body.Bytes(), data) {
			t.Fatalf("%s after restore: %d", id, got.Code)
		}
	}
	// Downgrade backfill: every body back inline and verified.
	if _, err := a.migrateAttachments(100); err != nil {
		t.Fatal(err)
	}
	if moved, err := inlineStoredAttachments(a.Store); err != nil || moved == 0 {
		t.Fatalf("backfill: %d %v", moved, err)
	}
	_ = a.Store.View(func(s *State) error {
		for id, raw := range s.Docs["attachments"] {
			if bytes.Contains(raw, []byte(`"storedInTable":true`)) {
				t.Fatalf("%s still table-only after backfill", id)
			}
		}
		return nil
	})
	if got := downloadBlob(mux, article, "legacy-b"); got.Code != 200 || string(got.Body.Bytes()) != "legacy body b same len" {
		t.Fatal("backfilled body unreadable")
	}
	// A backup that claims table storage is rejected.
	bad, _ := cloneState(snapshot)
	object, _ := LoadDoc[attachmentObject](bad, "attachments", "legacy-empty")
	object.StoredInTable = true
	_ = SaveDoc(bad, "attachments", "legacy-empty", object)
	if validateRestoreReferences(bad) == nil {
		t.Fatal("backup with table-stored attachment accepted")
	}
}

func TestAttachmentBlobsCountTowardCapacity(t *testing.T) {
	a, mux, _, article := blobFixture(t)
	previous := backupContentBudget
	base := 0
	_ = a.Store.View(func(s *State) error {
		raw, _ := json.Marshal(s)
		base = backupPackedBudget(len(raw))
		return nil
	})
	// Room for one 40 KiB body (about 55 KiB packed), not two.
	backupContentBudget = base + 80<<10
	defer func() { backupContentBudget = previous }()
	if w := uploadBlob(t, mux, article, "big.txt", bytes.Repeat([]byte("x"), 40<<10)); w.Code != 201 {
		t.Fatalf("first upload: %d %s", w.Code, w.Body.String())
	}
	w := uploadBlob(t, mux, article, "big2.txt", bytes.Repeat([]byte("y"), 40<<10))
	if w.Code == 201 || !strings.Contains(w.Body.String(), "内容预算") {
		t.Fatalf("table bodies not counted: %d %s", w.Code, w.Body.String())
	}
	if blobRows(t, a) != 1 {
		t.Fatal("rejected upload left a body")
	}
}

// benchmarkAttachmentWrites measures one small state write (an executor
// heartbeat-sized change) with 20 MiB of attachments, inline or in the table.
func benchmarkAttachmentWrites(b *testing.B, migrate bool) {
	a, err := New(Config{DataDir: b.TempDir(), MasterKey: strings.Repeat("56", 32), AdminEmail: "12345678@qq.com", AdminPassword: "Blob-Bench-Password-901!"})
	if err != nil {
		b.Fatal(err)
	}
	defer a.Close()
	body := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	if err := a.Store.Update(func(s *State) error {
		art := Article{ID: "bench", Title: "bench"}
		for i := 0; i < 20; i++ {
			id := "bench-" + string(rune('a'+i))
			meta := Attachment{ID: id, Name: id, Size: len(body), Type: "application/octet-stream"}
			art.Attachments = append(art.Attachments, meta)
			if err := SaveDoc(s, "attachments", id, attachmentObject{ArticleID: art.ID, Metadata: meta, Bytes: body}); err != nil {
				return err
			}
		}
		return SaveDoc(s, "articles", art.ID, art)
	}); err != nil {
		b.Fatal(err)
	}
	if migrate {
		a.migrateAllAttachments(context.Background())
	}
	var payload int
	_ = a.Store.db.QueryRow("SELECT length(payload) FROM control_state WHERE id=1").Scan(&payload)
	b.ReportMetric(float64(payload), "payload-bytes")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := a.Store.Update(func(s *State) error { s.Settings["benchTick"] = i; return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAttachmentWritesInline(b *testing.B) { benchmarkAttachmentWrites(b, false) }
func BenchmarkAttachmentWritesTable(b *testing.B)  { benchmarkAttachmentWrites(b, true) }
