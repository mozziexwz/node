package control

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// State is the transaction boundary shared by identity, billing and execution.
// Callbacks must not retain pointers to it or perform external network work.
type State struct {
	Users    map[string]*User                      `json:"users"`
	Sessions map[string]*Session                   `json:"sessions"`
	Settings map[string]any                        `json:"settings"`
	Docs     map[string]map[string]json.RawMessage `json:"docs"`
	// blobs reaches attachment bodies on this transaction's connection; it is
	// never serialized and is nil outside a Store transaction.
	blobs *blobAccess
}

type Store struct {
	db      *sql.DB
	dialect string
	mu      sync.Mutex
	// writes counts payload changes committed by this process. In-memory
	// indexes compare it to know when they must be rebuilt.
	writes atomic.Int64
	// decodes counts full payload decodes, for measuring hot paths.
	decodes atomic.Int64
}

// slowTransaction is the write duration logged as a warning.
const slowTransaction = 200 * time.Millisecond

func newState() *State {
	return &State{Users: map[string]*User{}, Sessions: map[string]*Session{}, Settings: map[string]any{}, Docs: map[string]map[string]json.RawMessage{}}
}

func openStore(c Config) (*Store, error) {
	driver, source, dialect := "sqlite", c.DatabaseURL, "sqlite"
	if strings.HasPrefix(source, "postgres://") || strings.HasPrefix(source, "postgresql://") {
		driver, dialect = "pgx", "postgres"
	} else {
		if source == "" {
			if err := os.MkdirAll(c.DataDir, 0700); err != nil {
				return nil, err
			}
			source = filepath.Join(c.DataDir, "msboost.db")
		}
		source = strings.TrimPrefix(source, "sqlite://")
	}
	db, err := sql.Open(driver, source)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{db: db, dialect: dialect}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if dialect == "sqlite" {
		for _, query := range []string{"PRAGMA journal_mode=WAL", "PRAGMA busy_timeout=15000", "PRAGMA foreign_keys=ON", "PRAGMA synchronous=FULL"} {
			if _, err = db.ExecContext(ctx, query); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	if _, err = db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS control_state (id INTEGER PRIMARY KEY, payload TEXT NOT NULL, revision BIGINT NOT NULL DEFAULT 0)"); err != nil {
		db.Close()
		return nil, err
	}
	blobType := "BLOB"
	if dialect == "postgres" {
		blobType = "BYTEA"
	}
	if _, err = db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS attachment_blobs (id TEXT PRIMARY KEY, article_id TEXT NOT NULL, data "+blobType+" NOT NULL, created_at BIGINT NOT NULL)"); err != nil {
		db.Close()
		return nil, err
	}
	initial, _ := json.Marshal(newState())
	query := "INSERT INTO control_state(id,payload,revision) VALUES(1,?,0) ON CONFLICT(id) DO NOTHING"
	if dialect == "postgres" {
		query = "INSERT INTO control_state(id,payload,revision) VALUES(1,$1,0) ON CONFLICT(id) DO NOTHING"
	}
	if _, err = db.ExecContext(ctx, query, string(initial)); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Writes reports how many changed payloads this process has committed.
func (s *Store) Writes() int64 { return s.writes.Load() }

// Decodes reports how many times this process decoded the whole payload.
func (s *Store) Decodes() int64 { return s.decodes.Load() }

// Revision reads only the database revision, which every committed payload
// change increments, including writes made by another process.
func (s *Store) Revision() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var revision int64
	err := s.db.QueryRowContext(ctx, "SELECT revision FROM control_state WHERE id=1").Scan(&revision)
	return revision, err
}

// Snapshot decodes a private copy of the state together with the revision
// of that same row, read in one statement.
func (s *Store) Snapshot() (*State, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var raw string
	var revision int64
	if err := s.db.QueryRowContext(ctx, "SELECT revision, payload FROM control_state WHERE id=1").Scan(&revision, &raw); err != nil {
		return nil, 0, err
	}
	state := newState()
	s.decodes.Add(1)
	if err := json.Unmarshal([]byte(raw), state); err != nil {
		return nil, 0, fmt.Errorf("decode persisted state: %w", err)
	}
	if state.Users == nil || state.Sessions == nil || state.Settings == nil || state.Docs == nil {
		return nil, 0, errors.New("incomplete persisted database state")
	}
	return state, revision, nil
}

func (s *Store) View(fn func(*State) error) error   { return s.transaction(false, fn) }
func (s *Store) Update(fn func(*State) error) error { return s.transaction(true, fn) }

func (s *Store) transaction(write bool, fn func(*State) error) (err error) {
	return s.transactionWithBackupPause(write, false, fn)
}

// Only the local backup gate acquire/release path may bypass an existing gate.
// The check is inside the same row lock as the callback, not a cached precheck.
func (s *Store) transactionWithBackupPause(write, gateOperation bool, fn func(*State) error) (err error) {
	return s.transactionOptions(write, gateOperation, false, fn)
}

