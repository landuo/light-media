package app

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"light-media/internal/catalog"
)

func TestAutomaticAndManualOrganizeUseSameMoviePilotRecognition(t *testing.T) {
	const release = "From.2026.S04E01.2160p.MAX.WEB-DL.DoVi.HDR10.H265.mkv"
	const namesake = `{"id":900042,"name":"From Beyond","original_name":"From Beyond","first_air_date":"2026-01-01","seasons":[{"season_number":4,"air_date":"2026-04-18","episode_count":1}]}`
	const show = `{"id":124364,"name":"梦魇绝镇","original_name":"From","first_air_date":"2022-02-20","original_language":"en","origin_country":["US"],"overview":"剧集简介","genres":[{"id":18,"name":"剧情"}],"seasons":[{"season_number":4,"air_date":"2026-04-19","episode_count":1}]}`
	const season = `{"id":4,"season_number":4,"name":"第四季","overview":"第四季简介","air_date":"2026-04-19","episodes":[{"id":41,"season_number":4,"episode_number":1,"name":"第一集","overview":"第一集简介","air_date":"2026-04-19"}]}`
	for _, entry := range []string{"monitor", "manual"} {
		for _, candidate := range []string{"matching-show", "near-title-only"} {
			t.Run(entry+"/"+candidate, func(t *testing.T) {
				a, source, target := importTestApp(t)
				_, err := a.saveManagedDirectory(t.Context(), DirectoryRule{
					Name: "From parity", SourcePath: source, LibraryPath: target,
					MediaType: "tv", Mode: "hardlink", MonitorType: "monitor", Enabled: true,
					IncludeExisting: true, Scraping: importFlag(false), LibraryTypeFolder: importFlag(true),
				})
				if err != nil {
					t.Fatal(err)
				}
				rule := a.Settings().Directories[0]
				path := filepath.Join(source, release)
				importWrite(t, path, []byte("isolated synthetic From episode"))

				// The legacy directory title cache does not know the right show.
				// Only the MoviePilot recognition request can resolve the release.
				legacy := catalog.Page{Page: 1, TotalPages: 1, TotalResults: 1, Results: []catalog.Media{
					{ID: 900042, MediaType: "tv", Title: "From Beyond", OriginalTitle: "From Beyond", Year: 2026},
				}}
				importCache(t, a, "directory-identify:tv:From 2026", legacy)
				importCache(t, a, "directory-identify:tv:From", legacy)
				matching := candidate == "matching-show"
				var tvQueries []string
				originalHostMediaInstallOwnedTransport(t, a, func(r *http.Request) (int, string) {
					switch r.URL.Path {
					case "/3/search/tv":
						query := r.URL.Query()
						tvQueries = append(tvQueries, query.Get("query")+"|"+query.Get("first_air_date_year"))
						results := namesake
						if matching && query.Get("query") == "From" && query.Get("first_air_date_year") == "" {
							results += "," + show
						}
						return http.StatusOK, `{"page":1,"total_pages":1,"results":[` + results + `]}`
					case "/3/tv/900042":
						return http.StatusOK, namesake
					case "/3/tv/124364":
						return http.StatusOK, show
					case "/3/tv/124364/images":
						return http.StatusOK, `{}`
					case "/3/tv/124364/season/4":
						return http.StatusOK, season
					default:
						t.Errorf("unexpected TMDB request: %s", r.URL.Path)
						return http.StatusNotFound, `{}`
					}
				})

				var planID string
				if entry == "monitor" {
					directoryPoll(t, a, rule)
					directoryAge(t, a, rule, path)
					directoryPoll(t, a, rule)
					observed := directoryRecognize(t, a, rule, path)
					if matching && observed.State != "queued" || !matching && observed.State != "error" {
						t.Fatalf("monitor recognition state = %+v, TV queries = %v", observed, tvQueries)
					}
					if !matching && !strings.Contains(observed.Reason, "手动整理") {
						t.Fatalf("monitor failure lacks manual recovery guidance: %q", observed.Reason)
					}
					planID = observed.PlanID
				} else {
					out, err := a.manualOrganize(t.Context(), manualOrganizeRequest{Paths: []string{path}})
					if err != nil || len(out.Items) != 1 || matching && out.Submitted != 1 || !matching && out.Failed != 1 {
						t.Fatalf("manual recognition = %+v, TV queries = %v, error = %v", out, tvQueries, err)
					}
					if item := out.Items[0]; !matching && (item.Media.ID != 0 || item.Target != "" || item.ErrorCode != "MEDIA_NOT_FOUND" || !strings.Contains(item.Error, "TheMovieDb编号")) {
						t.Fatalf("manual failure invented a target or omitted the identity fields: %+v", item)
					}
					planID = out.Items[0].PlanID
				}
				if len(tvQueries) == 0 || tvQueries[0] != "From|" {
					t.Fatalf("recognition did not start with MoviePilot's season-year lookup: %v", tvQueries)
				}
				if !matching {
					contents, err := os.ReadDir(target)
					if err != nil || len(contents) != 0 {
						t.Fatalf("near title wrote to the media library: %v, %v", contents, err)
					}
					if _, err := os.Stat(path); err != nil {
						t.Fatalf("near title affected the source: %v", err)
					}
					return
				}

				var plan ImportPlan
				if err := a.Store.Get(t.Context(), "import_plan", planID, &plan); err != nil || len(plan.Files) != 1 {
					t.Fatalf("read recognition plan: %+v, %v", plan, err)
				}
				file := plan.Files[0]
				wantDir := filepath.Join(target, "欧美剧", "梦魇绝镇 (2022)", "Season 4")
				if plan.Media.ID != 124364 || plan.Media.MediaType != "tv" || file.Season != 4 || !reflect.DeepEqual(file.Episodes, []int{1}) || filepath.Dir(file.Target) != wantDir {
					t.Fatalf("incorrect identity, numbering, or classification: media=%+v file=%+v", plan.Media, file)
				}
				reorgRunJob(t, a, reorgJob(t, a, "import", planID))
				sourceInfo, sourceErr := os.Stat(path)
				targetInfo, targetErr := os.Stat(file.Target)
				if sourceErr != nil || targetErr != nil || !os.SameFile(sourceInfo, targetInfo) {
					t.Fatalf("classified target must link to the unchanged source: source=%v target=%v", sourceErr, targetErr)
				}
			})
		}
	}
}
