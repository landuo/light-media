package iyuuautoseed

import (
	"context"
	"testing"
)

type saveCountingHost struct {
	*coreReplayHost
	saves int
}

func (h *saveCountingHost) SaveConfig(ctx context.Context, snapshot map[string]any) error {
	h.saves++
	return h.coreReplayHost.SaveConfig(ctx, snapshot)
}

// An automatic seeding pass with no candidates and no cache changes must not
// rewrite the full configuration (including up to 10k-entry caches). A pass
// that records a cache entry still persists it.
func TestAutoSeedSkipsUnchangedConfigSave(t *testing.T) {
	config := NewConfig()
	config.values["downloaders"] = []any{"A"}
	host := &saveCountingHost{coreReplayHost: &coreReplayHost{
		services:  []Service{{Ref: "a", Name: "A", Kind: "qbittorrent"}},
		completed: map[string][]NativeTorrent{},
	}}
	core, err := NewCore(config, host, coreReplayAPI{})
	if err != nil {
		t.Fatal(err)
	}
	if err = core.AutoSeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if host.saves != 0 || host.saved != nil {
		t.Fatalf("unchanged pass saved config %d times: %v", host.saves, host.saved)
	}

	if err = core.cacheAdd("error_caches", "owned-cache-entry"); err != nil {
		t.Fatal(err)
	}
	if err = core.AutoSeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if host.saves != 1 {
		t.Fatalf("pass with a new cache entry saved config %d times, want 1", host.saves)
	}
	caches, ok := host.saved["error_caches"].([]any)
	if !ok || len(caches) != 1 || caches[0] != "owned-cache-entry" {
		t.Fatalf("saved error_caches = %#v", host.saved["error_caches"])
	}
}
