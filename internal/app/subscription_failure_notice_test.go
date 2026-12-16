package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestSubscriptionFailureNotificationsSuppressedAndCleanup(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	message := "TMDB 暂时不可用，请稍后重试"
	first := Job{ID: "job_fail_1", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_one","revision":1}`)}
	second := Job{ID: "job_fail_2", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_one","revision":1}`)}
	a.notifyFailed(ctx, first, message)
	a.notifyFailed(ctx, second, message)
	var count int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND uid LIKE 'notice_%'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("subscription failure created task notices: %d %v", count, err)
	}
	a.notifyFailed(ctx, Job{ID: "job_fail_3", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_two","revision":1}`)}, message)
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND uid LIKE 'notice_%'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("different subscription failure created a task notice: %d %v", count, err)
	}
	manual := Job{ID: "job_manual_fail", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_one","revision":1,"_ui_manual_search":true}`)}
	a.notifyFailed(ctx, manual, message)
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND uid LIKE 'notice_%'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("manual subscription failure did not create a task notice: %d %v", count, err)
	}
	if err := a.Store.Put(ctx, "notification", "legacy-failed-sub", Notification{ID: "legacy-failed-sub", Title: "检查订阅失败", Message: message}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Put(ctx, "notification", "unrelated-notice", Notification{ID: "unrelated-notice", Title: "其他通知", Message: "保留"}); err != nil {
		t.Fatal(err)
	}
	if err := cleanupFailedSubscriptionNotifications(ctx, a.Store.DB); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND json_extract(payload,'$.title')='检查订阅失败'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stale failed subscription notices remain: %d %v", count, err)
	}
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE uid='unrelated-notice'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unrelated notice removed: %d %v", count, err)
	}
}

func TestFailedSubscriptionCheckMovesDueTimeForward(t *testing.T) {
	a := subscriptionTestApp(t)
	ctx := context.Background()
	s, err := a.saveSubscription(ctx, "", subscriptionRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	s.NextCheck = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if err := a.Store.Put(ctx, "subscription", s.ID, s); err != nil {
		t.Fatal(err)
	}
	a.rescheduleFailedSubscriptionCheck(ctx, s)
	var after Subscription
	if err := a.Store.Get(ctx, "subscription", s.ID, &after); err != nil {
		t.Fatal(err)
	}
	next, err := time.Parse(time.RFC3339Nano, after.NextCheck)
	if err != nil || !next.After(time.Now()) || after.LastReason != "检查失败，稍后重试" {
		t.Fatalf("failed check stayed due: %+v %v", after, err)
	}
}

func TestPausedManualCheckGrantsPausedSearch(t *testing.T) {
	a := subscriptionTestApp(t)
	ctx := context.Background()
	request := subscriptionRequest(t)
	request.State = "paused"
	s, err := a.saveSubscription(ctx, "", request)
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.enqueueSubscriptionCheck(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	job, ok := out.(Job)
	if !ok || job.Kind != "subscription" {
		t.Fatalf("unexpected check job %#v", out)
	}
	var payload originalChatPausedSearchPayload
	if json.Unmarshal(job.Payload, &payload) != nil || !payload.Paused || !payload.UIManual {
		t.Fatalf("manual paused payload = %s", job.Payload)
	}
	granted, err := a.originalChatPausedSearchFromJob(ctx, job, s.ID, s.Revision)
	if err != nil || !a.subscriptionSearchState(granted, s) {
		t.Fatalf("paused manual check did not grant search: %v", err)
	}
	if a.subscriptionSearchState(ctx, s) {
		t.Fatal("ordinary paused context gained search grant")
	}
}

func TestOrdinarySearchAttemptPromotesNewSourceState(t *testing.T) {
	a := subscriptionTestApp(t)
	ctx := context.Background()
	s, err := a.saveSubscription(ctx, "", subscriptionRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.SourceState != "N" {
		t.Fatalf("new subscription source state = %q", s.SourceState)
	}
	if err := a.markSubscriptionSearchAttempt(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.Get(ctx, "subscription", s.ID, &s); err != nil {
		t.Fatal(err)
	}
	if s.SourceState != "R" {
		t.Fatalf("searched source state = %q", s.SourceState)
	}
}

func TestCancelledSubscriptionsDoNotBlockNewAdds(t *testing.T) {
	a := subscriptionTestApp(t)
	ctx := context.Background()
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("cancelled-%03d", i)
		if err := a.Store.Put(ctx, "subscription", id, Subscription{ID: id, State: "cancelled"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.saveSubscription(ctx, "", subscriptionRequest(t)); err != nil {
		t.Fatalf("cancelled rows blocked a new subscription: %v", err)
	}
}
