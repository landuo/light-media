package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// When the installed source parser reports a stale session but the account
// panel is still readable, the refresh must store the native observation and
// keep the plugin API's DTO non-null.
func TestCollectManagedSiteFallsBackToNativeOnSourceAuthError(t *testing.T) {
	a, cookie, object := ownedModuleFixture(t, true)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		fmt.Fprint(w, `<html><body>
<a href="userdetails.php?id=42">tester</a>
<a href="logout.php">退出</a>
<div>上传量 2.5 TB</div>
<div>下载量 100.5 GB</div>
<div>分享率 25.48</div>
<div>总做种数 130</div>
</body></html>`)
	}))
	defer server.Close()
	site := installResourceBrowseSite(t, a, server.URL)
	dto := map[string]any{
		"domain": server.URL, "username": nil, "userid": nil, "user_level": nil, "join_at": nil,
		"bonus": 0, "upload": 0, "download": 0, "ratio": 0, "seeding": 0, "leeching": 0,
		"seeding_size": 0, "leeching_size": 0, "seeding_info": []any{}, "message_unread": 0,
		"message_unread_contents": []any{},
		"err_msg":                 "未检测到已登陆，请检查cookies是否过期", "updated_day": "2026-12-11", "updated_time": nil,
	}
	raw, err := json.Marshal(map[string]any{"enabled": true, "modules": map[string]string{"refresh_userdata": "module_execute"}, "result": dto})
	if err != nil {
		t.Fatal(err)
	}
	saveOwnedModule(t, a, cookie, object, string(raw))
	current := json.RawMessage(`null`)
	snapshot, err := a.collectManagedSiteObserved(context.Background(), site.ID, "", &siteCollectionHooks{SourceResult: &current})
	if err != nil {
		t.Fatal("native fallback refresh failed", err)
	}
	if snapshot.Connection.Status != "ok" || snapshot.SourceData != nil || snapshot.Stats == nil || snapshot.Stats.Uploaded == nil || *snapshot.Stats.Uploaded < int64(2<<40) {
		t.Fatalf("fallback snapshot is not the native account panel: %+v", snapshot)
	}
	if len(current) == 0 || string(current) == "null" {
		t.Fatal("plugin refresh API did not receive a success DTO")
	}
	var dtoResult map[string]any
	if json.Unmarshal(current, &dtoResult) != nil || dtoResult["upload"] == nil || dtoResult["err_msg"] != nil {
		t.Fatalf("fallback DTO is not a successful account observation: %s", string(current))
	}
	var storedRaw []byte
	if err = a.Store.DB.QueryRow(`SELECT payload FROM sitestatistic WHERE uid=?`, site.ID).Scan(&storedRaw); err != nil {
		t.Fatalf("fallback statistics were not stored for %q: %v", site.ID, err)
	}
	var stored siteSnapshot
	if err = a.Store.openSiteAccountSnapshot("site_stats_latest", site.ID, storedRaw, &stored); err != nil {
		t.Fatal("stored fallback statistics are unreadable", err)
	}
	if stored.SourceData != nil || stored.Stats == nil || stored.Stats.Uploaded == nil || *stored.Stats.Uploaded < int64(2<<40) || stored.Connection.Status != "ok" {
		t.Fatalf("stored fallback statistics are wrong: %+v", stored)
	}
	if requests == 0 {
		t.Fatal("native fallback never read the site")
	}
}
