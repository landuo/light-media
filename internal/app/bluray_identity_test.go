package app

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"light-media/internal/catalog"
)

const spiderManDiscName = "Spider-Man.2.2004.2160p.EUR.UHD.BluRay.HEVC.Atmos.TrueHD.7.1-DiY@HDHome"

func TestBlurayDiscTitleDistinguishesTitleNumberFromReleaseYear(t *testing.T) {
	for _, sample := range []struct {
		name, release, discTitle, searchYear, localTitle, releaseDate string
		id                                                            int64
	}{
		{"literal-year", "Cold War 1994 BluRay 1080p AVC TrueHD5.1-OurBits", "Cold War 1994", "", "寒战1994", "2026-04-30", 900141},
		{"release-year", "The.Odyssey.2026.2160p.UHD.BluRay.HEVC.TrueHD.7.1", "The Odyssey", "2026", "奥德赛", "2026-07-17", 900142},
	} {
		for _, mode := range []string{"monitor", "manual"} {
			t.Run(sample.name+"/"+mode, func(t *testing.T) {
				a, source, library := importTestApp(t)
				ctx := t.Context()
				disc := filepath.Join(source, sample.release)
				importWrite(t, filepath.Join(disc, "BDMV", "STREAM", "00001.m2ts"), []byte("synthetic disc stream"))
				importWrite(t, filepath.Join(disc, "BDMV", "index.bdmv"), []byte("synthetic disc index"))
				importWrite(t, filepath.Join(disc, "BDMV", "META", "DL", "bdmt_eng.xml"), []byte("\ufeff"+fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<disclib xmlns="urn:BDA:bdmv;disclib" xmlns:di="urn:BDA:bdmv;discinfo">
  <di:discinfo><di:title><di:name>%s</di:name></di:title></di:discinfo>
</disclib>`, sample.discTitle)))

				detailPath := fmt.Sprintf("/3/movie/%d", sample.id)
				originalTitle := sample.discTitle
				if sample.searchYear == "" {
					originalTitle = "寒戰1994"
				}
				movie := fmt.Sprintf(`{"id":%d,"media_type":"movie","title":%q,"original_title":%q,"release_date":%q}`, sample.id, sample.localTitle, originalTitle, sample.releaseDate)
				detail := movie[:len(movie)-1] + fmt.Sprintf(`,"alternative_titles":{"titles":[{"iso_3166_1":"US","title":%q}]},"genres":[],"credits":{"cast":[],"crew":[]},"external_ids":{}}`, sample.discTitle)
				var queries []string
				originalHostMediaInstallOwnedTransport(t, a, func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/3/search/movie", "/3/search/multi", "/3/search/tv":
						query := r.URL.Query()
						title, year := query.Get("query"), query.Get("year")
						queries = append(queries, fmt.Sprintf("%s %s|%s", r.URL.Path, title, year))
						if r.URL.Path != "/3/search/tv" && title == sample.discTitle && year == sample.searchYear {
							return http.StatusOK, `{"results":[` + movie + `]}`
						}
						return http.StatusOK, `{"results":[]}`
					case detailPath:
						return http.StatusOK, detail
					case detailPath + "/images":
						return http.StatusOK, `{}`
					default:
						t.Errorf("unexpected TMDB request: %s", r.URL.Path)
						return http.StatusNotFound, `{}`
					}
				})

				var got catalog.Media
				if mode == "monitor" {
					_, err := a.saveManagedDirectory(ctx, DirectoryRule{
						Name: "Disc test", SourcePath: source, LibraryPath: library, MediaType: "movie", Mode: "hardlink",
						MonitorType: "monitor", Enabled: true, IncludeExisting: true, Scraping: importFlag(false),
					})
					if err != nil {
						t.Fatal(err)
					}
					rule := a.Settings().Directories[0]
					directoryPoll(t, a, rule)
					directoryAge(t, a, rule, disc)
					directoryPoll(t, a, rule)
					observed := directoryRecognize(t, a, rule, disc)
					if observed.State != "queued" {
						t.Fatalf("disc did not queue: %s, TMDB queries %v", observed.Reason, queries)
					}
					var plan ImportPlan
					if err := a.Store.Get(ctx, "import_plan", observed.PlanID, &plan); err != nil || len(plan.Files) != 1 || plan.Files[0].Source != disc || plan.Files[0].DirectoryDigest == "" {
						t.Fatalf("monitor lost the whole disc: %+v, %v", plan.Files, err)
					}
					got = plan.Media
				} else {
					out, err := a.manualOrganize(ctx, manualOrganizeRequest{Paths: []string{disc}, TargetPath: library, Preview: true, Interactive: true, Scraping: importFlag(false)})
					if err != nil || len(out.Items) != 1 || out.Failed != 0 || out.Items[0].Status != "ready" || out.Items[0].Source != disc {
						t.Fatalf("disc preview did not resolve: %+v, TMDB queries %v, %v", out, queries, err)
					}
					got = out.Items[0].Media
				}
				if got.ID != sample.id || got.MediaType != "movie" || got.Year != 2026 || got.Title != sample.localTitle {
					t.Fatalf("incorrect movie identity: %+v, TMDB queries %v", got, queries)
				}
			})
		}
	}
}

func TestBlurayDiscPreviewRecognizesReleaseWithoutExplicitIdentity(t *testing.T) {
	a, source, library := importTestApp(t)
	ctx := t.Context()
	movie := catalog.Media{ID: 558, MediaType: "movie", Title: "蜘蛛侠2", OriginalTitle: "Spider-Man 2", Year: 2004}
	distractor := catalog.Media{ID: 557, MediaType: "movie", Title: "蜘蛛侠", OriginalTitle: "Spider-Man", Year: 2002}
	other := catalog.Media{ID: 902, MediaType: "movie", Title: "另一部电影", OriginalTitle: "Another Film", Year: 2004}
	importCache(t, a, "directory-identify:movie:Spider Man 2", catalog.Page{Page: 1, TotalPages: 1, TotalResults: 3, Results: []catalog.Media{distractor, other, movie}})
	importCache(t, a, "media:movie:558", movie)
	installMetadataFixture(t, a, "disc-preview", []string{"/3/search/movie", "/3/movie/558", "/3/movie/558/images"}, func(r *http.Request) (*http.Response, error) {
		body := `{"id":558,"title":"蜘蛛侠2","original_title":"Spider-Man 2","release_date":"2004-06-25","genres":[],"credits":{"cast":[],"crew":[]},"external_ids":{}}`
		switch r.URL.Path {
		case "/3/search/movie":
			body = `{"results":[{"id":902,"title":"另一部电影","original_title":"Another Film","release_date":"2004-06-26"},` + body + `]}`
		case "/3/movie/558/images":
			body = `{"id":558,"backdrops":[],"posters":[],"logos":[]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})

	disc := filepath.Join(source, "电影", spiderManDiscName)
	src := filepath.Join(disc, "BDMV", "STREAM", "00001.m2ts")
	importWrite(t, src, []byte("synthetic disc member"))
	existingDir := filepath.Join(library, "蜘蛛侠2 (2004)")
	dst := filepath.Join(existingDir, "BDMV", "STREAM", "00001.m2ts")
	if err := os.MkdirAll(filepath.Dir(dst), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}

	req := manualOrganizeRequest{Paths: []string{disc}, TargetPath: library, Mode: "hardlink", Preview: true, Scraping: importFlag(false)}
	for _, provider := range []string{"", "themoviedb"} {
		if provider != "" {
			// This collection-level NFO belongs to another movie. It must
			// not override the disc identity on the source recognition path.
			importWrite(t, filepath.Join(filepath.Dir(disc), "movie.nfo"), []byte(`<movie><title>蜘蛛侠</title><uniqueid type="tmdb" default="true">557</uniqueid></movie>`))
		}
		req.MediaSource = provider
		out, err := a.manualOrganize(ctx, req)
		if err != nil || len(out.Items) != 1 || out.Submitted != 0 || out.Failed != 0 {
			t.Fatalf("provider %q: expected one disc preview without submission: %+v, %v", provider, out, err)
		}
		item := out.Items[0]
		if item.Source != disc || item.Status != "ready" || item.Media.ID != movie.ID || item.Media.MediaType != movie.MediaType || item.Media.Title != movie.Title || item.Media.Year != movie.Year || item.Target != existingDir {
			t.Fatalf("provider %q: incorrect disc identity or preview path: %+v", provider, item)
		}
	}
	var jobs int
	if err := a.Store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs").Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("preview created a job: %d, %v", jobs, err)
	}
	after, err := os.Stat(dst)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("preview modified the existing hardlink: %v", err)
	}
	original, err := os.Stat(src)
	if err != nil || !os.SameFile(original, after) {
		t.Fatalf("preview altered source membership: %v", err)
	}
	entries, err := os.ReadDir(library)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(existingDir) {
		t.Fatalf("preview created an additional destination: %v, %v", entries, err)
	}

	classifier, err := a.transferMediaClassifier(ctx)
	if err != nil {
		t.Fatal(err)
	}
	observed, accepted, err := a.automaticDiscCandidate(ctx, disc, classifier, nil)
	if err != nil || !accepted || observed == nil {
		t.Fatalf("automatic monitor did not group the disc: %t, %v", accepted, err)
	}
	request, err := a.directoryFileIdentity(ctx, DirectoryRule{MediaType: "mixed"}, *observed)
	if err != nil || request.TMDBID != movie.ID || request.MediaType != movie.MediaType {
		t.Fatalf("automatic monitor lost the disc identity: %+v, %v", request, err)
	}
	// An older installation with no provider can still check legacy cached titles.
	a.cfgMu.Lock()
	a.config.TMDB = TMDBConfig{}
	a.cfgMu.Unlock()
	a.invalidateSettings()
	ambiguous := movie
	ambiguous.ID = 9999
	importCache(t, a, "directory-identify:movie:Spider Man 2", catalog.Page{Page: 1, TotalPages: 1, TotalResults: 2, Results: []catalog.Media{movie, ambiguous}})
	request, err = a.directoryFileIdentity(ctx, DirectoryRule{MediaType: "mixed"}, *observed)
	if err == nil || request.TMDBID != 0 {
		t.Fatalf("ambiguous disc matched automatically: %+v, %v", request, err)
	}
}

func TestBlurayDiscPreviewExplainsWhenReleaseNameCannotBeMatched(t *testing.T) {
	a, source, library := importTestApp(t)
	const title = "One Piece Movie 10 Strong World"
	importCache(t, a, "directory-identify:movie:"+title, catalog.Page{Page: 1, TotalPages: 1})
	disc := filepath.Join(source, "One.Piece.Movie.10.Strong.World.2009.USA.1080p.Blu-ray.AVC.TrueHD.5.1-DiY@HDHome")
	importWrite(t, filepath.Join(disc, "BDMV", "STREAM", "00001.m2ts"), []byte("synthetic disc member"))

	out, err := a.manualOrganize(t.Context(), manualOrganizeRequest{
		Paths: []string{disc}, TargetPath: library, MediaSource: "themoviedb", Preview: true,
	})
	if err != nil || out.Failed != 1 || out.Submitted != 0 || len(out.Items) != 1 {
		t.Fatalf("unmatched disc was not rejected: %+v, %v", out, err)
	}
	item := out.Items[0]
	if item.ErrorCode != "MEDIA_NOT_FOUND" || !strings.Contains(item.Error, "查询或填写TheMovieDb编号") {
		t.Fatalf("unmatched disc did not explain how to select its identity: %+v", item)
	}
}

func TestNestedSeasonDiscPreviewUsesReleaseNameAndKeepsPhysicalDisc(t *testing.T) {
	a, source, library := importTestApp(t)
	show := catalog.Media{ID: 106379, MediaType: "tv", Title: "辐射", OriginalTitle: "Fallout", Year: 2024}
	importCache(t, a, "directory-identify:tv:Fallout", catalog.Page{Page: 1, TotalPages: 1, TotalResults: 1, Results: []catalog.Media{show}})
	importCache(t, a, "media:tv:106379", show)
	installMetadataFixture(t, a, "season-discs", []string{"/3/search/tv", "/3/tv/106379", "/3/tv/106379/images"}, func(r *http.Request) (*http.Response, error) {
		body := `{"id":106379,"name":"辐射","original_name":"Fallout","first_air_date":"2024-04-10","genres":[],"credits":{"cast":[],"crew":[]},"external_ids":{}}`
		switch r.URL.Path {
		case "/3/search/tv":
			body = `{"results":[` + body + `]}`
		case "/3/tv/106379/images":
			body = `{"id":106379,"backdrops":[],"posters":[],"logos":[]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	release := filepath.Join(source, "电视剧", "Fallout.S01.2160p.UHD.Blu-ray.HEVC.Atmos.TrueHD7.1-DiY@HDHome")
	for _, name := range []string{"Disc 1", "Disc 2", "Disc 3"} {
		importWrite(t, filepath.Join(release, name, "BDMV", "STREAM", "00001.m2ts"), []byte(name))
	}
	for _, provider := range []string{"", "themoviedb"} {
		req := manualOrganizeRequest{Paths: []string{release}, TargetPath: library, Mode: "hardlink", MediaSource: provider, Preview: true, Interactive: true}
		out, err := a.manualOrganize(t.Context(), req)
		if err != nil || len(out.Items) != 3 || out.Failed != 0 || out.Submitted != 0 {
			t.Fatalf("provider %q: %+v, %v", provider, out, err)
		}
		seen := map[string]bool{}
		for _, item := range out.Items {
			name := filepath.Base(item.Source)
			if seen[item.Target] || item.Status != "ready" || item.Media.ID != show.ID || filepath.Dir(item.Source) != release || item.Target != filepath.Join(library, "辐射 (2024)", "Season 1", name) {
				t.Fatalf("provider %q: incorrect disc projection: %+v", provider, item)
			}
			seen[item.Target] = true
		}
	}
}
