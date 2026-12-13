package cookiecloud

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func cryptoJSEncrypt(t *testing.T, plaintext, passphrase string) string {
	t.Helper()
	salt := []byte("01234567")
	key, iv := evpBytesToKey([]byte(passphrase), salt, 32, 16)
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

func TestNormalizeDomainMatchesMoviePilot(t *testing.T) {
	cases := map[string]string{
		".hdhome.org":                "hdhome.org",
		"hdhome.org":                 "hdhome.org",
		"www.pttime.org":             "pttime.org",
		"pt.xingyungept.org":         "xingyungept.org",
		"www.example.co.uk":          "www.example.co.uk",
		"u2.dmhy.org":                "u2.dmhy.org",
		"https://api.m-team.cc/path": "m-team.cc",
		"http://hdhome.org:443/":     "hdhome.org",
		".www.hdhome.org":            "hdhome.org",
		"":                           "",
	}
	for input, want := range cases {
		if got := NormalizeDomain(input); got != want {
			t.Errorf("NormalizeDomain(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGroupCookiesFiltersCloudflareAndIgnoredNames(t *testing.T) {
	document := map[string]any{
		"cookie_data": map[string]any{
			"browser-a": []map[string]any{
				{"name": "c_secure_uid", "value": "42", "domain": ".hdhome.org"},
				{"name": "cf_clearance", "value": "clear", "domain": ".hdhome.org"},
				{"name": "CookieAutoDeleteBrowsingDataCleanup", "value": "1", "domain": ".hdhome.org"},
			},
			"browser-b": []map[string]any{
				{"name": "cf_clearance", "value": "only", "domain": "example.test"},
				{"name": "session", "value": "abc", "domain": "www.pttime.org"},
			},
		},
	}
	raw, _ := json.Marshal(document)
	got, err := GroupCookies(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got["hdhome.org"] != "c_secure_uid=42;cf_clearance=clear" {
		t.Fatalf("hdhome cookies = %q", got["hdhome.org"])
	}
	if _, exists := got["example.test"]; exists {
		t.Fatal("cf_clearance-only domain must be skipped")
	}
	if got["pttime.org"] != "session=abc" {
		t.Fatalf("pttime cookies = %q", got["pttime.org"])
	}
}

func TestDownloadRemoteDecryptsPayload(t *testing.T) {
	key, password := "cookiekey", "secretpass"
	plain, _ := json.Marshal(map[string]any{
		"cookie_data": map[string]any{
			"hdhome.org": []map[string]any{{"name": "uid", "value": "1", "domain": ".hdhome.org"}},
		},
	})
	encrypted := cryptoJSEncrypt(t, string(plain), Passphrase(key, password))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/get/"+key {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": encrypted})
	}))
	defer server.Close()

	cookies, err := Download(context.Background(), Config{Host: server.URL, Key: key, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	if cookies["hdhome.org"] != "uid=1" {
		t.Fatalf("cookies = %#v", cookies)
	}
}

func TestDownloadLocalAndDecodeStored(t *testing.T) {
	key, password := "localkey", "localpass"
	plain, _ := json.Marshal(map[string]any{
		"cookie_data": map[string]any{
			"hdhome.org": []map[string]any{{"name": "uid", "value": "7", "domain": ".hdhome.org"}},
		},
	})
	encrypted := cryptoJSEncrypt(t, string(plain), Passphrase(key, password))
	dir := t.TempDir()
	if err := SaveLocal(dir, key, encrypted); err != nil {
		t.Fatal(err)
	}
	raw, err := ReadLocal(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := DecodeStored(raw, key, password)
	if err != nil {
		t.Fatal(err)
	}
	if stored["cookie_data"] == nil {
		t.Fatalf("decoded = %#v", stored)
	}
	cookies, err := Download(context.Background(), Config{EnableLocal: true, DataDir: dir, Key: key, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	if cookies["hdhome.org"] != "uid=7" {
		t.Fatalf("cookies = %#v", cookies)
	}
}

func TestDownloadRejectsBadParametersAndMissingLocalFile(t *testing.T) {
	if _, err := Download(context.Background(), Config{Key: "", Password: "x"}); err == nil || err.Error() != "CookieCloud参数不正确" {
		t.Fatalf("missing key error = %v", err)
	}
	_, err := Download(context.Background(), Config{EnableLocal: true, DataDir: t.TempDir(), Key: "missingkey", Password: "x"})
	if err == nil || !strings.Contains(err.Error(), "未从本地CookieCloud服务加载到cookie数据") {
		t.Fatalf("missing local error = %v", err)
	}
}

func TestBlacklistedNormalizesEntries(t *testing.T) {
	if !Blacklisted("https://hdhome.org/, other.test", "hdhome.org") {
		t.Fatal("scheme-qualified blacklist entry must match")
	}
	if Blacklisted("other.test", "hdhome.org") {
		t.Fatal("unrelated blacklist entry matched")
	}
	if !Blacklisted("http://other.test/x", "other.test") {
		t.Fatal("path-qualified blacklist entry must match")
	}
}

func TestSaveLocalRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	if err := SaveLocal(dir, "../escape", "cipher"); err == nil {
		t.Fatal("path traversal key accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, "cookies")); err == nil {
		t.Fatal("rejected upload created cookies directory")
	}
}
