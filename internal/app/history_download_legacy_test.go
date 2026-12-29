package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"light-media/internal/download"
)

// Production E16/E17: the transfer-history plan still links to the persisted
// download intent, but that intent predates the download.accepted event and
// its sealed download_accepted receipt.
const legacyHistoryHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func legacyHistoryRemovalFixture(t *testing.T, hash string) (*App, transferHistoryItem, Intent) {
	t.Helper()
	a, item := historyRemovalFixture(t)
	ctx := context.Background()
	var plan ImportPlan
	if err := a.Store.Get(ctx, "import_plan", item.PlanID, &plan); err != nil {
		t.Fatal(err)
	}
	in := Intent{ID: "dl_legacy_" + item.executionFileID(), WorkflowID: plan.WorkflowID, Media: plan.Media, RootID: plan.RootID, Hash: hash, State: "imported", Purpose: "core_download", ImportPlanID: plan.ID, CreatedAt: now(), UpdatedAt: now()}
	if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
		t.Fatal(err)
	}
	plan.IntentID = in.ID
	if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	acceptedID := domainEventID("download.accepted", in.ID)
	var events, sealed int
	if err := a.Store.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM domain_events WHERE event_id=?), (SELECT COUNT(*) FROM download_accepted WHERE id=?)`, acceptedID, acceptedID).Scan(&events, &sealed); err != nil {
		t.Fatal(err)
	}
	if events != 0 || sealed != 0 {
		t.Fatal("legacy fixture unexpectedly has accepted evidence")
	}
	return a, item, in
}

func historyDownloadFileFactKey(t *testing.T, a *App) string {
	t.Helper()
	var key string
	if err := a.Store.DB.QueryRow(`SELECT file_event_id FROM plugin_download_file_events WHERE file_event_id LIKE 'hfe_%'`).Scan(&key); err != nil {
		t.Fatal("downloadfile.deleted fact not persisted", err)
	}
	return key
}

func assertHistoryDownloadFileDeletedEvent(t *testing.T, a *App, key string) {
	t.Helper()
	var raw []byte
	if err := a.Store.DB.QueryRow(`SELECT payload FROM domain_events WHERE event_id=?`, domainEventID("downloadfile.deleted", key)).Scan(&raw); err != nil {
		t.Fatal("downloadfile.deleted event not persisted", err)
	}
	var event DomainEvent
	if json.Unmarshal(raw, &event) != nil || event.Type != "downloadfile.deleted" || event.FileEventID != key {
		t.Fatalf("invalid downloadfile.deleted event: %s", raw)
	}
}

func historyDownloadDeletedJobCount(t *testing.T, a *App, key string) int {
	t.Helper()
	var count int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind='download_file_deleted' AND json_extract(payload,'$.id')=?`, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertNoHistoryDownloadDeleteEvidence(t *testing.T, a *App) {
	t.Helper()
	var facts, events, jobs int
	if err := a.Store.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM plugin_download_file_events WHERE file_event_id LIKE 'hfe_%'),(SELECT COUNT(*) FROM domain_events WHERE json_extract(payload,'$.event_type')='downloadfile.deleted'),(SELECT COUNT(*) FROM jobs WHERE kind='download_file_deleted')`).Scan(&facts, &events, &jobs); err != nil {
		t.Fatal(err)
	}
	if facts != 0 || events != 0 || jobs != 0 {
		t.Fatalf("unexpected source-deletion evidence: facts=%d events=%d jobs=%d", facts, events, jobs)
	}
}

// Source already gone is the production state after the old code deleted the
// file and then failed publication. Both the fresh and resumed paths must now
// commit the legacy source fact and finish the history deletion.
func TestHistoryDownloadFileDeletedLegacyIntentWithoutAcceptedFact(t *testing.T) {
	for _, resume := range []bool{false, true} {
		name := "fresh"
		if resume {
			name = "source-already-gone"
		}
		t.Run(name, func(t *testing.T) {
			a, item, in := legacyHistoryRemovalFixture(t, legacyHistoryHash)
			ctx := context.Background()
			if resume {
				if err := a.removeHistorySource(ctx, item); err != nil {
					t.Fatal(err)
				}
			}
			coreDeleteHistoryHTTP(t, a, item)
			if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
				t.Fatalf("source not removed: %v", err)
			}
			if _, err := os.Stat(item.Target); err != nil {
				t.Fatalf("library hardlink lost: %v", err)
			}
			if _, err := a.transferHistoryItem(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("history row remained: %v", err)
			}
			key := historyDownloadFileFactKey(t, a)
			fact, err := a.pluginStore.historyDownloadFileFact(ctx, a.Store.DB, key)
			if err != nil {
				t.Fatal(err)
			}
			if fact.Identity.Hash != in.Hash || fact.Identity.AcceptedID != "" || fact.Identity.AcceptedDigest != "" {
				t.Fatalf("legacy fallback identity: %+v", fact.Identity)
			}
			assertHistoryDownloadFileDeletedEvent(t, a, key)
			if count := historyDownloadDeletedJobCount(t, a, key); count != 1 {
				t.Fatalf("legacy hash did not enqueue source cleanup: %d", count)
			}
		})
	}
}

func TestHistoryDownloadFileDeletedLegacyMissingHashPublishesEmpty(t *testing.T) {
	for _, kind := range []string{"missing-intent", "empty-hash"} {
		t.Run(kind, func(t *testing.T) {
			a, item := historyRemovalFixture(t)
			ctx := context.Background()
			var plan ImportPlan
			if err := a.Store.Get(ctx, "import_plan", item.PlanID, &plan); err != nil {
				t.Fatal(err)
			}
			if kind == "missing-intent" {
				plan.IntentID = "dl_missing_legacy_intent"
			} else {
				in := Intent{ID: "dl_empty_hash_intent", WorkflowID: plan.WorkflowID, Media: plan.Media, RootID: plan.RootID, State: "imported", Purpose: "core_download", ImportPlanID: plan.ID, CreatedAt: now(), UpdatedAt: now()}
				if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
					t.Fatal(err)
				}
				plan.IntentID = in.ID
				acceptedID := domainEventID("download.accepted", in.ID)
				var events int
				if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM domain_events WHERE event_id=?`, acceptedID).Scan(&events); err != nil || events != 0 {
					t.Fatal("empty-hash fixture unexpectedly has accepted evidence", events, err)
				}
			}
			if err := a.Store.Put(ctx, "import_plan", plan.ID, plan); err != nil {
				t.Fatal(err)
			}
			coreDeleteHistoryHTTP(t, a, item)
			if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
				t.Fatalf("source not removed: %v", err)
			}
			if _, err := a.transferHistoryItem(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("history row remained: %v", err)
			}
			key := historyDownloadFileFactKey(t, a)
			fact, err := a.pluginStore.historyDownloadFileFact(ctx, a.Store.DB, key)
			if err != nil {
				t.Fatal(err)
			}
			if fact.Identity.Hash != "" || fact.Identity.AcceptedID != "" || fact.Identity.AcceptedDigest != "" {
				t.Fatalf("no persisted hash must stay empty: %+v", fact.Identity)
			}
			assertHistoryDownloadFileDeletedEvent(t, a, key)
			if count := historyDownloadDeletedJobCount(t, a, key); count != 0 {
				t.Fatalf("empty hash must not enqueue downloader cleanup: %d", count)
			}
		})
	}
}

