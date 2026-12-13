// Package cookiecloud implements the CookieCloud payload format used by the
// MoviePilot ecosystem: an AES encrypted browser-cookie snapshot grouped by
// registrable domain. It is intentionally independent from the HTTP server so
// the same download/decrypt path serves the synchronizer and the optional
// local CookieCloud upload endpoint.
package cookiecloud

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const DefaultHost = "https://movie-pilot.org/cookiecloud"

// payloadLimit bounds a CookieCloud snapshot. The original extension caps the
// encrypted value at 50 MiB; leave room for the surrounding JSON envelope.
const payloadLimit = 64 << 20

// ignoreCookies are CookieAutoDelete bookkeeping entries that MoviePilot
// deliberately drops before joining the cookie header.
var ignoreCookies = map[string]bool{
	"CookieAutoDeleteBrowsingDataCleanup": true,
	"CookieAutoDeleteCleaningDiscarded":   true,
}

var cookieKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Config is one CookieCloud connection. DataDir is only used when EnableLocal
// is set; the local server stores uploads under <DataDir>/cookies/<key>.json.
type Config struct {
	Host        string
	Key         string
	Password    string
	EnableLocal bool
	DataDir     string
	// HTTPClient is an optional test seam. Production callers leave it nil so
	// the package uses a bounded client and a same-host redirect policy.
	HTTPClient *http.Client
}

// Passphrase mirrors HashUtils.md5(f"{key}-{password}")[:16]. CryptoJS derives
// its AES key from this hexadecimal prefix.
func Passphrase(key, password string) string {
	sum := md5Sum(key + "-" + password)
	return hex.EncodeToString(sum[:])[:16]
}

// Download fetches, decrypts and groups a CookieCloud snapshot.
func Download(ctx context.Context, cfg Config) (map[string]string, error) {
	raw, err := downloadPayload(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return DecodeCookies(raw, cfg)
}

// DecodeCookies decrypts a CookieCloud payload and returns cookie headers keyed
// by normalized registrable domain.
func DecodeCookies(payload map[string]json.RawMessage, cfg Config) (map[string]string, error) {
	encrypted, ok := rawString(payload["encrypted"])
	if !ok || encrypted == "" {
		return nil, errors.New("未获取到cookie密文")
	}
	plain, err := Decrypt(encrypted, Passphrase(cfg.Key, cfg.Password))
	if err != nil {
		return nil, fmt.Errorf("cookie解密失败：%s", err.Error())
	}
	return GroupCookies(plain)
}

// GroupCookies groups a decrypted CookieCloud document by the registrable
// domain of each cookie. The outer object key from the browser extension is
// deliberately ignored, matching CookieCloudHelper.download.
func GroupCookies(plain []byte) (map[string]string, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(plain, &root); err != nil || root == nil {
		return nil, errors.New("cookie解密为空")
	}
	contents := root
	if data, ok := root["cookie_data"]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(data, &inner) != nil || inner == nil {
			return nil, errors.New("cookie解密为空")
		}
		contents = inner
	}

	type entry struct {
		name  string
		value string
	}
	groups := map[string][]entry{}
	for _, key := range sortedKeys(contents) {
		var list []map[string]json.RawMessage
		if json.Unmarshal(contents[key], &list) != nil {
			continue
		}
		for _, item := range list {
			name, _ := rawString(item["name"])
			if name == "" || ignoreCookies[name] {
				continue
			}
			domain, _ := rawString(item["domain"])
			domain = NormalizeDomain(domain)
			if domain == "" {
				continue
			}
			value, _ := rawString(item["value"])
			groups[domain] = append(groups[domain], entry{name: name, value: value})
		}
	}

	out := map[string]string{}
	for domain, list := range groups {
		if len(list) == 0 {
			continue
		}
		// A snapshot that only carries the Cloudflare clearance cookie is not a
		// usable login state and must not create a site.
		allCloudflare := true
		for _, item := range list {
			if item.name != "cf_clearance" {
				allCloudflare = false
				break
			}
		}
		if allCloudflare {
			continue
		}
		parts := make([]string, 0, len(list))
		for _, item := range list {
			parts = append(parts, item.name+"="+item.value)
		}
		out[domain] = strings.Join(parts, ";")
	}
	return out, nil
}

func downloadPayload(ctx context.Context, cfg Config) (map[string]json.RawMessage, error) {
	if !ValidKey(cfg.Key) || strings.TrimSpace(cfg.Password) == "" {
		return nil, errors.New("CookieCloud参数不正确")
	}
	if cfg.EnableLocal {
		raw, err := os.ReadFile(LocalFile(cfg.DataDir, cfg.Key))
		if err != nil {
			return nil, errors.New("未从本地CookieCloud服务加载到cookie数据，请检查服务器设置、用户KEY及加密密码是否正确")
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(raw, &payload) != nil || payload == nil {
			return nil, errors.New("本地CookieCloud数据格式错误")
		}
		return payload, nil
	}

	host := NormalizeHost(cfg.Host)
	target := host + "/get/" + url.PathEscape(cfg.Key)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return errors.New("too many redirects")
				}
				if !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
					return errors.New("redirect host changed")
				}
				return nil
			},
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("CookieCloud请求失败，请检查服务器地址、用户KEY及加密密码是否正确")
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "light-media-cookiecloud/1")
	response, err := client.Do(request)
	if err != nil {
		return nil, errors.New("CookieCloud请求失败，请检查服务器地址、用户KEY及加密密码是否正确")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("远程同步CookieCloud失败，错误码：%d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, payloadLimit+1))
	if err != nil || len(raw) > payloadLimit {
		return nil, fmt.Errorf("从%s下载cookie数据错误：响应内容无效", host)
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return nil, fmt.Errorf("从%s下载cookie数据错误：响应不是JSON对象", host)
	}
	return payload, nil
}

// NormalizeHost returns the configured base URL with its trailing slash
// removed, falling back to the MoviePilot default.
func NormalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		host = DefaultHost
	}
	return strings.TrimRight(host, "/")
}

