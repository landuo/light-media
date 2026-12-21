package app

import (
	"context"
	"path/filepath"
	"testing"
)

// A scene release-notes NFO beside the video is not identity evidence; the
// library scan must use the same movie.nfo fallback that import preview uses.
func TestLibraryScanFallsBackToMovieNFOAfterReleaseNotes(t *testing.T) {
	a, _, target := importTestApp(t)
	identity := importFixture(t, a, "movie")
	video := filepath.Join(target, "Release.Movie.2024.mkv")
	importWrite(t, video, []byte("synthetic movie video"))
	importWrite(t, filepath.Join(target, "Release.Movie.2024.nfo"), []byte("Video Bitrate: 5000 kbps\nResolution: 1080p\nSource: WEB-DL\n"))
	nfo, err := assetNFO(identity, nil)
	if err != nil {
		t.Fatal(err)
	}
	importWrite(t, filepath.Join(target, "movie.nfo"), nfo)
	job := importClaim(t, a, "library_scan", "root")
	if err = a.scanLibrary(context.Background(), job, "root"); err != nil {
		t.Fatalf("library scan: %v", err)
	}
	var asset Asset
	if err = a.assetAtPath(context.Background(), video, &asset); err != nil {
		t.Fatalf("release-notes NFO blocked movie.nfo fallback: %v", err)
	}
	if asset.Media.ID != identity.ID || asset.Media.MediaType != "movie" || asset.State != "external" {
		t.Fatalf("asset identity = %+v", asset)
	}
}
