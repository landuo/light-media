package app

import (
	"context"
	"path/filepath"
	"testing"
)

// A live directory event for a rule that no longer owns a file must not reset
// an existing queued/error/imported observation to baseline merely because the
// downloader inventory (and thus allObserved) was not loaded in event mode.
func TestDirectoryEventNonOwnerPreservesExistingObservation(t *testing.T) {
	a, source, target := importTestApp(t)
	ctx := context.Background()
	video := filepath.Join(source, "Test.Movie.2024.mkv")
	importWrite(t, video, []byte("synthetic movie video"))
	movieRule := DirectoryRule{ID: "rule_movie", Name: "Movie Rule", Enabled: true, MonitorType: "monitor", SourcePath: source, RootID: "root", MediaType: "movie", Mode: "copy"}
	tvRule := DirectoryRule{ID: "rule_tv", Name: "TV Rule", Enabled: true, MonitorType: "monitor", SourcePath: source, RootID: "root", MediaType: "tv", Mode: "copy"}
	cfg := a.Settings()
	cfg.Directories = []DirectoryRule{movieRule, tvRule}
	if err := a.saveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	_ = target
	stamp, err := snapshotPath(video)
	if err != nil {
		t.Fatal(err)
	}
	key := directoryFileID(tvRule.ID, video)
	existing := DirectoryObservedFile{ID: key, DirectoryID: tvRule.ID, Path: video, State: "error", Reason: "旧错误", PlanID: "plan_keep", JobID: "job_keep", Snapshot: stamp, RuleFingerprint: directoryFingerprint(tvRule), LastSeen: now()}
	if err := a.Store.Put(ctx, "directory_file", key, existing); err != nil {
		t.Fatal(err)
	}
	if err := a.inspectDirectoryFiles(ctx, tvRule, []directoryWatchEvent{{path: video, closed: true}}); err != nil {
		t.Fatalf("event inspection: %v", err)
	}
	var got DirectoryObservedFile
	if err := a.Store.Get(ctx, "directory_file", key, &got); err != nil {
		t.Fatal(err)
	}
	if got.State != "error" || got.PlanID != "plan_keep" || got.JobID != "job_keep" || got.Reason != "旧错误" {
		t.Fatalf("non-owner event reset existing observation: %+v", got)
	}
}
