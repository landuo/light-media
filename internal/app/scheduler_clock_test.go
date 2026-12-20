package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func schedulerClockJobCount(t *testing.T, a *App, kind string) int {
	t.Helper()
	var count int
	if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind=?`, kind).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func schedulerClockKinds(t *testing.T, a *App) map[string]string {
	t.Helper()
	rows, err := a.Store.DB.Query(`SELECT id, record_kind FROM scheduler_state ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			t.Fatal(err)
		}
		out[id] = kind
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSiteRefreshAndCookieCloudClocksDoNotOverwriteEachOther(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	saveCookieCloudSettings(t, a, nil)
	six := 6
	c := a.Settings()
	c.SiteDataRefreshHours = &six
	if err := a.saveSettings(ctx, c); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	// The scheduler runs the site refresh clock first and then CookieCloud.
	// Both used to write scheduler_state id "main", so CookieCloud replaced
	// the site clock on every tick and the periodic site refresh never fired.
	if err := a.scheduleSiteDataRefresh(ctx, at); err != nil {
		t.Fatal(err)
	}
	if err := a.scheduleCookieCloudSync(ctx, at); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_refresh"); n != 0 {
		t.Fatalf("site refresh collected before its interval: %d", n)
	}
	if n := schedulerClockJobCount(t, a, "site_cookiecloud_sync"); n != 0 {
		t.Fatalf("CookieCloud sync collected before its interval: %d", n)
	}
	if err := a.scheduleSiteDataRefresh(ctx, at.Add(6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_refresh"); n != 1 {
		t.Fatalf("site refresh clock lost after CookieCloud tick: %d", n)
	}
	if err := a.scheduleCookieCloudSync(ctx, at.Add(6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_cookiecloud_sync"); n != 1 {
		t.Fatalf("CookieCloud job count = %d", n)
	}
	kinds := schedulerClockKinds(t, a)
	if len(kinds) != 2 || kinds["site_refresh_clock"] != "site_refresh_clock" || kinds["cookiecloud_clock"] != "cookiecloud_clock" {
		t.Fatalf("scheduler clocks = %#v", kinds)
	}
}

func TestSchedulerClocksMigrateLegacyMainRowByOwner(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	saveCookieCloudSettings(t, a, nil)
	at := time.Now().UTC().Truncate(time.Second)
	legacyNext := at.Add(30 * time.Minute)
	// Pre-fix production state: the only "main" row belongs to CookieCloud.
	payload, err := json.Marshal(map[string]any{"interval": 60, "next": legacyNext})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.Exec(`INSERT INTO scheduler_state(id,payload,updated_at,record_kind) VALUES('main',?,?,?)`, payload, now(), "cookiecloud_clock"); err != nil {
		t.Fatal(err)
	}
	if err := a.scheduleSiteDataRefresh(ctx, at); err != nil {
		t.Fatal(err)
	}
	// The site refresh must not read CookieCloud's "main" payload as its own
	// clock; it establishes its own row and next run.
	var siteRaw []byte
	if err := a.Store.DB.QueryRow(`SELECT payload FROM scheduler_state WHERE id='site_refresh_clock' AND record_kind='site_refresh_clock'`).Scan(&siteRaw); err != nil {
		t.Fatalf("site refresh did not create its own clock row: %v", err)
	}
	var siteClock struct{ Next time.Time }
	if err := json.Unmarshal(siteRaw, &siteClock); err != nil {
		t.Fatal(err)
	}
	if !siteClock.Next.Equal(at.Add(6 * time.Hour)) {
		t.Fatalf("site refresh clock = %s", siteRaw)
	}
	// CookieCloud keeps its legacy next run instead of resetting to at+60m.
	if err := a.scheduleCookieCloudSync(ctx, at); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_cookiecloud_sync"); n != 0 {
		t.Fatalf("legacy CookieCloud clock was reset: %d", n)
	}
	if err := a.scheduleCookieCloudSync(ctx, legacyNext); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_cookiecloud_sync"); n != 1 {
		t.Fatalf("CookieCloud job count = %d", n)
	}
	kinds := schedulerClockKinds(t, a)
	if kinds["site_refresh_clock"] != "site_refresh_clock" || kinds["cookiecloud_clock"] != "cookiecloud_clock" || kinds["main"] != "" {
		t.Fatalf("legacy migration left scheduler rows = %#v", kinds)
	}
	var raw []byte
	if err := a.Store.DB.QueryRow(`SELECT payload FROM scheduler_state WHERE id='cookiecloud_clock'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var clock struct{ Next time.Time }
	if err := json.Unmarshal(raw, &clock); err != nil {
		t.Fatal(err)
	}
	if !clock.Next.Equal(legacyNext.Add(60 * time.Minute)) {
		t.Fatalf("CookieCloud clock after migration = %s", raw)
	}
}

func TestSchedulerClocksMigrateLegacySiteRefreshRow(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	saveCookieCloudSettings(t, a, nil)
	six := 6
	c := a.Settings()
	c.SiteDataRefreshHours = &six
	if err := a.saveSettings(ctx, c); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Truncate(time.Second)
	// Pre-fix state where the shared "main" row belongs to site refresh and
	// its six-hour interval is already overdue.
	payload, err := json.Marshal(map[string]any{"hours": 6, "next": at.Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.DB.Exec(`INSERT INTO scheduler_state(id,payload,updated_at,record_kind) VALUES('main',?,?,?)`, payload, now(), "site_refresh_clock"); err != nil {
		t.Fatal(err)
	}
	if err := a.scheduleSiteDataRefresh(ctx, at); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_refresh"); n != 1 {
		t.Fatalf("overdue legacy site refresh was not collected: %d", n)
	}
	if err := a.scheduleCookieCloudSync(ctx, at); err != nil {
		t.Fatal(err)
	}
	if n := schedulerClockJobCount(t, a, "site_cookiecloud_sync"); n != 0 {
		t.Fatalf("CookieCloud collected before its interval: %d", n)
	}
	kinds := schedulerClockKinds(t, a)
	if kinds["site_refresh_clock"] != "site_refresh_clock" || kinds["cookiecloud_clock"] != "cookiecloud_clock" || kinds["main"] != "" {
		t.Fatalf("legacy site clock migration left scheduler rows = %#v", kinds)
	}
	var raw []byte
	if err := a.Store.DB.QueryRow(`SELECT payload FROM scheduler_state WHERE id='site_refresh_clock'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var clock struct{ Next time.Time }
	if err := json.Unmarshal(raw, &clock); err != nil {
		t.Fatal(err)
	}
	if !clock.Next.Equal(at.Add(4 * time.Hour)) {
		t.Fatalf("site refresh clock after migration = %s", raw)
	}
}