// A source file deletion is decided by the recorded file and history row, not
// by download evidence. Invalid accepted facts only suppress the follow-up
// download-file event; they must not keep the source or the record.
func TestHistoryDownloadFileDeletedAcceptedFactStillStrict(t *testing.T) {
	fixture := func(t *testing.T) (*App, transferHistoryItem) {
		a, item := historyRemovalFixture(t)
		d := DownloaderConfig{Config: download.Config{ID: "owned", Kind: "qb", BaseURL: "http://127.0.0.1:1"}}
		coreHistoryAccepted(t, a, item, d)
		return a, item
	}
	t.Run("intent-hash-mismatch", func(t *testing.T) {
		a, item := fixture(t)
		ctx := context.Background()
		var in Intent
		if err := a.Store.Get(ctx, "intent", "core-owned-accepted", &in); err != nil {
			t.Fatal(err)
		}
		in.Hash = legacyHistoryHash
		if err := a.Store.Put(ctx, "intent", in.ID, in); err != nil {
			t.Fatal(err)
		}
		if _, err := a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()}); err != nil {
			t.Fatalf("history deletion depended on download evidence: %v", err)
		}
		assertNoHistoryDownloadDeleteEvidence(t, a)
		if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
			t.Fatalf("recorded source was not removed: %v", err)
		}
		if _, err := a.transferHistoryItem(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("history row remained: %v", err)
		}
	})
	for _, half := range []string{"event", "sealed-receipt"} {
		t.Run("missing-"+half, func(t *testing.T) {
			a, item := fixture(t)
			ctx := context.Background()
			id := domainEventID("download.accepted", "core-owned-accepted")
			query := `DELETE FROM domain_events WHERE event_id=?`
			if half == "sealed-receipt" {
				query = `DELETE FROM download_accepted WHERE id=?`
			}
			if _, err := a.Store.DB.Exec(query, id); err != nil {
				t.Fatal(err)
			}
			if _, err := a.deleteTransferHistory(ctx, item, historyDeleteRequest{Confirm: true, DeleteSource: true, FileID: item.executionFileID()}); err != nil {
				t.Fatalf("history deletion depended on partial accepted evidence: %v", err)
			}
			assertNoHistoryDownloadDeleteEvidence(t, a)
			if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
				t.Fatalf("recorded source was not removed: %v", err)
			}
		})
	}
}

