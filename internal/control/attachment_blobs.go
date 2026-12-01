package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Attachment bodies live in attachment_blobs, not in the control_state row
// that every request decodes. The metadata in the "attachments" collection
// says where a body is: StoredInTable reads the table, otherwise the older
// inline Bytes (which also covers zero-byte files). Every change to a body is
// made on the connection of the state transaction, so the body and its
// metadata commit or roll back together.

// blobAccess is the attachment table on the current transaction's connection.
type blobAccess struct {
	ctx     context.Context
	conn    *sql.Conn
	dialect string
}

func (b *blobAccess) query(sqlite string) string {
	if b.dialect != "postgres" {
		return sqlite
	}
	out, n := []byte{}, 0
	for i := 0; i < len(sqlite); i++ {
		if sqlite[i] == '?' {
			n++
			out = append(out, '$')
			out = append(out, []byte(itoaSmall(n))...)
			continue
		}
		out = append(out, sqlite[i])
	}
	return string(out)
}

func itoaSmall(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoaSmall(n/10) + string(rune('0'+n%10))
}

var errNoBlobAccess = errors.New("附件存储不可用")

func (b *blobAccess) put(id, articleID string, data []byte) error {
	if b == nil {
		return errNoBlobAccess
	}
	if data == nil {
		data = []byte{}
	}
	_, err := b.conn.ExecContext(b.ctx, b.query("INSERT INTO attachment_blobs(id,article_id,data,created_at) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET article_id=excluded.article_id, data=excluded.data"), id, articleID, data, time.Now().UnixMilli())
	return err
}

func (b *blobAccess) get(id string) ([]byte, bool, error) {
	if b == nil {
		return nil, false, errNoBlobAccess
	}
	var data []byte
	err := b.conn.QueryRowContext(b.ctx, b.query("SELECT data FROM attachment_blobs WHERE id=?"), id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return data, err == nil, err
}

func (b *blobAccess) remove(id string) error {
	if b == nil {
		return errNoBlobAccess
	}
	_, err := b.conn.ExecContext(b.ctx, b.query("DELETE FROM attachment_blobs WHERE id=?"), id)
	return err
}

func (b *blobAccess) ids() ([]string, error) {
	if b == nil {
		return nil, errNoBlobAccess
	}
	rows, err := b.conn.QueryContext(b.ctx, "SELECT id FROM attachment_blobs")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func contentSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// attachmentBytes returns a body from wherever its metadata says it is.
func attachmentBytes(s *State, object attachmentObject) ([]byte, error) {
	if !object.StoredInTable {
		return object.Bytes, nil
	}
	data, ok, err := s.blobs.get(object.Metadata.ID)
	if err != nil {
		return nil, err
	}
	if !ok || len(data) != object.Metadata.Size {
		return nil, errors.New("附件正文缺失或大小不一致")
	}
	return data, nil
}

// inlineAttachmentDocs returns the attachments collection in its original
// inline form (Bytes present, no table flag), read in this transaction. It
// is the single representation used by every backup, rollback copy, restore
// preflight and export, so BackupEnvelope v1 is unchanged.
func inlineAttachmentDocs(s *State) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(s.Docs["attachments"]))
	for id, raw := range s.Docs["attachments"] {
		if !bytes.Contains(raw, []byte(`"storedInTable":true`)) {
			out[id] = raw
			continue
		}
		var object attachmentObject
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, errors.New("附件元数据无效")
		}
		data, err := attachmentBytes(s, object)
		if err != nil {
			return nil, err
		}
		object.Bytes, object.StoredInTable, object.SHA256 = data, false, ""
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, err
		}
		out[id] = encoded
	}
	return out, nil
}

// attachmentTableBytes is what the table-stored bodies would add to the
// packed state: the base64 JSON encoding of each body, computed from the
// verified metadata size so no body has to be read.
func attachmentTableBytes(s *State) int {
	total := 0
	for _, raw := range s.Docs["attachments"] {
		if !bytes.Contains(raw, []byte(`"storedInTable":true`)) {
			continue
		}
		var object attachmentObject
		if json.Unmarshal(raw, &object) == nil && object.StoredInTable && object.Metadata.Size >= 0 {
			total += base64.StdEncoding.EncodedLen(object.Metadata.Size) + len(`,"bytes":""`)
		}
	}
	return total
}