// ValidateHost checks the CookieCloud service base URL. Local servers are
// commonly on a LAN address, so private hosts are allowed; userinfo, queries
// and fragments are not, because the key is carried in the path.
func ValidateHost(host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil
	}
	u, err := url.Parse(host)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("CookieCloud服务地址必须是 HTTP 或 HTTPS 地址")
	}
	return nil
}

// ValidKey reports whether a key can safely identify a local snapshot file.
func ValidKey(key string) bool {
	return cookieKeyPattern.MatchString(strings.TrimSpace(key))
}

// LocalFile is the snapshot path shared by the local server and synchronizer.
func LocalFile(dataDir, uuid string) string {
	return filepath.Join(dataDir, "cookies", uuid+".json")
}

// ReadLocal returns the stored encrypted document for one key.
func ReadLocal(dataDir, uuid string) ([]byte, error) {
	return os.ReadFile(LocalFile(dataDir, uuid))
}

// SaveLocal writes {"encrypted": ...} and verifies the read-back, matching the
// original update endpoint's action=done/error contract.
func SaveLocal(dataDir, uuid, encrypted string) error {
	if !ValidKey(uuid) {
		return errors.New("uuid无效")
	}
	if encrypted == "" {
		return errors.New("encrypted不能为空")
	}
	dir := filepath.Join(dataDir, "cookies")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	content, err := json.Marshal(map[string]string{"encrypted": encrypted})
	if err != nil {
		return err
	}
	path := LocalFile(dataDir, uuid)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return err
	}
	readBack, err := os.ReadFile(path)
	if err != nil || string(readBack) != string(content) {
		return errors.New("CookieCloud数据写入校验失败")
	}
	return nil
}

// DecodeStored returns the decrypted cookie_data object from a stored
// snapshot. A password mismatch or a payload without cookie_data yields nil,
// exactly like get_decrypted_cookie_data.
func DecodeStored(raw []byte, uuid, password string) (map[string]any, error) {
	var payload map[string]json.RawMessage
	if json.Unmarshal(raw, &payload) != nil || payload == nil {
		return nil, errors.New("CookieCloud数据格式错误")
	}
	encrypted, _ := rawString(payload["encrypted"])
	if encrypted == "" {
		return nil, errors.New("未获取到cookie密文")
	}
	plain, err := Decrypt(encrypted, Passphrase(uuid, password))
	if err != nil {
		// get_decrypted_cookie_data catches decryption and JSON failures and
		// returns None; only the stored file format is a server error.
		return nil, nil
	}
	var decoded map[string]any
	if json.Unmarshal(plain, &decoded) != nil {
		return nil, nil
	}
	if _, ok := decoded["cookie_data"]; !ok {
		return nil, nil
	}
	return decoded, nil
}

// NormalizeDomain mirrors StringUtils.get_url_domain (last two labels, plus the
// known multi-label special cases). Cookie domains from the browser extension
// often have a leading dot, which is removed before grouping.
func NormalizeDomain(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return ""
	}
	if strings.Contains(value, "://") {
		u, err := url.Parse(value)
		if err != nil {
			return ""
		}
		value = u.Hostname()
	} else {
		if idx := strings.IndexAny(value, "/?#"); idx >= 0 {
			value = value[:idx]
		}
		if host, _, err := net.SplitHostPort(value); err == nil {
			value = host
		} else if strings.Count(value, ":") == 1 {
			if idx := strings.LastIndex(value, ":"); idx > 0 {
				value = value[:idx]
			}
		}
		value = strings.TrimPrefix(value, ".")
	}
	value = strings.Trim(value, ".")
	if value == "" {
		return ""
	}
	if net.ParseIP(value) != nil {
		return value
	}
	for _, special := range []string{"u2.dmhy.org", "pt.ecust.pp.ua", "pt.gtkpw.xyz", "pt.gtk.pw"} {
		if strings.Contains(value, special) {
			return special
		}
	}
	// Do not strip "www." before the label-count check: MoviePilot's
	// get_url_domain returns the whole netloc for four-label hosts such as
	// www.example.co.uk, while a three-label www.pttime.org becomes
	// pttime.org. Leading dots are the only browser-side decoration removed.
	parts := strings.Split(value, ".")
	if len(parts) > 3 {
		return value
	}
	if len(parts) >= 2 {
		return strings.Join(parts[len(parts)-2:], ".")
	}
	return value
}

// Blacklisted compares blacklist entries after the same domain normalization
// used by the original (so a scheme/path-qualified entry still matches).
func Blacklisted(blacklist, domain string) bool {
	want := NormalizeDomain(domain)
	if want == "" {
		return false
	}
	for _, item := range strings.Split(blacklist, ",") {
		if NormalizeDomain(item) == want {
			return true
		}
	}
	return false
}

func sortedKeys(values map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func rawString(raw json.RawMessage) (string, bool) {
	raw = bytesTrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	if raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}
		return value, true
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	switch typed := value.(type) {
	case json.Number:
		return typed.String(), true
	case float64:
		if typed == math.Trunc(typed) && math.Abs(typed) < 1e15 {
			return strconv.FormatInt(int64(typed), 10), true
		}
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(typed), true
	case string:
		return typed, true
	default:
		return fmt.Sprint(typed), true
	}
}

func bytesTrimSpace(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.TrimSpace(string(raw)))
}