func TestHistoryDownloadFileDeletedLegacyFactDownstreamJob(t *testing.T) {
	setup := func(t *testing.T, legacyHash string, present bool) (*App, transferHistoryItem, *coreDeleteDaemon) {
		t.Helper()
		a, item, _ := legacyHistoryRemovalFixture(t, legacyHash)
		ctx := context.Background()
		daemon := &coreDeleteDaemon{kind: "qb", name: filepath.Base(item.Source), path: filepath.Dir(item.Source), mode: "success", tag: "light-media", present: present}
		server := httptest.NewServer(daemon.handle(t))
		t.Cleanup(server.Close)
		d := DownloaderConfig{Config: download.Config{ID: "owned", Kind: "qb", BaseURL: server.URL}, Name: "自有合成下载器"}
		a.config.Downloaders = []DownloaderConfig{d}
		a.config.DefaultDownloader = d.ID
		a.invalidateSettings()
		if err := a.saveSettings(ctx, a.Settings()); err != nil {
			t.Fatal(err)
		}
		coreDeleteHistoryHTTP(t, a, item)
		return a, item, daemon
	}
	t.Run("no-matching-task", func(t *testing.T) {
		a, _, daemon := setup(t, coreFileHash, false)
		job := coreDeleteJob(t, a)
		if err := a.safeRun(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		record := coreDeleteRecord(t, a, job)
		if record.State != "no_match" || record.EventID != "" {
			t.Fatalf("legacy no-match record: %+v", record)
		}
		daemon.mu.Lock()
		deletes := daemon.deletes
		daemon.mu.Unlock()
		if deletes != 0 {
			t.Fatalf("no matching task still deleted: %d", deletes)
		}
	})
	t.Run("matching-owned-task", func(t *testing.T) {
		a, item, daemon := setup(t, coreFileHash, true)
		job := coreDeleteJob(t, a)
		if err := a.safeRun(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		record := coreDeleteRecord(t, a, job)
		if record.State != "confirmed" || record.EventID == "" {
			t.Fatalf("legacy cleanup record: %+v", record)
		}
		if _, err := os.Stat(item.Source); !os.IsNotExist(err) {
			t.Fatalf("source still present: %v", err)
		}
		daemon.mu.Lock()
		deletes := daemon.deletes
		daemon.mu.Unlock()
		if deletes != 1 {
			t.Fatalf("legacy hash did not remove its owned task: %d", deletes)
		}
	})
	t.Run("different-torrent-not-deleted", func(t *testing.T) {
		// The daemon returns a tagged row for coreFileHash even though the
		// legacy fact carries another hash. The job must not act on it.
		a, _, daemon := setup(t, legacyHistoryHash, true)
		job := coreDeleteJob(t, a)
		if err := a.safeRun(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		record := coreDeleteRecord(t, a, job)
		if record.State != "no_match" || record.EventID != "" || len(record.Torrents) != 0 {
			t.Fatalf("legacy fact matched an unrelated torrent: %+v", record)
		}
		daemon.mu.Lock()
		deletes := daemon.deletes
		daemon.mu.Unlock()
		if deletes != 0 {
			t.Fatalf("unrelated torrent was deleted: %d", deletes)
		}
	})
}
