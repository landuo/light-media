package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"light-media/internal/sites"
)

func TestSourceUserDataAuthenticationFailureDetection(t *testing.T) {
	message := "未检测到已登陆，请检查cookies是否过期"
	if !sourceUserDataAuthenticationFailure(&sites.SourceUserData{Error: &message}, nil) {
		t.Fatal("source auth DTO must be recognized")
	}
	if !sourceUserDataAuthenticationFailure(nil, errors.New("site_authentication_failed")) {
		t.Fatal("native auth error must be recognized")
	}
	for _, sample := range []struct {
		name string
		dto  *sites.SourceUserData
		err  error
	}{
		{"empty", &sites.SourceUserData{}, nil},
		{"other DTO error", &sites.SourceUserData{Error: ptrText("site_rate_limited")}, nil},
		{"other error", nil, errors.New("site_timeout")},
		{"nil", nil, nil},
	} {
		if sourceUserDataAuthenticationFailure(sample.dto, sample.err) {
			t.Fatalf("%s must not trigger a native retry", sample.name)
		}
	}
	if !nativeStatsHasAccount(sites.UserStats{Uploaded: ptrInt(1)}) || nativeStatsHasAccount(sites.UserStats{}) {
		t.Fatal("native account availability is wrong")
	}
}

func TestNativeStatsAfterSourceAuthFailureReadsAccountPanel(t *testing.T) {
	a := newTestApp(t)
	var requests atomic.Int32
	page := `<html><body>
<a href="userdetails.php?id=42">tester</a>
<a href="logout.php">退出</a>
<div>上传量 1.5 TB</div>
<div>下载量 100.5 GB</div>
<div>分享率 15.36</div>
<div>总做种数 130</div>
</body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, page)
	}))
	defer server.Close()
	site := installResourceBrowseSite(t, a, server.URL)
	stats, elapsed, err := a.nativeStatsAfterSourceAuthFailure(context.Background(), site, false, false)
	if err != nil {
		t.Fatal("native fallback failed", err)
	}
	if stats.Uploaded == nil || *stats.Uploaded <= int64(1<<40) || stats.UserID != "42" || elapsed < 0 || requests.Load() < 1 {
		t.Fatalf("native fallback did not read the account panel: %+v elapsed=%d requests=%d", stats, elapsed, requests.Load())
	}
	dto := sourceUserDataFromStats(site, stats)
	if dto.Upload != *stats.Uploaded || dto.Username == nil || *dto.Username != "tester" || dto.Error != nil {
		t.Fatalf("fallback DTO does not mirror the account panel: %+v", dto)
	}
}

func ptrText(value string) *string { return &value }
func ptrInt(value int64) *int64    { return &value }
