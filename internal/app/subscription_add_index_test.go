package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"light-media/internal/catalog"
)

// The acknowledged browser save runs subscription_add inline first, then moves
// the same row back to queued for the background continuation. With a trusted
// dispatch index, the inline running update and the queued handoff must not
// leave the worker looking at an empty or stale index.
func TestBrowserSubscriptionQueuedContinuationSurvivesTrustedIndex(t *testing.T) {
	a := subscriptionTestApp(t)
	ctx := context.Background()
	cookie := setupTestAdmin(t, a)
	media := catalog.Media{ID: 1300968, MediaType: "movie", Title: "饥饿游戏：收获日出", Year: 2026}
	in := SubscriptionRequest{Media: media}
	fixture := installNoticeSourceFixtures(t, a, media, 0, 5)
	subscriptionStatsInstallSettings(t, a, "http://127.0.0.1:1", false)
	if err := a.loadJobIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if !a.jobIndexTrusted() {
		t.Fatal("test setup did not trust the index")
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := proxyRequest(t, a.Handler(), http.MethodPost, "/api/subscriptions", string(raw), "", cookie, map[string]string{"Prefer": "respond-async"})
	if out.Code != 200 || out.Header().Get("Preference-Applied") != "respond-async" {
		t.Fatalf("acknowledged save: HTTP %d %s", out.Code, out.Body)
	}
	job, receipt := uiSourceOnlyAdd(t, a)
	if job.State != "queued" || receipt.Stage != "saved" {
		t.Fatalf("continuation = %s/%s, want queued/saved", job.State, receipt.Stage)
	}
	// A poller tick or worker can observe the inline running row and drop the
	// stale queued entry from the index. The acknowledged handoff must still
	// reach the background worker from the trusted index.
	a.indexRemove(job.ID)
	claimed, err := a.claimJob(ctx, localJobs)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("continuation claim after index entry loss = %q, %v; want %q", claimed.ID, err, job.ID)
	}
	a.runClaimedJob(ctx, claimed)
	job, receipt = uiSourceOnlyAdd(t, a)
	if job.State != "succeeded" || receipt.Stage != "complete" || fixture.Sends.Load() != 1 {
		t.Fatalf("continuation did not complete: %s/%s sends=%d", job.State, receipt.Stage, fixture.Sends.Load())
	}
}
