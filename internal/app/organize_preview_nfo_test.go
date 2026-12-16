package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"light-media/internal/catalog"
	"light-media/internal/media"
)

func TestDirectoryPreviewNFOKeepsOriginalEvidenceAndGuards(t *testing.T) {
	a, source, _ := importTestApp(t)
	root := filepath.Join(source, "Fallout")
	dir := filepath.Join(root, "Season 2")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "Fallout.S02E01.mkv")
	put := func(file, body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(root, "tvshow.nfo"), `<tvshow><title>Fallout</title><uniqueid type="tmdb">106379</uniqueid></tvshow>`)
	check := func(path string, wantID int64, wantError string) {
		t.Helper()
		inputs := &manualPreviewInputs{nfoDirectories: make(map[string]map[string]bool)}
		m, _, reason := a.readImportNFOEvidence(path, inputs.readNFO, &inputs.seriesNFO)
		if reason != wantError || wantID != 0 && (m == nil || m.ID != wantID) || wantID == 0 && m != nil {
			t.Fatalf("%s: %+v %q", path, m, reason)
		}
	}
	check(video, 106379, "")
	episode := filepath.Join(dir, "Fallout.S02E01.nfo")
	put(episode, "malformed")
	check(video, 0, "invalid_or_conflicting_nfo")
	if err := os.Remove(episode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "tvshow.nfo"), episode); err != nil {
		t.Fatal(err)
	}
	check(video, 0, "invalid_or_conflicting_nfo")
	if err := os.Remove(episode); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 130; i++ {
		put(filepath.Join(dir, fmt.Sprintf("padding-%d", i)), "")
	}
	put(episode, "malformed")
	check(video, 0, "invalid_or_conflicting_nfo")
}

func TestSceneReleaseNFOIsNotKodiIdentityEvidence(t *testing.T) {
	a, source, _ := importTestApp(t)
	dir := filepath.Join(source, "God.of.Gamblers.II.1991.BluRay.1080p.x265.10bit.2Audio.MNHD-FRDS")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "God.of.Gamblers.II.1991.BluRay.1080p.x265.10bit.2Audio.MNHD-FRDS.mkv")
	if err := os.WriteFile(video, []byte("synthetic video"), 0600); err != nil {
		t.Fatal(err)
	}
	sceneNFO := "God.of.Gamblers.II.1991\n\nRELEASE DATE....: 05/26/2017\nSOURCE .........: Blu-ray\nIMDB URL........: http://www.imdb.com/title/tt0101763/\nViDEO BiTRATE...: 5953 kbps x265\nRESOLUTiON......: 1920 x 1080\n"
	if err := os.WriteFile(strings.TrimSuffix(video, ".mkv")+".nfo", []byte(sceneNFO), 0600); err != nil {
		t.Fatal(err)
	}
	identity, _, reason := a.transferNFOEvidence(t.Context(), video)
	if identity != nil || reason != "" {
		t.Fatalf("scene release notes blocked identity: %+v %q", identity, reason)
	}
	// A malformed file that looks like an attempted XML document remains a
	// conflict, preserving the existing guard for corrupt Kodi metadata.
	if err := os.WriteFile(strings.TrimSuffix(video, ".mkv")+".nfo", []byte("<invalid document"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, reason = a.transferNFOEvidence(t.Context(), video); reason != "invalid_or_conflicting_nfo" {
		t.Fatalf("malformed XML NFO was not rejected: %q", reason)
	}
}

func TestDirectoryIdentityFallsBackToFilenameAfterSceneReleaseNFO(t *testing.T) {
	a, source, _ := importTestApp(t)
	dir := filepath.Join(source, "God.of.Gamblers.II.1991.BluRay.1080p.x265.10bit.2Audio.MNHD-FRDS")
	if err := os.MkdirAll(dir, 0750); err != nil {
		t.Fatal(err)
	}
	video := filepath.Join(dir, "God.of.Gamblers.II.1991.BluRay.1080p.x265.10bit.2Audio.MNHD-FRDS.mkv")
	if err := os.WriteFile(video, []byte("synthetic video"), 0600); err != nil {
		t.Fatal(err)
	}
	sceneNFO := "RELEASE DATE....: 05/26/2017\nSOURCE .........: Blu-ray\nIMDB URL........: http://www.imdb.com/title/tt0101763/\n"
	if err := os.WriteFile(strings.TrimSuffix(video, ".mkv")+".nfo", []byte(sceneNFO), 0600); err != nil {
		t.Fatal(err)
	}
	parsed := a.parseMediaName(filepath.Base(video))
	if parsed.Status != media.Parsed || parsed.Year != 1991 {
		t.Fatalf("fixture filename parse: %+v", parsed)
	}
	identity := catalog.Media{ID: 9101763, MediaType: "movie", Title: parsed.Title, OriginalTitle: parsed.Title, Year: parsed.Year}
	for _, title := range append([]string{parsed.Title}, parsed.AlternateTitles...) {
		importCache(t, a, "directory-identify:movie:"+title, catalog.Page{Page: 1, TotalPages: 1, TotalResults: 1, Results: []catalog.Media{identity}})
	}
	scan, err := a.manualOrganizeScan(t.Context(), video, manualOrganizeRequest{Mode: "hardlink", MediaType: "movie", TargetPath: filepath.Join(source, "target")})
	if err != nil {
		t.Fatal(err)
	}
	files := scan.(map[string]any)["files"].([]importScanFile)
	request, err := a.directoryFileIdentity(t.Context(), DirectoryRule{ID: "scene-rule", MediaType: "movie", Mode: "hardlink", RootID: "root"}, files[0])
	if err != nil || request.TMDBID != identity.ID || request.MediaType != "movie" {
		t.Fatalf("scene NFO blocked filename identity: request=%+v err=%v", request, err)
	}
}
