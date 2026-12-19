package app

import "testing"

func TestSettingsSnapshotCachesAndInvalidates(t *testing.T) {
	previous := settingsCacheDisabledForTests.Load()
	settingsCacheDisabledForTests.Store(false)
	defer func() { settingsCacheDisabledForTests.Store(previous) }()

	a := newTestApp(t)
	_ = a.Settings()
	if a.settingsCache.Load() == nil {
		t.Fatal("settings snapshot was not cached")
	}
	a.config.ProxyHost = "http://127.0.0.1:1"
	if got := a.Settings().ProxyHost; got != "" {
		t.Fatalf("cache did not preserve the previous snapshot: %q", got)
	}
	a.invalidateSettings()
	if got := a.Settings().ProxyHost; got != "http://127.0.0.1:1" {
		t.Fatalf("invalidateSettings did not publish the new config: %q", got)
	}
	if a.settingsCache.Load() == nil {
		t.Fatal("settings snapshot was not rebuilt")
	}
	c := a.Settings()
	c.ProxyHost = "http://127.0.0.1:2"
	if err := a.saveSettings(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if got := a.Settings().ProxyHost; got != "http://127.0.0.1:2" {
		t.Fatalf("saveSettings did not invalidate the cached snapshot: %q", got)
	}
}
