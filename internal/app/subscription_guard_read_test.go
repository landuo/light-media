package app

import (
	"context"
	"fmt"
	"testing"

	"light-media/internal/catalog"
)

func largeGuardSubscription() Subscription {
	episodes := make([]int, 0, 1200)
	allowEarly := make([]int, 0, 1200)
	dates := make(map[int]string, 1200)
	for ep := 1; ep <= 1200; ep++ {
		episodes = append(episodes, ep)
		if ep%3 == 0 {
			allowEarly = append(allowEarly, ep)
		}
		dates[ep] = fmt.Sprintf("2026-%02d-%02d", ep%12+1, ep%28+1)
	}
	return Subscription{
		ID: "sub_guard_large", State: "active", Revision: 9,
		Episodes: episodes, AllowEarly: allowEarly, EpisodeDates: dates,
		SiteIDs: []string{"site-1", "site-2", "site-3", "site-4"},
		Media:   catalog.Media{ID: 1001, MediaType: "tv", Title: "测试剧集"},
	}
}

func TestGuardSubscriptionStateChecksRevisionAndStateWithoutFullRecord(t *testing.T) {
	a := newTestApp(t)
	ctx := t.Context()
	sub := largeGuardSubscription()
	if err := a.Store.Put(ctx, "subscription", sub.ID, sub); err != nil {
		t.Fatal(err)
	}
	if err := a.guardSubscriptionState(ctx, sub.ID, sub.Revision, ""); err != nil {
		t.Fatalf("active subscription at its revision was rejected: %v", err)
	}
	if err := a.guardSubscriptionState(ctx, sub.ID, sub.Revision-1, ""); err == nil {
		t.Fatal("stale revision was accepted")
	}
	sub.State, sub.Revision = "paused", sub.Revision+1
	if err := a.Store.Put(ctx, "subscription", sub.ID, sub); err != nil {
		t.Fatal(err)
	}
	if err := a.guardSubscriptionState(ctx, sub.ID, sub.Revision, ""); err == nil {
		t.Fatal("paused subscription was accepted without a paused-search grant")
	}
	granted := context.WithValue(ctx, originalChatPausedSearchKey{}, originalChatPausedSearchGrant{app: a, id: sub.ID, job: "job_guard", revision: sub.Revision})
	if err := a.guardSubscriptionState(granted, sub.ID, sub.Revision, ""); err != nil {
		t.Fatalf("granted paused search was rejected: %v", err)
	}
	if err := a.guardSubscriptionState(granted, sub.ID, sub.Revision, "active"); err == nil {
		t.Fatal("expected state mismatch was accepted")
	}
	if err := a.guardSubscriptionState(ctx, "sub_guard_missing", 1, ""); err == nil {
		t.Fatal("missing subscription was accepted")
	}
}

func BenchmarkGuardSubscriptionStateLargeRecord(b *testing.B) {
	a, err := New(Options{DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	a.pluginBuiltinDisabled = true
	b.Cleanup(func() { _ = a.Close() })
	ctx := context.Background()
	sub := largeGuardSubscription()
	if err = a.Store.Put(ctx, "subscription", sub.ID, sub); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err = a.guardSubscriptionState(ctx, sub.ID, sub.Revision, ""); err != nil {
			b.Fatal(err)
		}
	}
}
