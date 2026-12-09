package store

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>
static int podploy_bind_text(sqlite3_stmt *s, int i, const char *v, int n) { return sqlite3_bind_text(s, i, v, n, SQLITE_TRANSIENT); }
static int podploy_bind_blob(sqlite3_stmt *s, int i, const void *v, int n) { return sqlite3_bind_blob(s, i, v, n, SQLITE_TRANSIENT); }
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unsafe"
)

type DB struct {
	mu  sync.Mutex
	ptr *C.sqlite3
}

func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	cp := C.CString(path)
	defer C.free(unsafe.Pointer(cp))
	var db *C.sqlite3
	if rc := C.sqlite3_open_v2(cp, &db, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE|C.SQLITE_OPEN_FULLMUTEX, nil); rc != C.SQLITE_OK {
		msg := "sqlite open failed"
		if db != nil {
			msg = C.GoString(C.sqlite3_errmsg(db))
			C.sqlite3_close(db)
		}
		return nil, errors.New(msg)
	}
	d := &DB{ptr: db}
	_, err := d.Query("PRAGMA journal_mode=WAL")
	if err == nil {
		_, err = d.Exec("PRAGMA foreign_keys=ON")
	}
	if err == nil {
		_, err = d.Query("PRAGMA busy_timeout=5000")
	}
	if err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ptr == nil {
		return nil
	}
	rc := C.sqlite3_close(d.ptr)
	if rc != C.SQLITE_OK {
		return fmt.Errorf("sqlite close: %s", C.GoString(C.sqlite3_errmsg(d.ptr)))
	}
	d.ptr = nil
	return nil
}

func (d *DB) Exec(query string, args ...any) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmt, err := d.prepare(query)
	if err != nil {
		return 0, err
	}
	defer C.sqlite3_finalize(stmt)
	if err := bind(stmt, args); err != nil {
		return 0, err
	}
	rc := C.sqlite3_step(stmt)
	if rc != C.SQLITE_DONE {
		return 0, d.sqliteErr("sqlite exec", rc)
	}
	// Return the inserted row ID for INSERT statements because callers use
	// it to link related records. For UPDATE/DELETE return affected row count.
	trimmed := strings.TrimSpace(strings.ToUpper(query))
	if strings.HasPrefix(trimmed, "INSERT") || strings.HasPrefix(trimmed, "REPLACE") {
		return int64(C.sqlite3_last_insert_rowid(d.ptr)), nil
	}
	return int64(C.sqlite3_changes(d.ptr)), nil
}

