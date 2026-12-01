package control

import (
	"os"
	"path/filepath"
	"testing"
)

// The downgrade helper works on the existing site database only: without one
// it fails instead of creating an empty SQLite database and reporting success.
func TestInlineAttachmentsNeverCreatesADatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if _, err := InlineAttachmentsForDowngrade("", dir); err == nil {
		t.Fatal("missing database reported as success")
	}
	if _, err := os.Stat(filepath.Join(dir, "msboost.db")); !os.IsNotExist(err) {
		t.Fatal("an empty database was created")
	}
	if _, err := InlineAttachmentsForDowngrade("", ""); err == nil {
		t.Fatal("no database location reported as success")
	}
}
