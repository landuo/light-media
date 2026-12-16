package app

import (
	"context"
	"testing"
	"time"
)

func TestSubscriptionFailureNotificationsDedupeAndCleanup(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	message := "TMDB 暂时不可用，请稍后重试"
	first := Job{ID: "job_fail_1", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_one","revision":1}`)}
	second := Job{ID: "job_fail_2", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_one","revision":1}`)}
	a.notifyFailed(ctx, first, message)
	a.notifyFailed(ctx, second, message)
	var count int
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND uid LIKE 'notice_subscription_%'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("repeated subscription failure created %d notices: %v", count, err)
	}
	a.notifyFailed(ctx, Job{ID: "job_fail_3", Kind: "subscription", Payload: []byte(`{"id":"sub_notice_two","revision":1}`)}, message)
	if err := a.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE record_kind='notification' AND uid LIKE 'notice_subscription_%'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("different subscription failures collapsed: %d %v", count, err)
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
