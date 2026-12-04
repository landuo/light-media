package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"light-media/internal/catalog"
	"light-media/internal/metainfo"
)

func TestOnePieceSubscriptionValidatesFourDigitListingAndTorrentFiles(t *testing.T) {
	const title = "One.Piece.S23E1160-E1180.1080p.WEB-DL.H264"
	const mediaResponse = `{"id":37854,"name":"海贼王","original_name":"ワンピース","first_air_date":"1999-10-20","original_language":"ja","origin_country":["JP"],"overview":"航海冒险","number_of_seasons":23,"number_of_episodes":1180,"seasons":[{"season_number":23,"air_date":"2026-04-05","episode_count":21}],"genres":[{"id":16,"name":"动画"}],"credits":{"cast":[],"crew":[]},"external_ids":{}}`
	for _, mismatch := range []bool{false, true} {
		name := "matching-material"
		if mismatch {
			name = "missing-first-episode"
		}
		t.Run(name, func(t *testing.T) {
			a, source, _ := importTestApp(t)
			ctx := t.Context()
			m := catalog.Media{ID: 37854, MediaType: "tv", Title: "海贼王", OriginalTitle: "ワンピース", Aliases: []string{"One Piece"}, Year: 1999}
			importCache(t, a, "media:tv:37854", m)
			installMetadataFixture(t, a, "synthetic-one-piece", []string{"/3/tv/37854"}, func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(mediaResponse))}, nil
			})
			season := catalog.Season{ID: 23001, SeriesID: m.ID, SeasonNumber: 23, AirDate: "2026-04-05"}
			wantEpisodes := []int{}
			files := []any{}
			for episode := 1160; episode <= 1180; episode++ {
				season.Episodes = append(season.Episodes, catalog.Episode{ID: int64(episode), SeasonNumber: 23, EpisodeNumber: episode, AirDate: "2026-08-30"})
				wantEpisodes = append(wantEpisodes, episode)
				if mismatch && episode == 1160 {
					continue
				}
				filename := fmt.Sprintf("One.Piece.S23E%d.1080p.WEB-DL.mkv", episode)
				files = append(files, map[string]any{"length": 1024, "path": []any{filename}})
			}
			importCache(t, a, "season:37854:23", season)
			torrent := workflowBencode(map[string]any{"info": map[string]any{"name": "One Piece S23", "piece length": 32768, "pieces": bytes.Repeat([]byte{'p'}, 20), "files": files}})
			material, err := metainfo.ParseMaterial(torrent)
			if err != nil {
				t.Fatal(err)
			}
			var searches, materialRequests, adds atomic.Int32
			tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/torrents.php":
					searches.Add(1)
					io.WriteString(w, workflowHTML(title, "", false))
				case "/download.php":
					materialRequests.Add(1)
					w.Write(torrent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer tracker.Close()
			qb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/torrents/info":
					rows := []any{}
					if adds.Load() > 0 {
						task := workflowTask(material.Hash, 0)
						task["save_path"], task["total_size"] = source, material.TotalBytes
						rows = append(rows, task)
					}
					workflowJSON(w, rows)
				case "/api/v2/torrents/add":
					if err := r.ParseMultipartForm(4 << 20); err != nil || r.FormValue("savepath") != source {
						t.Errorf("submission lost its validated destination: %v", err)
					}
					file, _, err := r.FormFile("torrents")
					if err != nil {
						t.Errorf("submission lacked verified torrent: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					defer file.Close()
					body, err := io.ReadAll(file)
					if err != nil || !bytes.Equal(body, torrent) {
						t.Errorf("submission changed the verified torrent: %v", err)
					}
					adds.Add(1)
					io.WriteString(w, "Ok.")
				default:
					http.NotFound(w, r)
				}
			}))
			defer qb.Close()
			workflowConfigure(t, a, tracker.URL, qb.URL)
			a.config.Downloaders[0].SharedPaths = true
			sub, err := a.saveSubscription(ctx, "", SubscriptionRequest{
				MediaType: "tv", TMDBID: m.ID, Season: 23, StartEpisode: 1160, TotalEpisodes: 1180,
				TargetScope: "season", Keyword: "One Piece", DownloaderID: "fixture-qb",
				DownloadPath: source, RootID: "root", State: "active", Schedule: Schedule{Mode: "fixed", IntervalMinutes: 30},
			})
			if err != nil {
				t.Fatal(err)
			}
			next, err := time.Parse(time.RFC3339Nano, sub.NextCheck)
			if err != nil {
				t.Fatal(err)
			}
			a.scheduleSubscriptions(ctx, next)
			reorgRunJob(t, a, reorgJob(t, a, "subscription", sub.ID))
			rows, err := a.downloadIntentRecords(ctx, 10, 0)
			if err != nil || searches.Load() == 0 || materialRequests.Load() == 0 {
				t.Fatalf("the scheduled search never validated the four-digit candidate and its torrent: searches=%d materials=%d intents=%d err=%v", searches.Load(), materialRequests.Load(), len(rows), err)
			}
			if mismatch {
				if len(rows) != 0 || adds.Load() != 0 {
					t.Fatalf("torrent missing a listed episode was admitted: intents=%d adds=%d", len(rows), adds.Load())
				}
				return
			}
			var intent Intent
			if len(rows) != 1 || json.Unmarshal(rows[0], &intent) != nil || intent.Media.ID != m.ID || intent.Season != 23 || !slices.Equal(intent.Episodes, wantEpisodes) || !intent.Auto {
				t.Fatalf("subscription did not freeze Season 23 episodes 1160–1180: intents=%d season=%d episodes=%v", len(rows), intent.Season, intent.Episodes)
			}
			previewSearches := searches.Load()
			reorgRunJob(t, a, reorgJob(t, a, "download", intent.ID))
			if err = a.Store.Get(ctx, "intent", intent.ID, &intent); err != nil || intent.State != "accepted" || adds.Load() != 1 || searches.Load() <= previewSearches {
				t.Fatalf("listing recheck and downloader acceptance were expected: state=%q adds=%d searches=%d err=%v", intent.State, adds.Load(), searches.Load(), err)
			}
		})
	}
}
