package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"light-media/internal/catalog"
)

// An existing invalid/wrong-type tvshow.nfo is a conflict, not an absence: the
// scan must not walk past it and adopt an unrelated ancestor show metadata.
func TestLibraryScanStopsAtInvalidShowNFO(t *testing.T) {
	a, _, target := importTestApp(t)
	identity := importFixture(t, a, "tv")
	showNFO, err := assetNFO(identity, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The library root carries a valid show NFO; the actual show directory's
	// own tvshow.nfo is malformed and must stop the ancestor search.
	importWrite(t, filepath.Join(target, "tvshow.nfo"), showNFO)
	series := filepath.Join(target, "Broken Show")
	video := filepath.Join(series, "Season 1", "Broken Show S01E01.mkv")
	importWrite(t, video, []byte("external episode video"))
	episode := catalog.Episode{ID: 7001, SeasonNumber: 1, EpisodeNumber: 1, Name: "第一集", AirDate: "2024-01-02"}
	episodeNFO, err := assetNFO(identity, &episode)
	if err != nil {
		t.Fatal(err)
	}
	importWrite(t, strings.TrimSuffix(video, ".mkv")+".nfo", episodeNFO)
	importWrite(t, filepath.Join(series, "tvshow.nfo"), []byte(`<tvshow><title>broken`))
	job := importClaim(t, a, "library_scan", "unused")
	if err = a.scanLibrary(context.Background(), job, "root"); err != nil {
		t.Fatalf("scan: %v", err)
	}
	var asset Asset
	if err = a.assetAtPath(context.Background(), video, &asset); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("invalid show NFO adopted ancestor identity: %+v, %v", asset, err)
	}
	var scan map[string]any
	if err = a.Store.Get(context.Background(), "library_scan", "root", &scan); err != nil || scan["status"] != "complete" {
		t.Fatalf("scan status %+v, %v", scan, err)
	}
	var candidate LibraryCandidate
	if err = a.Store.Get(context.Background(), "library_candidate", libraryCandidateID(Root{ID: "root", Path: target}, video, mustSnapshot(t, video)), &candidate); err != nil {
		t.Fatalf("unconfirmed candidate: %v", err)
	}
	if candidate.State != "pending" || candidate.ReasonCode != "LIBRARY_SHOW_UNCONFIRMED" {
		t.Fatalf("candidate = %+v", candidate)
	}
}

func mustSnapshot(t *testing.T, path string) importSnapshot {
	t.Helper()
	value, err := snapshotPath(path)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
