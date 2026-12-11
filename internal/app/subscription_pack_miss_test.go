package app

import (
	"context"
	"testing"
	"time"

	"light-media/internal/catalog"
)

func TestSubscriptionPackMissCacheScopeAndExpiry(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	s := Subscription{ID: "sub_cache", Revision: 4, Season: 1, Media: catalog.Media{ID: 228429, MediaType: "tv"}}
	scope := subscriptionPackMissScope(s, []int{180, 181})
	if scope != subscriptionPackMissScope(s, []int{181, 180}) {
		t.Fatal("missing episode order must not change the cache scope")
	}
	if scope == subscriptionPackMissScope(s, []int{180, 182}) {
		t.Fatal("a different missing set must invalidate the cache scope")
	}
	changed := s
	changed.Revision++
	if scope == subscriptionPackMissScope(changed, []int{180, 181}) {
		t.Fatal("a new subscription revision must invalidate the cache scope")
	}
	if cached, err := a.subscriptionPackMissCached(ctx, s.ID, scope, "site-a", "res-1"); err != nil || cached {
		t.Fatalf("empty cache hit: %v %v", cached, err)
	}
	if err := a.recordSubscriptionPackMiss(ctx, s.ID, scope, "site-a", "res-1"); err != nil {
		t.Fatal(err)
	}
	if cached, err := a.subscriptionPackMissCached(ctx, s.ID, scope, "site-a", "res-1"); err != nil || !cached {
		t.Fatalf("recorded miss not returned: %v %v", cached, err)
	}
	old := time.Now().Add(-subscriptionPackMissTTL - time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE subscription_pack_misses SET checked_at=?`, old); err != nil {
		t.Fatal(err)
	}
	if cached, err := a.subscriptionPackMissCached(ctx, s.ID, scope, "site-a", "res-1"); err != nil || cached {
		t.Fatalf("expired miss must not be reused: %v %v", cached, err)
	}
	if err := a.recordSubscriptionPackMiss(ctx, s.ID, scope, "site-a", "res-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.ExecContext(ctx, `UPDATE subscription_pack_misses SET checked_at=?`, old); err != nil {
		t.Fatal(err)
	}
	if err := a.pruneSubscriptionPackMisses(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM subscription_pack_misses`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("prune left rows: %d %v", count, err)
	}
}
