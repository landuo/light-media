package app

import (
	"context"
	"reflect"
	"testing"

	"light-media/internal/download"
	"light-media/internal/sites"
)

// Production serves Settings() from a shared cached snapshot. Failed site,
// priority or downloader saves must not leave that snapshot mutated.
func TestCachedSettingsUnaffectedByFailedSiteSavePaths(t *testing.T) {
	previous := settingsCacheDisabledForTests.Load()
	settingsCacheDisabledForTests.Store(false)
	defer func() { settingsCacheDisabledForTests.Store(previous) }()

	a := newTestApp(t)
	ctx := context.Background()
	for _, item := range []struct{ name, host string }{{"一", "one"}, {"二", "two"}} {
		site := SiteConfig{Config: sites.Config{Kind: "nexusphp", Name: item.name, BaseURL: "https://" + item.host + ".example.com", Cookie: "fixture-cookie"}, Enabled: true}
		if _, err := a.saveManagedSite(ctx, site); err != nil {
			t.Fatal(err)
		}
	}
	a.config.Downloaders = []DownloaderConfig{{Config: download.Config{ID: "dl-fixture", Kind: "qbittorrent", BaseURL: "http://127.0.0.1:8080", Username: "fixture", Password: "fixture-password"}, Name: "下载器"}}
	a.invalidateSettings()
	before := a.Settings()
	if len(before.Sites) != 2 || len(before.Downloaders) != 1 {
		t.Fatalf("fixture settings = %d sites, %d downloaders", len(before.Sites), len(before.Downloaders))
	}
	beforeSites := append([]SiteConfig(nil), before.Sites...)
	beforeDownloaders := append([]DownloaderConfig(nil), before.Downloaders...)

	if _, err := a.saveSitePriorities(ctx, []sitePriority{{ID: before.Sites[0].ID, Priority: 7}, {ID: "missing", Priority: 1}}); err == nil {
		t.Fatal("invalid priority selection accepted")
	}
	if got := a.Settings().Sites; !reflect.DeepEqual(got, beforeSites) {
		t.Fatalf("failed priority save mutated cached sites: %+v", got)
	}

	edit := before.Sites[0]
	edit.Name = "must-not-leak"
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.saveManagedSite(cancelled, edit); err == nil {
		t.Fatal("cancelled site save accepted")
	}
	if got := a.Settings().Sites; !reflect.DeepEqual(got, beforeSites) {
		t.Fatalf("failed site save mutated cached sites: %+v", got)
	}

	downloader := before.Downloaders[0]
	downloader.Name = "must-not-leak"
	if _, err := a.saveManagedDownloader(cancelled, ManagedDownloaderRequest{DownloaderConfig: downloader}); err == nil {
		t.Fatal("cancelled downloader save accepted")
	}
	if got := a.Settings().Downloaders; !reflect.DeepEqual(got, beforeDownloaders) {
		t.Fatalf("failed downloader save mutated cached downloaders: %+v", got)
	}

	directoryApp, source, target := importTestApp(t)
	rule := DirectoryRule{Name: "目录", SourcePath: source, LibraryPath: target, RootID: "root", MediaType: "movie", Mode: "hardlink", MonitorType: "monitor", Enabled: true}
	if _, err := directoryApp.saveManagedDirectory(ctx, rule); err != nil {
		t.Fatalf("save valid directory rule: %v", err)
	}
	beforeDirectories := append([]DirectoryRule(nil), directoryApp.Settings().Directories...)
	edited := beforeDirectories[0]
	edited.Name = "must-not-leak"
	if _, err := directoryApp.saveManagedDirectory(cancelled, edited); err == nil {
		t.Fatal("cancelled directory save accepted")
	}
	if got := directoryApp.Settings().Directories; !reflect.DeepEqual(got, beforeDirectories) {
		t.Fatalf("failed directory save mutated cached directories: %+v", got)
	}
}