// importRestoredState writes a complete restored state into a brand-new,
// empty recovery target. The state came from a backup already verified
// within the 100 MiB limit; restore isolation adds a few KiB of records on
// top, which the ordinary growth guard would refuse for a backup near that
// limit. Only the offline restore of a fresh target uses it.
func (s *Store) importRestoredState(fn func(*State) error) error {
	return s.transactionOptions(true, false, true, fn)
}

func (s *Store) transactionOptions(write, gateOperation, importing bool, fn func(*State) error) (err error) {
	// A single connection prevents local read/modify/write races. BEGIN IMMEDIATE
	// (SQLite) and FOR UPDATE (Postgres) also serialize independent processes.
	s.mu.Lock()
	defer s.mu.Unlock()
	// Every request waits behind a slow write; make them visible.
	started := time.Now()
	defer func() {
		if elapsed := time.Since(started); write && elapsed > slowTransaction {
			slog.Warn("slow store transaction", "ms", elapsed.Milliseconds(), "failed", err != nil)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	begin := "BEGIN"
	if write && s.dialect == "sqlite" {
		begin = "BEGIN IMMEDIATE"
	}
	// Reads on PostgreSQL see one snapshot for the payload and the
	// attachment bodies read after it.
	if !write && s.dialect == "postgres" {
		begin = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"
	}
	if _, err = conn.ExecContext(ctx, begin); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	query := "SELECT payload FROM control_state WHERE id=1"
	if write && s.dialect == "postgres" {
		query += " FOR UPDATE"
	}
	var raw string
	if err = conn.QueryRowContext(ctx, query).Scan(&raw); err != nil {
		return err
	}
	state := newState()
	s.decodes.Add(1)
	if err = json.Unmarshal([]byte(raw), state); err != nil {
		return fmt.Errorf("decode persisted state: %w", err)
	}
	if state.Users == nil || state.Sessions == nil || state.Settings == nil || state.Docs == nil {
		return errors.New("incomplete persisted database state")
	}
	if write && !gateOperation && backupPauseGatePresent(state) {
		return ErrBackupPauseActive
	}
	state.blobs = &blobAccess{ctx: ctx, conn: conn, dialect: s.dialect}
	if err = fn(state); err != nil {
		return err
	}
	changed := false
	if write {
		var encoded []byte
		if encoded, err = json.Marshal(state); err != nil {
			return err
		}
		// Periodic maintenance and agent polling mostly change nothing. Encoding is
		// deterministic, so identical bytes mean there is nothing to persist.
		changed = string(encoded) != raw
		if changed {
			// Table-stored attachment bodies count as they will be packed.
			if !importing && backupPackedBudget(len(encoded)+attachmentTableBytes(state)) > backupMaxBytes && len(encoded) >= len(raw) {
				return errBackupStateCapacity
			}
			query = "UPDATE control_state SET payload=?,revision=revision+1 WHERE id=1"
			if s.dialect == "postgres" {
				query = "UPDATE control_state SET payload=$1,revision=revision+1 WHERE id=1"
			}
			if _, err = conn.ExecContext(ctx, query, string(encoded)); err != nil {
				return err
			}
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	committed = err == nil
	if committed && changed {
		s.writes.Add(1)
	}
	return err
}

func LoadDoc[T any](s *State, collection, id string) (v T, ok bool) {
	raw, found := s.Docs[collection][id]
	if !found {
		return v, false
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, false
	}
	return v, true
}

func SaveDoc(s *State, collection, id string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.Docs[collection] == nil {
		s.Docs[collection] = map[string]json.RawMessage{}
	}
	s.Docs[collection][id] = raw
	return nil
}

func DeleteDoc(s *State, collection, id string) { delete(s.Docs[collection], id) }

func ListDocs[T any](s *State, collection string) []T {
	docs := s.Docs[collection]
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	items := make([]T, 0, len(ids))
	for _, id := range ids {
		if v, ok := LoadDoc[T](s, collection, id); ok {
			items = append(items, v)
		}
	}
	return items
}

type orderInputError struct{ msg string }

func (e orderInputError) Error() string { return e.msg }

func applyCustomOrder[T any](items []T, ids []string, getID func(T) string, setOrder func(*T, int), notFoundMsg string) ([]T, []string, error) {
	if len(ids) == 0 {
		return nil, nil, orderInputError{msg: "请提供有效的排序 ID 列表"}
	}
	byID := make(map[string]T, len(items))
	for _, item := range items {
		byID[getID(item)] = item
	}
	seen := make(map[string]bool, len(ids))
	ordered := make([]T, 0, len(items))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			return nil, nil, orderInputError{msg: "排序列表包含无效或重复的 ID"}
		}
		item, ok := byID[id]
		if !ok {
			return nil, nil, orderInputError{msg: notFoundMsg}
		}
		seen[id] = true
		ordered = append(ordered, item)
	}
	for _, item := range items {
		if !seen[getID(item)] {
			ordered = append(ordered, item)
		}
	}
	finalIDs := make([]string, len(ordered))
	for i := range ordered {
		setOrder(&ordered[i], i+1)
		finalIDs[i] = getID(ordered[i])
	}
	return ordered, finalIDs, nil
}