func (d *DB) Query(query string, args ...any) ([]map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmt, err := d.prepare(query)
	if err != nil {
		return nil, err
	}
	defer C.sqlite3_finalize(stmt)
	if err := bind(stmt, args); err != nil {
		return nil, err
	}
	cols := int(C.sqlite3_column_count(stmt))
	names := make([]string, cols)
	for i := 0; i < cols; i++ {
		names[i] = C.GoString(C.sqlite3_column_name(stmt, C.int(i)))
	}
	rows := make([]map[string]any, 0)
	for {
		rc := C.sqlite3_step(stmt)
		if rc == C.SQLITE_DONE {
			break
		}
		if rc != C.SQLITE_ROW {
			return nil, d.sqliteErr("sqlite query", rc)
		}
		row := make(map[string]any, cols)
		for i := 0; i < cols; i++ {
			row[names[i]] = columnValue(stmt, C.int(i))
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (d *DB) BackupTo(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ptr == nil {
		return errors.New("database is closed")
	}
	cp := C.CString(path)
	defer C.free(unsafe.Pointer(cp))
	var dst *C.sqlite3
	if rc := C.sqlite3_open_v2(cp, &dst, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE|C.SQLITE_OPEN_FULLMUTEX, nil); rc != C.SQLITE_OK {
		if dst != nil {
			C.sqlite3_close(dst)
		}
		return fmt.Errorf("open backup database failed (code %d)", int(rc))
	}
	defer C.sqlite3_close(dst)
	mainName := C.CString("main")
	defer C.free(unsafe.Pointer(mainName))
	backup := C.sqlite3_backup_init(dst, mainName, d.ptr, mainName)
	if backup == nil {
		return fmt.Errorf("initialize SQLite backup failed: %s", C.GoString(C.sqlite3_errmsg(dst)))
	}
	rc := C.sqlite3_backup_step(backup, -1)
	finishRC := C.sqlite3_backup_finish(backup)
	if rc != C.SQLITE_DONE {
		return fmt.Errorf("SQLite backup step failed: code %d", int(rc))
	}
	if finishRC != C.SQLITE_OK {
		return fmt.Errorf("SQLite backup finish failed: code %d", int(finishRC))
	}
	return nil
}

func (d *DB) prepare(query string) (*C.sqlite3_stmt, error) {
	if d.ptr == nil {
		return nil, errors.New("database is closed")
	}
	cq := C.CString(query)
	defer C.free(unsafe.Pointer(cq))
	var stmt *C.sqlite3_stmt
	rc := C.sqlite3_prepare_v2(d.ptr, cq, -1, &stmt, nil)
	if rc != C.SQLITE_OK {
		return nil, d.sqliteErr("sqlite prepare", rc)
	}
	return stmt, nil
}
func (d *DB) sqliteErr(prefix string, rc C.int) error {
	if d.ptr == nil {
		return fmt.Errorf("%s: code %d", prefix, int(rc))
	}
	return fmt.Errorf("%s: %s (code %d)", prefix, C.GoString(C.sqlite3_errmsg(d.ptr)), int(rc))
}

func bind(stmt *C.sqlite3_stmt, args []any) error {
	for i, arg := range args {
		idx := C.int(i + 1)
		var rc C.int
		switch v := arg.(type) {
		case nil:
			rc = C.sqlite3_bind_null(stmt, idx)
		case string:
			p := C.CString(v)
			rc = C.podploy_bind_text(stmt, idx, p, C.int(len(v)))
			C.free(unsafe.Pointer(p))
		case []byte:
			if len(v) == 0 {
				rc = C.sqlite3_bind_zeroblob(stmt, idx, 0)
			} else {
				p := C.CBytes(v)
				rc = C.podploy_bind_blob(stmt, idx, p, C.int(len(v)))
				C.free(p)
			}
		case int:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case int64:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case uint64:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case bool:
			if v {
				rc = C.sqlite3_bind_int(stmt, idx, 1)
			} else {
				rc = C.sqlite3_bind_int(stmt, idx, 0)
			}
		case float64:
			rc = C.sqlite3_bind_double(stmt, idx, C.double(v))
		default:
			return fmt.Errorf("unsupported sqlite bind type %T", arg)
		}
		if rc != C.SQLITE_OK {
			return fmt.Errorf("sqlite bind parameter %d failed: %d", i+1, int(rc))
		}
	}
	return nil
}
func columnValue(stmt *C.sqlite3_stmt, i C.int) any {
	switch C.sqlite3_column_type(stmt, i) {
	case C.SQLITE_INTEGER:
		return int64(C.sqlite3_column_int64(stmt, i))
	case C.SQLITE_FLOAT:
		return float64(C.sqlite3_column_double(stmt, i))
	case C.SQLITE_TEXT:
		p := C.sqlite3_column_text(stmt, i)
		n := C.sqlite3_column_bytes(stmt, i)
		return C.GoStringN((*C.char)(unsafe.Pointer(p)), n)
	case C.SQLITE_BLOB:
		p := C.sqlite3_column_blob(stmt, i)
		n := C.sqlite3_column_bytes(stmt, i)
		if n == 0 {
			return []byte{}
		}
		return C.GoBytes(p, n)
	default:
		return nil
	}
}

func Migrate(d *DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL UNIQUE, password_hash TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sessions (token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, csrf_token TEXT NOT NULL, expires_at TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS repositories (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, provider TEXT NOT NULL, clone_url TEXT NOT NULL, default_branch TEXT NOT NULL, username TEXT NOT NULL DEFAULT '', token_enc TEXT NOT NULL DEFAULT '', webhook_secret_enc TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS apps (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, slug TEXT NOT NULL UNIQUE, repo_id INTEGER REFERENCES repositories(id), branch TEXT NOT NULL, dockerfile TEXT NOT NULL DEFAULT 'Dockerfile', container_port INTEGER NOT NULL, host_port INTEGER NOT NULL UNIQUE, network_mode TEXT NOT NULL DEFAULT 'bridge', health_path TEXT NOT NULL DEFAULT '', domain TEXT NOT NULL DEFAULT '', admin_app INTEGER NOT NULL DEFAULT 0, auto_deploy INTEGER NOT NULL DEFAULT 1, require_approval INTEGER NOT NULL DEFAULT 0, env_enc TEXT NOT NULL DEFAULT '', current_image TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'created', created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS deployments (id INTEGER PRIMARY KEY AUTOINCREMENT, app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE, status TEXT NOT NULL, commit_sha TEXT NOT NULL DEFAULT '', image_tag TEXT NOT NULL DEFAULT '', previous_image TEXT NOT NULL DEFAULT '', log_text TEXT NOT NULL DEFAULT '', trigger_source TEXT NOT NULL DEFAULT 'manual', requested_by TEXT NOT NULL DEFAULT '', scheduled_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, started_at TEXT NOT NULL DEFAULT '', finished_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value_enc TEXT NOT NULL, updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS audit_events (id INTEGER PRIMARY KEY AUTOINCREMENT, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL DEFAULT '', details TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS backups (id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, resource_name TEXT NOT NULL, file_path TEXT NOT NULL, size_bytes INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS registries (id INTEGER PRIMARY KEY AUTOINCREMENT, registry TEXT NOT NULL UNIQUE, username TEXT NOT NULL, auth_enc TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS git_connections (id INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', name TEXT NOT NULL DEFAULT '', base_url TEXT NOT NULL DEFAULT '', app_id INTEGER NOT NULL DEFAULT 0, app_slug TEXT NOT NULL DEFAULT '', html_url TEXT NOT NULL DEFAULT '', client_id TEXT NOT NULL DEFAULT '', client_secret_enc TEXT NOT NULL DEFAULT '', private_key_enc TEXT NOT NULL DEFAULT '', webhook_secret_enc TEXT NOT NULL DEFAULT '', access_token_enc TEXT NOT NULL DEFAULT '', refresh_token_enc TEXT NOT NULL DEFAULT '', token_expires_at TEXT NOT NULL DEFAULT '', account_login TEXT NOT NULL DEFAULT '', oauth_state TEXT NOT NULL DEFAULT '', state_expires_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_deployments_app ON deployments(app_id, id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_expiry ON sessions(expires_at)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_events(id DESC)`,
	}
	for _, q := range stmts {
		if _, err := d.Exec(q); err != nil {
			return err
		}
	}
	// Upgrade databases created by early development snapshots before
	// network_mode was added. This keeps updates non-destructive.
	columns, err := d.Query(`PRAGMA table_info(apps)`)
	if err != nil {
		return err
	}
	hasNetworkMode := false
	for _, col := range columns {
		if col["name"] == "network_mode" {
			hasNetworkMode = true
			break
		}
	}
	if !hasNetworkMode {
		if _, err := d.Exec(`ALTER TABLE apps ADD COLUMN network_mode TEXT NOT NULL DEFAULT 'bridge'`); err != nil {
			return err
		}
	}
	deploymentColumns, err := d.Query(`PRAGMA table_info(deployments)`)
	if err != nil {
		return err
	}
	hasScheduledAt := false
	for _, col := range deploymentColumns {
		if col["name"] == "scheduled_at" {
			hasScheduledAt = true
			break
		}
	}
	if !hasScheduledAt {
		if _, err := d.Exec(`ALTER TABLE deployments ADD COLUMN scheduled_at TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if err := addMissingColumns(d, "repositories", [][2]string{
		{"auth_type", `ALTER TABLE repositories ADD COLUMN auth_type TEXT NOT NULL DEFAULT 'token'`},
		{"connection_id", `ALTER TABLE repositories ADD COLUMN connection_id INTEGER NOT NULL DEFAULT 0`},
		{"installation_id", `ALTER TABLE repositories ADD COLUMN installation_id INTEGER NOT NULL DEFAULT 0`},
		{"full_name", `ALTER TABLE repositories ADD COLUMN full_name TEXT NOT NULL DEFAULT ''`},
	}); err != nil {
		return err
	}
	if err := allowImageApps(d); err != nil {
		return err
	}
	if err := addMissingColumns(d, "apps", [][2]string{
		{"source_type", `ALTER TABLE apps ADD COLUMN source_type TEXT NOT NULL DEFAULT 'git'`},
		{"image", `ALTER TABLE apps ADD COLUMN image TEXT NOT NULL DEFAULT ''`},
		{"build_context", `ALTER TABLE apps ADD COLUMN build_context TEXT NOT NULL DEFAULT '.'`},
		{"build_args_enc", `ALTER TABLE apps ADD COLUMN build_args_enc TEXT NOT NULL DEFAULT ''`},
		{"publish_address", `ALTER TABLE apps ADD COLUMN publish_address TEXT NOT NULL DEFAULT '127.0.0.1'`},
		{"extra_ports", `ALTER TABLE apps ADD COLUMN extra_ports TEXT NOT NULL DEFAULT ''`},
		{"network_name", `ALTER TABLE apps ADD COLUMN network_name TEXT NOT NULL DEFAULT ''`},
		{"volumes", `ALTER TABLE apps ADD COLUMN volumes TEXT NOT NULL DEFAULT ''`},
		{"restart_policy", `ALTER TABLE apps ADD COLUMN restart_policy TEXT NOT NULL DEFAULT 'always'`},
		{"memory_limit", `ALTER TABLE apps ADD COLUMN memory_limit TEXT NOT NULL DEFAULT ''`},
		{"cpu_limit", `ALTER TABLE apps ADD COLUMN cpu_limit TEXT NOT NULL DEFAULT ''`},
		{"command", `ALTER TABLE apps ADD COLUMN command TEXT NOT NULL DEFAULT ''`},
		{"build_type", `ALTER TABLE apps ADD COLUMN build_type TEXT NOT NULL DEFAULT 'dockerfile'`},
		{"watch_paths", `ALTER TABLE apps ADD COLUMN watch_paths TEXT NOT NULL DEFAULT ''`},
		{"keep_images", `ALTER TABLE apps ADD COLUMN keep_images INTEGER NOT NULL DEFAULT 5`},
		{"deploy_hook_enc", `ALTER TABLE apps ADD COLUMN deploy_hook_enc TEXT NOT NULL DEFAULT ''`},
	}); err != nil {
		return err
	}
	if err := addMissingColumns(d, "deployments", [][2]string{
		{"branch", `ALTER TABLE deployments ADD COLUMN branch TEXT NOT NULL DEFAULT ''`},
		{"commit_message", `ALTER TABLE deployments ADD COLUMN commit_message TEXT NOT NULL DEFAULT ''`},
		{"commit_author", `ALTER TABLE deployments ADD COLUMN commit_author TEXT NOT NULL DEFAULT ''`},
		{"requested_commit", `ALTER TABLE deployments ADD COLUMN requested_commit TEXT NOT NULL DEFAULT ''`},
		{"stage", `ALTER TABLE deployments ADD COLUMN stage TEXT NOT NULL DEFAULT ''`},
	}); err != nil {
		return err
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS webhook_deliveries (id INTEGER PRIMARY KEY AUTOINCREMENT, repo_id INTEGER NOT NULL DEFAULT 0, app_id INTEGER NOT NULL DEFAULT 0, provider TEXT NOT NULL DEFAULT '', event TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', commit_sha TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_repo ON webhook_deliveries(repo_id, id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_deployments_status ON deployments(status)`,
	} {
		if _, err := d.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// allowImageApps makes apps.repo_id nullable so an app can run a prebuilt
// registry image without a Git repository. SQLite cannot drop NOT NULL in
// place, so the table is rebuilt once, with foreign keys off so the rebuild
// does not cascade into deployments.
func allowImageApps(d *DB) error {
	cols, err := d.Query(`PRAGMA table_info(apps)`)
	if err != nil {
		return err
	}
	var names []string
	needed := false
	for _, c := range cols {
		names = append(names, fmt.Sprint(c["name"]))
		if c["name"] == "repo_id" && fmt.Sprint(c["notnull"]) == "1" {
			needed = true
		}
	}
	if !needed {
		return nil
	}
	create, err := d.Query(`SELECT sql FROM sqlite_master WHERE type='table' AND name='apps'`)
	if err != nil || len(create) == 0 {
		return fmt.Errorf("read apps schema: %v", err)
	}
	ddl := fmt.Sprint(create[0]["sql"])
	nullable := strings.Replace(ddl, "repo_id INTEGER NOT NULL REFERENCES", "repo_id INTEGER REFERENCES", 1)
	if nullable == ddl {
		return fmt.Errorf("unexpected apps schema; cannot make repo_id optional")
	}
	nullable = regexp.MustCompile(`^CREATE TABLE (IF NOT EXISTS )?"?apps"?\s*\(`).ReplaceAllString(nullable, "CREATE TABLE apps_new (")
	if !strings.HasPrefix(nullable, "CREATE TABLE apps_new (") {
		return fmt.Errorf("unexpected apps schema header; cannot make repo_id optional")
	}
	list := strings.Join(names, ",")
	if _, err := d.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer d.Exec(`PRAGMA foreign_keys=ON`)
	steps := []string{`BEGIN`, `DROP TABLE IF EXISTS apps_new`, nullable, `INSERT INTO apps_new(` + list + `) SELECT ` + list + ` FROM apps`, `DROP TABLE apps`, `ALTER TABLE apps_new RENAME TO apps`, `COMMIT`}
	for _, q := range steps {
		if _, err := d.Exec(q); err != nil {
			_, _ = d.Exec(`ROLLBACK`)
			return fmt.Errorf("make apps.repo_id optional: %w", err)
		}
	}
	return nil
}

// addMissingColumns runs each ALTER statement whose column is not present yet,
// so upgrades of existing databases stay non-destructive.
func addMissingColumns(d *DB, table string, cols [][2]string) error {
	existing, err := d.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, col := range existing {
		have[fmt.Sprint(col["name"])] = true
	}
	for _, c := range cols {
		if have[c[0]] {
			continue
		}
		if _, err := d.Exec(c[1]); err != nil {
			return err
		}
	}
	return nil
}
