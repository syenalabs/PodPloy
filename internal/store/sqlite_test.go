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

// An app table from before image apps existed must be upgraded without
// losing apps or their deployment history.
func TestMigrateMakesRepoOptionalAndKeepsDeployments(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := []string{
		`CREATE TABLE IF NOT EXISTS repositories (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, provider TEXT NOT NULL, clone_url TEXT NOT NULL, default_branch TEXT NOT NULL, username TEXT NOT NULL DEFAULT '', token_enc TEXT NOT NULL DEFAULT '', webhook_secret_enc TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS apps (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, slug TEXT NOT NULL UNIQUE, repo_id INTEGER NOT NULL REFERENCES repositories(id), branch TEXT NOT NULL, dockerfile TEXT NOT NULL DEFAULT 'Dockerfile', container_port INTEGER NOT NULL, host_port INTEGER NOT NULL UNIQUE, network_mode TEXT NOT NULL DEFAULT 'bridge', health_path TEXT NOT NULL DEFAULT '', domain TEXT NOT NULL DEFAULT '', admin_app INTEGER NOT NULL DEFAULT 0, auto_deploy INTEGER NOT NULL DEFAULT 1, require_approval INTEGER NOT NULL DEFAULT 0, env_enc TEXT NOT NULL DEFAULT '', current_image TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'created', created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS deployments (id INTEGER PRIMARY KEY AUTOINCREMENT, app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE, status TEXT NOT NULL, commit_sha TEXT NOT NULL DEFAULT '', image_tag TEXT NOT NULL DEFAULT '', previous_image TEXT NOT NULL DEFAULT '', log_text TEXT NOT NULL DEFAULT '', trigger_source TEXT NOT NULL DEFAULT 'manual', requested_by TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, started_at TEXT NOT NULL DEFAULT '', finished_at TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO repositories(name,provider,clone_url,default_branch,created_at) VALUES('r','github','https://github.com/o/r.git','main','t')`,
		`INSERT INTO apps(name,slug,repo_id,branch,container_port,host_port,created_at,updated_at) VALUES('web','web',1,'main',8000,20080,'t','t')`,
		`INSERT INTO deployments(app_id,status,created_at) VALUES(1,'success','t')`,
	}
	for _, q := range old {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	deps, _ := db.Query(`SELECT COUNT(*) AS n FROM deployments`)
	if deps[0]["n"] != int64(1) {
		t.Fatalf("deployments lost during migration: %v", deps)
	}
	apps, _ := db.Query(`SELECT name,source_type,restart_policy,publish_address FROM apps`)
	if len(apps) != 1 || apps[0]["source_type"] != "git" || apps[0]["restart_policy"] != "always" || apps[0]["publish_address"] != "127.0.0.1" {
		t.Fatalf("unexpected apps after migration: %v", apps)
	}
	if _, err := db.Exec(`INSERT INTO apps(name,slug,repo_id,branch,container_port,host_port,source_type,image,created_at,updated_at) VALUES('img','img',NULL,'',80,20081,'image','nginx:1.27','t','t')`); err != nil {
		t.Fatalf("image app without repository should be allowed: %v", err)
	}
	// The foreign key from deployments to apps must still cascade.
	if _, err := db.Exec(`DELETE FROM apps WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	deps, _ = db.Query(`SELECT COUNT(*) AS n FROM deployments`)
	if deps[0]["n"] != int64(0) {
		t.Fatalf("expected cascade delete, got %v", deps)
	}
}