// deleteOrphanBlobs removes bodies no table-stored attachment refers to, for
// example after a restore replaced the attachments with inline copies.
func deleteOrphanBlobs(s *State) error {
	ids, err := s.blobs.ids()
	if err != nil {
		return err
	}
	for _, id := range ids {
		object, ok := LoadDoc[attachmentObject](s, "attachments", id)
		if ok && object.StoredInTable {
			continue
		}
		if err := s.blobs.remove(id); err != nil {
			return err
		}
	}
	return nil
}

// migrateAttachments moves up to batch inline bodies into the table. Each
// one is written, read back and compared before its metadata changes, all in
// one transaction; an interrupted run simply continues next time.
func (a *App) migrateAttachments(batch int) (int, error) {
	moved := 0
	err := a.Store.Update(func(s *State) error {
		for id, raw := range s.Docs["attachments"] {
			if moved >= batch {
				break
			}
			if bytes.Contains(raw, []byte(`"storedInTable":true`)) {
				continue
			}
			var object attachmentObject
			if json.Unmarshal(raw, &object) != nil || object.Metadata.ID != id || len(object.Bytes) != object.Metadata.Size {
				continue
			}
			if err := s.blobs.put(id, object.ArticleID, object.Bytes); err != nil {
				return err
			}
			back, ok, err := s.blobs.get(id)
			if err != nil || !ok || !bytes.Equal(back, object.Bytes) {
				return errors.New("附件迁移读回校验失败")
			}
			object.SHA256 = contentSHA256(object.Bytes)
			object.Bytes, object.StoredInTable = nil, true
			if err := SaveDoc(s, "attachments", id, object); err != nil {
				return err
			}
			moved++
		}
		return nil
	})
	return moved, err
}

func (a *App) migrateAllAttachments(ctx context.Context) {
	for ctx.Err() == nil {
		moved, err := a.migrateAttachments(4)
		if err != nil {
			log.Printf("attachment migration deferred: %v", err)
			return
		}
		if moved == 0 {
			return
		}
	}
}

// inlineStoredAttachments copies every table body back into its metadata and
// reads it back, for switching to a binary that only knows inline bodies.
// The table rows stay; a later upgrade migrates the inline copies again.
func inlineStoredAttachments(store *Store) (int, error) {
	moved := 0
	err := store.Update(func(s *State) error {
		inlined, err := inlineAttachmentDocs(s)
		if err != nil {
			return err
		}
		for id, raw := range inlined {
			if !bytes.Equal(raw, s.Docs["attachments"][id]) {
				moved++
			}
		}
		s.Docs["attachments"] = inlined
		return nil
	})
	if err != nil {
		return 0, err
	}
	// Read back and compare every body with its table copy.
	err = store.View(func(s *State) error {
		for id, raw := range s.Docs["attachments"] {
			var object attachmentObject
			if json.Unmarshal(raw, &object) != nil || object.StoredInTable || len(object.Bytes) != object.Metadata.Size {
				return errors.New("附件 " + id + " 回填后核对失败")
			}
			if data, ok, err := s.blobs.get(id); err == nil && ok && !bytes.Equal(data, object.Bytes) {
				return errors.New("附件 " + id + " 回填内容与正文表不一致")
			}
		}
		return nil
	})
	return moved, err
}

// InlineAttachmentsForDowngrade is msboost-restore attachments-inline: run it
// after stopping the panel and before starting a version without the
// attachment table.
func InlineAttachmentsForDowngrade(databaseURL, dataDir string) (int, error) {
	// This works on the existing site database only. Without a PostgreSQL
	// address, openStore would quietly create an empty SQLite database (and
	// its directory) and report success with nothing moved.
	if !strings.HasPrefix(databaseURL, "postgres://") && !strings.HasPrefix(databaseURL, "postgresql://") {
		path := strings.TrimPrefix(databaseURL, "sqlite://")
		if path == "" {
			if dataDir == "" {
				return 0, errors.New("未找到站点数据库：请在网站容器内运行（需要 DATABASE_URL / DATABASE_HOST 或 DATA_DIR）")
			}
			path = filepath.Join(dataDir, "msboost.db")
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return 0, errors.New("未找到现有站点数据库 " + path + "；不会新建数据库")
		}
	}
	store, err := openStore(Config{DatabaseURL: databaseURL, DataDir: dataDir})
	if err != nil {
		return 0, err
	}
	defer store.Close()
	return inlineStoredAttachments(store)
}
