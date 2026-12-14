package app

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"light-media/internal/cookiecloud"
	"light-media/internal/sites"
)

func cookieCloudEncryptForTest(t *testing.T, plaintext, passphrase string) string {
	t.Helper()
	salt := []byte("abcdefgh")
	key, iv := cookieCloudEVPDerive([]byte(passphrase), salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	padding := aes.BlockSize - len(plaintext)%aes.BlockSize
	padded := append([]byte(plaintext), []byte(strings.Repeat(string(rune(padding)), padding))...)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
	out := append([]byte("Salted__"), salt...)
	out = append(out, encrypted...)
	return base64.StdEncoding.EncodeToString(out)
}

func cookieCloudEVPDerive(passphrase, salt []byte) ([]byte, []byte) {
	// Mirrors the package's EVP_BytesToKey just enough for test fixtures.
	material := append(append([]byte{}, passphrase...), salt...)
	previous := []byte{}
	out := []byte{}
	for len(out) < 48 {
		h := md5.New()
		h.Write(previous)
		h.Write(material)
		previous = h.Sum(nil)
		out = append(out, previous...)
	}
	return out[:32], out[32:48]
}

func saveCookieCloudSettings(t *testing.T, a *App, mutate func(*Settings)) {
	t.Helper()
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	config := a.Settings()
	config.CookieCloudKey = "cookiekey"
	config.CookieCloudPassword = "cookiepass"
	config.CookieCloudEnableLocal = true
	config.CookieCloudHost = ""
	config.CookieCloudInterval = intPtr(60)
	if mutate != nil {
		mutate(&config)
	}
	if err := a.saveSettings(context.Background(), config); err != nil {
		t.Fatal(err)
	}
}

func writeCookieCloudFixture(t *testing.T, a *App, key, password string, cookies map[string][]map[string]any) {
	t.Helper()
	document, _ := json.Marshal(map[string]any{"cookie_data": cookies})
	encrypted := cookieCloudEncryptForTest(t, string(document), cookiecloud.Passphrase(key, password))
	if err := cookiecloud.SaveLocal(a.Dir, key, encrypted); err != nil {
		t.Fatal(err)
	}
}

func intPtr(value int) *int { return &value }

func TestCookieCloudLocalServerRoundTrip(t *testing.T) {
	a := newTestApp(t)
	saveCookieCloudSettings(t, a, func(c *Settings) { c.CookieCloudAuthHeader = "shared-secret" })
	key, password := a.Settings().CookieCloudKey, a.Settings().CookieCloudPassword
	plain, _ := json.Marshal(map[string]any{"cookie_data": map[string]any{"hdhome.org": []map[string]any{{"name": "uid", "value": "1", "domain": ".hdhome.org"}}}})
	encrypted := cookieCloudEncryptForTest(t, string(plain), cookiecloud.Passphrase(key, password))
	body, _ := json.Marshal(map[string]string{"uuid": key, "encrypted": encrypted})

	request := func(method, path string, payload []byte, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("X-CookieCloud-Auth", auth)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}

	if w := request(http.MethodOptions, "/cookiecloud/update", nil, ""); w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodPost, "/cookiecloud/update", body, ""); w.Code != http.StatusForbidden {
		t.Fatalf("unauthorized update = %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodPost, "/cookiecloud/update", body, "shared-secret"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "done") {
		t.Fatalf("update = %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodGet, "/cookiecloud/get/"+key, nil, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "encrypted") {
		t.Fatalf("get = %d %s", w.Code, w.Body)
	}
	passwordBody, _ := json.Marshal(map[string]string{"password": password})
	w := request(http.MethodPost, "/cookiecloud/get/"+key, passwordBody, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "cookie_data") {
		t.Fatalf("decrypted get = %d %s", w.Code, w.Body)
	}
	wrongBody, _ := json.Marshal(map[string]string{"password": "wrong-password"})
	if w := request(http.MethodPost, "/cookiecloud/get/"+key, wrongBody, ""); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "null" {
		t.Fatalf("wrong password = %d %s", w.Code, w.Body)
	}

	saveCookieCloudSettings(t, a, func(c *Settings) { c.CookieCloudEnableLocal = false })
	if w := request(http.MethodGet, "/cookiecloud/get/"+key, nil, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("disabled server = %d %s", w.Code, w.Body)
	}
}

func TestSyncCookieCloudAddsCatalogSiteAndSkipsUnknown(t *testing.T) {
	a := newTestApp(t)
	saveCookieCloudSettings(t, a, nil)
	writeCookieCloudFixture(t, a, "cookiekey", "cookiepass", map[string][]map[string]any{
		"hdhome.org":   {{"name": "uid", "value": "1", "domain": ".hdhome.org"}},
		"example.test": {{"name": "x", "value": "y", "domain": ".example.test"}},
	})
	a.cookieCloudProbe = func(ctx context.Context, site SiteConfig, public bool) error { return nil }
	outcome, err := a.syncCookieCloud(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Added != 1 || outcome.Failed != 0 || outcome.Message != "更新了0个站点，新增了1个站点" {
		t.Fatalf("outcome = %#v", outcome)
	}
	site, ok := cookieCloudFindSite(a.Settings().Sites, "hdhome.org")
	if !ok || site.Kind != "jiayuan" || site.Cookie != "uid=1" || !site.Enabled {
		t.Fatalf("site = %#v", site)
	}
	if len(a.Settings().Sites) != 1 {
		t.Fatalf("sites = %#v", a.Settings().Sites)
	}
}

func TestSyncCookieCloudKeepsHealthyCookieAndReplacesFailedCookie(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		t.Run(fmt.Sprintf("healthy=%v", healthy), func(t *testing.T) {
			a := newTestApp(t)
			a.settingsMu.Lock()
			config := a.Settings()
			config.Sites = []SiteConfig{{Config: sites.Config{ID: "home", Kind: "jiayuan", Name: "家园", BaseURL: "https://hdhome.org", Cookie: "old=1"}, SiteOptions: SiteOptions{Domain: "hdhome.org"}, Enabled: true}}
			if err := a.saveSettings(context.Background(), config); err != nil {
				t.Fatal(err)
			}
			a.settingsMu.Unlock()
			saveCookieCloudSettings(t, a, nil)
			writeCookieCloudFixture(t, a, "cookiekey", "cookiepass", map[string][]map[string]any{
				"hdhome.org": {{"name": "fresh", "value": "1", "domain": ".hdhome.org"}},
			})
			a.cookieCloudProbe = func(ctx context.Context, site SiteConfig, public bool) error {
				if healthy {
					return nil
				}
				return fmt.Errorf("site_transport_error")
			}
			outcome, err := a.syncCookieCloud(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			updated, _ := cookieCloudFindSite(a.Settings().Sites, "hdhome.org")
			if healthy {
				if updated.Cookie != "old=1" || outcome.Updated != 0 {
					t.Fatalf("healthy site cookie changed: %#v %#v", updated, outcome)
				}
			} else if updated.Cookie != "fresh=1" || outcome.Updated != 1 {
				t.Fatalf("failed site cookie not replaced: %#v %#v", updated, outcome)
			}
		})
	}
}

func TestSyncCookieCloudHonorsBlacklist(t *testing.T) {
	a := newTestApp(t)
	saveCookieCloudSettings(t, a, func(c *Settings) { c.CookieCloudBlacklist = "https://hdhome.org/" })
	writeCookieCloudFixture(t, a, "cookiekey", "cookiepass", map[string][]map[string]any{
		"hdhome.org": {{"name": "uid", "value": "1", "domain": ".hdhome.org"}},
	})
	a.cookieCloudProbe = func(ctx context.Context, site SiteConfig, public bool) error { return nil }
	outcome, err := a.syncCookieCloud(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Added != 0 || len(a.Settings().Sites) != 0 {
		t.Fatalf("blacklisted site added: %#v", outcome)
	}
	if !strings.Contains(strings.Join(outcome.Warnings, "\n"), "黑名单") {
		t.Fatalf("warnings = %#v", outcome.Warnings)
	}
}

func TestScheduleCookieCloudSyncCreatesOneJobPerInterval(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.setControl(ctx, true); err != nil {
		t.Fatal(err)
	}
	saveCookieCloudSettings(t, a, nil)
	if got := cookieCloudInterval(a.Settings()); got != 60 {
		t.Fatalf("interval = %d configured=%v", got, cookieCloudConfigured(a.Settings()))
	}
	at := time.Now().Truncate(time.Second)
	if err := a.scheduleCookieCloudSync(ctx, at); err != nil {
		t.Fatal(err)
	}
	countJobs := func() int {
		var count int
		if err := a.Store.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE kind='site_cookiecloud_sync'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := countJobs(); got != 0 {
		t.Fatalf("job created before interval: %d", got)
	}
	if err := a.scheduleCookieCloudSync(ctx, at.Add(60*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := countJobs(); got != 1 {
		t.Fatalf("job count = %d", got)
	}
	if err := a.scheduleCookieCloudSync(ctx, at.Add(60*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := countJobs(); got != 1 {
		t.Fatalf("duplicate job count = %d", got)
	}
}

func TestCookieCloudServerIsMountedOutsideAPI(t *testing.T) {
	a := newTestApp(t)
	saveCookieCloudSettings(t, a, nil)
	r := httptest.NewRequest(http.MethodGet, "/cookiecloud/", nil)
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "COOKIECLOUD API ROOT") {
		t.Fatalf("root = %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(cookiecloud.LocalFile(a.Dir, "missing")); err == nil {
		t.Fatal("unexpected local file")
	}
}

func TestCookieCloudSettingsDefaultsAndValidation(t *testing.T) {
	a := newTestApp(t)
	config := a.Settings()
	if config.CookieCloudHost != cookiecloud.DefaultHost || cookieCloudInterval(config) != defaultCookieCloudInterval {
		t.Fatalf("defaults = %q %d", config.CookieCloudHost, cookieCloudInterval(config))
	}
	a.settingsMu.Lock()
	config = a.Settings()
	config.CookieCloudHost = "ftp://invalid.example"
	err := a.saveSettings(context.Background(), config)
	a.settingsMu.Unlock()
	if err == nil {
		t.Fatal("invalid CookieCloud host accepted")
	}
	a.settingsMu.Lock()
	config = a.Settings()
	config.CookieCloudHost = ""
	config.CookieCloudInterval = intPtr(0)
	err = a.saveSettings(context.Background(), config)
	a.settingsMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := cookieCloudInterval(a.Settings()); got != 0 {
		t.Fatalf("explicit never interval = %d", got)
	}
	if a.Settings().CookieCloudHost != cookiecloud.DefaultHost {
		t.Fatalf("default host not restored: %q", a.Settings().CookieCloudHost)
	}
}
