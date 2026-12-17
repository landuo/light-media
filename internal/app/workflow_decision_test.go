package app

import (
	"testing"

	"light-media/internal/catalog"
)

// MoviePilot logs candidate filter decisions but does not persist a per-workflow
// candidate document. The old local decision_log table was removed for that
// reason; keep the compact summary line only.
func TestDecisionCandidatesAreNotPersisted(t *testing.T) {
	a := newTestApp(t)
	out := SearchOutput{WorkflowID: "wf-no-decision"}
	a.logSearchDecision(out, catalog.Media{ID: 77, MediaType: "movie", Title: "Movie"})
	var tables int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='decision_log'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("legacy decision_log table still present: %d, %v", tables, err)
	}
}

func TestLegacyDecisionTableIsDroppedOnReopen(t *testing.T) {
	dir := t.TempDir()
	a, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.Exec(`CREATE TABLE decision_log(id TEXT PRIMARY KEY,payload TEXT NOT NULL,updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Store.DB.Exec(`DELETE FROM runtime_maintenance WHERE key='drop_decision_log_v1'`); err != nil {
		t.Fatal(err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := New(Options{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var tables int
	if err := b.Store.DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='decision_log'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("legacy decision_log table was not dropped: %d, %v", tables, err)
	}
}
