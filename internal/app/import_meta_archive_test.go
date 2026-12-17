package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"light-media/internal/catalog"
)

func TestCompletedImportMetaIsCompressedIntoTransferHistory(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	const planID = "plan-archive-proof"
	meta := importMetadata{
		RootPath: "/library",
		Methods:  map[string]string{"file-a": "hardlink"},
		Episodes: map[string]catalog.Episode{"file-a": {SeasonNumber: 1, EpisodeNumber: 2}},
		Sidecars: map[string][]importSidecar{"file-a": {{Source: "/src/sub.srt", Target: "/library/sub.srt"}}},
		OriginalTransfer: map[string]originalTransferFileContext{
			"file-a": {Meta: json.RawMessage(`{"title":"x"}`), Media: json.RawMessage(`{"overview":"large"}`), Episodes: json.RawMessage(`[{"episode":1}]`)},
		},
	}
	if err := a.Store.Put(ctx, "import_meta", planID, meta); err != nil {
		t.Fatal(err)
	}
	plan := ImportPlan{ID: planID, WorkflowID: "wf-archive", RootID: "root", Mode: "hardlink",
		Media: catalog.Media{ID: 9, MediaType: "tv", Title: "Archive Fixture"},
		Files: []PlanFile{{ID: "file-a", Source: "/src/a.mkv", Target: "/library/a.mkv", Method: "hardlink", Size: 123}},
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: plan, File: plan.Files[0], Job: Job{ID: "job-archive"}, Success: true}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.archiveImportMeta(ctx, planID, false); err != nil || !ok {
		t.Fatalf("archive = %v, %v", ok, err)
	}
	var live int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM import_meta WHERE id=?`, planID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("long-lived import_meta row remains: %d, %v", live, err)
	}
	var got importMetadata
	if err := a.Store.Get(ctx, "import_meta", planID, &got); err != nil {
		t.Fatal(err)
	}
	if got.RootPath != meta.RootPath || got.Methods["file-a"] != "hardlink" || len(got.Sidecars["file-a"]) != 1 || got.Episodes["file-a"].EpisodeNumber != 2 {
		t.Fatalf("archived metadata changed: %+v", got)
	}
	if got.OriginalTransfer["file-a"].Meta == nil || got.OriginalTransfer["file-a"].Media != nil || got.OriginalTransfer["file-a"].Episodes != nil {
		t.Fatalf("bulk media/episode context was not trimmed: %+v", got.OriginalTransfer["file-a"])
	}
	var raw string
	if err := a.Store.DB.QueryRow(`SELECT json_extract(src_fileitem,'$._import_meta') FROM transferhistory WHERE json_extract(src_fileitem,'$.plan_id')=?`, planID).Scan(&raw); err != nil || raw == "" {
		t.Fatalf("history archive missing: %q, %v", raw, err)
	}
	var recoveryTables int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='history_recovery'`).Scan(&recoveryTables); err != nil || recoveryTables != 0 {
		t.Fatalf("history recovery table returned: %d, %v", recoveryTables, err)
	}
	// A later history edit is written back to the same compressed proof and
	// does not resurrect the old metadata table row.
	got.RootPath = "/library-renamed"
	if err := a.Store.Put(ctx, "import_meta", planID, got); err != nil {
		t.Fatal(err)
	}
	var after importMetadata
	if err := a.Store.Get(ctx, "import_meta", planID, &after); err != nil || after.RootPath != "/library-renamed" {
		t.Fatalf("archive update lost: %+v, %v", after, err)
	}
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM import_meta WHERE id=?`, planID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("archive update resurrected import_meta row: %d, %v", live, err)
	}
	// The compressed extension does not replace the MP-shaped history fields.
	var title, src string
	if err := a.Store.DB.QueryRow(`SELECT title,src FROM transferhistory WHERE json_extract(src_fileitem,'$.plan_id')=?`, planID).Scan(&title, &src); err != nil || title != "Archive Fixture" || src != "/src/a.mkv" {
		t.Fatalf("history fields damaged: %q %q %v", title, src, err)
	}
	var parsed map[string]any
	var item string
	if err := a.Store.DB.QueryRow(`SELECT src_fileitem FROM transferhistory WHERE json_extract(src_fileitem,'$.plan_id')=?`, planID).Scan(&item); err != nil || json.Unmarshal([]byte(item), &parsed) != nil || parsed["path"] != "/src/a.mkv" {
		t.Fatalf("src_fileitem damaged: %q %v", item, err)
	}
}

func TestTerminalJobArchivesImportMetaAndQueuedRecoveryRemains(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	const planID = "plan-terminal-archive"
	if err := a.Store.Put(ctx, "import_meta", planID, importMetadata{RootPath: "/library"}); err != nil {
		t.Fatal(err)
	}
	plan := ImportPlan{ID: planID, WorkflowID: "wf", RootID: "root", Mode: "hardlink",
		Media: catalog.Media{ID: 10, MediaType: "movie", Title: "Terminal"},
		Files: []PlanFile{{ID: "file-b", Source: "/src/b.mkv", Target: "/library/b.mkv", Method: "hardlink"}},
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: plan, File: plan.Files[0], Job: Job{ID: "job-terminal"}, Success: true}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A queued job must keep its metadata, even after an older terminal job for
	// the same plan has written history.
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		"job-active", "wf", "import", "queued", []byte(`{"id":"`+planID+`"}`), now(), now(), now()); err != nil {
		t.Fatal(err)
	}
	if archived, err := a.archiveImportMeta(ctx, planID, true); err != nil || archived {
		t.Fatalf("queued plan archived: %v, %v", archived, err)
	}
	var live int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM import_meta WHERE id=?`, planID).Scan(&live); err != nil || live != 1 {
		t.Fatalf("queued metadata lost: %d %v", live, err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE jobs SET state='succeeded' WHERE id='job-active'`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `INSERT INTO jobs(id,workflow_id,kind,state,payload,run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		"job-terminal", "wf", "site_refresh", "running", []byte(`{}`), now(), now(), now()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.finishJob(ctx, Job{ID: "job-terminal", WorkflowID: "wf", Kind: "site_refresh", Generation: 0}, "failed", "TASK_FAILED", "fixture", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM import_meta WHERE id=?`, planID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("terminal metadata was not archived: %d %v", live, err)
	}
	var got importMetadata
	if err := a.Store.Get(ctx, "import_meta", planID, &got); err != nil || got.RootPath != "/library" {
		t.Fatalf("archived metadata unavailable after terminal job: %+v %v", got, err)
	}
}

func TestHistoryRecoveryMigratesToTrimmedInlineExtension(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	const planID = "plan-recovery-migration"
	plan := ImportPlan{ID: planID, WorkflowID: "wf", RootID: "root", Mode: "hardlink",
		Media: catalog.Media{ID: 12, MediaType: "movie", Title: "Migrating"},
		Files: []PlanFile{{ID: "file-d", Source: "/src/d.mkv", Target: "/library/d.mkv", Method: "hardlink"}},
	}
	tx, err := a.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeTransferHistoryMPTx(ctx, tx, transferHistoryMPInput{Plan: plan, File: plan.Files[0], Job: Job{ID: "job-migrating"}, Success: true}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	meta := importMetadata{RootPath: "/library", OriginalTransfer: map[string]originalTransferFileContext{
		"file-d": {Meta: json.RawMessage(`{"title":"x"}`), Media: json.RawMessage(`{"overview":"large"}`), Episodes: json.RawMessage(`[{"episode":1}]`)},
	}}
	raw, _ := json.Marshal(meta)
	encoded, err := encodeImportMetaArchive(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `CREATE TABLE history_recovery(plan_id TEXT PRIMARY KEY,payload TEXT NOT NULL,updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.ExecContext(ctx, `INSERT INTO history_recovery(plan_id,payload,updated_at) VALUES(?,?,?)`, planID, encoded, now()); err != nil {
		t.Fatal(err)
	}
	a.migrateHistoryRecovery(ctx)
	var got importMetadata
	if err = a.Store.Get(ctx, "import_meta", planID, &got); err != nil {
		t.Fatal(err)
	}
	if got.RootPath != "/library" || got.OriginalTransfer["file-d"].Meta == nil || got.OriginalTransfer["file-d"].Media != nil || got.OriginalTransfer["file-d"].Episodes != nil {
		t.Fatalf("migrated metadata wrong: %+v", got)
	}
}
