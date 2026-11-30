package download

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestQBitTorrentAddWebAPIJSONRequiresVerifiedHash(t *testing.T) {
	torrent, hash := testTorrent()
	otherHash := strings.Repeat("e", 40)
	ack := func(id string) string {
		return fmt.Sprintf(`{"added_torrent_ids":[%q],"failure_count":0,"pending_count":0,"success_count":1}`, id)
	}
	const pending = `{"added_torrent_ids":[],"failure_count":0,"pending_count":1,"success_count":0}`
	for _, tc := range []struct {
		name, body, observedHash string
		status, observeAfter     int
		wantSuccess, rejected    bool
	}{
		{name: "json-success", status: http.StatusOK, body: ack(hash), observedHash: hash, observeAfter: 1, wantSuccess: true},
		{name: "json-success-unobserved", status: http.StatusOK, body: ack(hash)},
		{name: "wrong-acknowledged-hash", status: http.StatusOK, body: ack(otherHash), observedHash: hash, observeAfter: 1},
		{name: "malformed-json", status: http.StatusOK, body: ack(hash) + `{}`, observedHash: hash, observeAfter: 1},
		{name: "incomplete-counts", status: http.StatusOK, body: fmt.Sprintf(`{"success_count":1,"added_torrent_ids":[%q]}`, hash), observedHash: hash, observeAfter: 1},
		{name: "pending-settles", status: http.StatusAccepted, body: pending, observedHash: hash, observeAfter: 2, wantSuccess: true},
		{name: "pending-wrong-task", status: http.StatusAccepted, body: pending, observedHash: otherHash, observeAfter: 1},
		{name: "pending-remains-unobserved", status: http.StatusAccepted, body: pending},
		{name: "legacy-rejection", status: http.StatusOK, body: "Fails.", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var adds, postAddLookups atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v2/torrents/info":
					if actualHash := r.URL.Query().Get("hashes"); r.Method != http.MethodGet || actualHash != hash {
						t.Errorf("Add lookup used %s and hash %q, expected GET and %q", r.Method, actualHash, hash)
					}
					if adds.Load() > 0 {
						lookup := postAddLookups.Add(1)
						if tc.observeAfter > 0 && int(lookup) >= tc.observeAfter {
							reply(w, []any{qbRow(tc.observedHash)})
							return
						}
					}
					reply(w, []any{})
				case "/api/v2/torrents/add":
					if r.Method != http.MethodPost {
						t.Errorf("Add used %s, expected POST", r.Method)
					}
					adds.Add(1)
					if strings.HasPrefix(tc.body, "{") {
						w.Header().Set("Content-Type", "application/json")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := New(Config{ID: "owned", Kind: "qb", BaseURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			in := AddRequest{Torrent: torrent, SavePath: "/downloads"}
			if tc.status == http.StatusAccepted {
				in.Torrent, in.Magnet = nil, "magnet:?xt=urn:btih:"+hash
			}
			result, err := client.Add(t.Context(), in)
			if adds.Load() != 1 {
				t.Fatalf("Add sent %d mutations, expected one", adds.Load())
			}
			if tc.wantSuccess {
				if err != nil || result.Hash != hash || result.Duplicate || int(postAddLookups.Load()) < tc.observeAfter {
					t.Fatalf("Add failed to confirm its observed task: result=%+v follow-up reads=%d err=%v", result, postAddLookups.Load(), err)
				}
				return
			}
			if err == nil || MutationNotStarted(err) || MutationRejected(err) != tc.rejected {
				t.Fatalf("Add returned incorrect mutation proof: result=%+v err=%v", result, err)
			}
			if (tc.status == http.StatusAccepted || tc.name == "json-success-unobserved") && postAddLookups.Load() == 0 {
				t.Fatalf("Add never checked the task after a valid receipt: %v", err)
			}
		})
	}
}

func TestQBitTorrentEpisodeActionsAcceptNoContent(t *testing.T) {
	var fileSelections, starts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); r.Method != http.MethodPost || err != nil {
			t.Errorf("expected POST form, got %s: %v", r.Method, err)
		}
		switch r.URL.Path {
		case "/api/v2/torrents/filePrio":
			fileSelections.Add(1)
			if r.Form.Get("hash") != nativeHash || r.Form.Get("id") != "7" || r.Form.Get("priority") != "0" {
				t.Errorf("unexpected file selection: %v", r.Form)
			}
		case "/api/v2/torrents/start":
			starts.Add(1)
			if r.Form.Get("hashes") != nativeHash {
				t.Errorf("unexpected start selector: %v", r.Form)
			}
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client, err := New(Config{ID: "owned", Kind: "qb", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := client.SourceEpisodeFileSelection(t.Context(), nativeHash, []json.Number{"7"}, false); err != nil || !ok || fileSelections.Load() != 1 {
		t.Fatalf("file selection did not acknowledge the no-content response: ok=%v count=%d err=%v", ok, fileSelections.Load(), err)
	}
	if ok, err := client.SourceStartEpisodeDownload(t.Context(), nativeHash, false); err != nil || !ok || starts.Load() != 1 {
		t.Fatalf("start did not acknowledge the no-content response: ok=%v count=%d err=%v", ok, starts.Load(), err)
	}
}
