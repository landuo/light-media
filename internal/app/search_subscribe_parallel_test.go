package app

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// MoviePilot fans a subscribe keyword search out to every site at once. The
// subscription path must not wait in the bounded background pool.
func TestSubscribeSearchStartsAllSitesConcurrently(t *testing.T) {
	a := newTestApp(t)
	const siteCount = 8
	for index := range siteCount {
		site := parallelSearchSite(fmt.Sprintf("sub-parallel-%d", index), "http://127.0.0.1:1")
		a.config.Sites = append(a.config.Sites, site)
	}
	a.invalidateSettings()
	var started atomic.Int32
	allStarted := make(chan struct{})
	run := func(ctx context.Context, site SiteConfig) siteSearchOutput {
		if started.Add(1) == siteCount {
			close(allStarted)
		}
		select {
		case <-allStarted:
		case <-ctx.Done():
		}
		return siteSearchOutput{status: SiteStatus{ID: site.ID, Status: "ok"}}
	}
	ctx, cancel := context.WithTimeout(withSubscribeSearchParallel(context.Background()), 3*time.Second)
	defer cancel()
	out, err := a.searchSites(ctx, SearchRequest{}, SearchOutput{}, true, run)
	if err != nil || len(out.Sites) != siteCount || started.Load() != siteCount {
		t.Fatalf("subscribe search did not fan out to all %d sites: started=%d sites=%d err=%v", siteCount, started.Load(), len(out.Sites), err)
	}
}

func TestBackgroundSearchKeepsBoundedPool(t *testing.T) {
	a := newTestApp(t)
	const siteCount = 8
	for index := range siteCount {
		site := parallelSearchSite(fmt.Sprintf("bg-parallel-%d", index), "http://127.0.0.1:1")
		a.config.Sites = append(a.config.Sites, site)
	}
	a.invalidateSettings()
	var active, peak atomic.Int32
	run := func(ctx context.Context, site SiteConfig) siteSearchOutput {
		current := active.Add(1)
		for {
			old := peak.Load()
			if current <= old || peak.CompareAndSwap(old, current) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
		return siteSearchOutput{status: SiteStatus{ID: site.ID, Status: "ok"}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.searchSites(ctx, SearchRequest{}, SearchOutput{}, true, run); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > concurrentBackgroundSearchSites {
		t.Fatalf("background search exceeded its pool: peak=%d limit=%d", peak.Load(), concurrentBackgroundSearchSites)
	}
}
