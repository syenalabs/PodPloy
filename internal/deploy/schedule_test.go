package deploy

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/syenalabs/podploy/internal/config"
	"github.com/syenalabs/podploy/internal/podman"
	"github.com/syenalabs/podploy/internal/store"
)

func TestScheduleDueQueuesAndApproves(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "podploy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	repoID, err := db.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,created_at) VALUES('test','github','https://example.com/test.git','main',?)`, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	appID, err := db.Exec(`INSERT INTO apps(name,slug,repo_id,branch,container_port,host_port,created_at,updated_at) VALUES('test-app','test-app',?,'main',8080,18080,?,?)`, repoID, now(), now())
	if err != nil {
		t.Fatal(err)
	}
	approvalApp, err := db.Exec(`INSERT INTO apps(name,slug,repo_id,branch,container_port,host_port,require_approval,created_at,updated_at) VALUES('approval-app','approval-app',?,'main',8081,18081,1,?,?)`, repoID, now(), now())
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	queuedID, err := db.Exec(`INSERT INTO deployments(app_id,status,scheduled_at,created_at) VALUES(?,'scheduled',?,?)`, appID, past, now())
	if err != nil {
		t.Fatal(err)
	}
	approvalID, err := db.Exec(`INSERT INTO deployments(app_id,status,scheduled_at,created_at) VALUES(?,'scheduled',?,?)`, approvalApp, past, now())
	if err != nil {
		t.Fatal(err)
	}
	worker := NewWorker(db, config.Config{WorkerQueueSize: 10}, podman.Client{}, nil)
	if err := worker.scheduleDue(); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT id,status FROM deployments ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0]["id"] != queuedID || rows[0]["status"] != "queued" {
		t.Fatalf("unexpected queued deployment: %#v", rows)
	}
	if rows[1]["id"] != approvalID || rows[1]["status"] != "waiting_approval" {
		t.Fatalf("unexpected approval deployment: %#v", rows)
	}
	if len(worker.Queue) != 1 {
		t.Fatalf("expected one queued job, got %d", len(worker.Queue))
	}
	if err := worker.Enqueue(queuedID); err != nil {
		t.Fatal(err)
	}
	if len(worker.Queue) != 1 {
		t.Fatalf("duplicate enqueue detected: %d jobs", len(worker.Queue))
	}
}
