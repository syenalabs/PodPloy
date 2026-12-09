package store

import (
	"path/filepath"
	"testing"
)

func TestOpenMigrateAndRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "podploy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	id, err := db.Exec(`INSERT INTO audit_events(actor,action,target,details,created_at) VALUES(?,?,?,?,?)`, "test", "test", "target", "details", "2026-12-09T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if id != 1 {
		t.Fatalf("expected inserted row ID 1, got %d", id)
	}
	secondID, err := db.Exec(`INSERT INTO audit_events(actor,action,target,details,created_at) VALUES(?,?,?,?,?)`, "test", "second", "target", "details", "2026-12-09T00:01:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if secondID != 2 {
		t.Fatalf("expected inserted row ID 2, got %d", secondID)
	}
	changed, err := db.Exec(`UPDATE audit_events SET details=? WHERE id=?`, "updated", secondID)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("expected one changed row, got %d", changed)
	}
	rows, err := db.Query(`SELECT actor,action,target FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0]["actor"] != "test" || rows[1]["action"] != "second" {
		t.Fatalf("unexpected rows: %#v", rows)
	}
	backup := filepath.Join(t.TempDir(), "backup.sqlite")
	if err := db.BackupTo(backup); err != nil {
		t.Fatalf("backup failed: %v", err)
	}
	copyDB, err := Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	defer copyDB.Close()
	copyRows, err := copyDB.Query(`SELECT COUNT(*) AS n FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	if len(copyRows) != 1 || copyRows[0]["n"] != int64(2) {
		t.Fatalf("backup did not preserve records: %#v", copyRows)
	}
}
