package app

import (
	"compress/gzip"
	"crypto/hmac"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"light-media/internal/cookiecloud"
)

// The CookieCloud browser extension talks to this root-mounted API, not to
// /api. It is intentionally outside the session gate: the extension has no
// login. The optional X-CookieCloud-Auth header is the shared-secret guard.
var cookieUUIDPattern = regexp.MustCompile(`^[a-zA-Z0-9]{5,128}$`)

// A browser CookieCloud payload is normally far below this bound. Keeping the
// synchronous update/decrypt path bounded avoids holding an HTTP response for
// seconds when a client uploads a huge request.
const cookieCloudMaxPayload = 8 << 20

func (a *App) cookieCloudHTTP(w http.ResponseWriter, r *http.Request) {
	// The CookieCloud extension runs in a browser context and the official
	// server answers with permissive CORS. The upload key/uuid remains the
	// secret; the optional X-CookieCloud-Auth header can add a shared secret.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-CookieCloud-Auth")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	settings := a.Settings()
	if !settings.CookieCloudEnableLocal {
		writeCookieCloudDetail(w, http.StatusBadRequest, "本地CookieCloud服务器未启用")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/cookiecloud")
	switch {
	case path == "" || path == "/":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeCookieCloudDetail(w, http.StatusMethodNotAllowed, "方法不允许")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "Hello MoviePilot! COOKIECLOUD API ROOT = /cookiecloud")
	case path == "/update":
		if r.Method != http.MethodPost {
			writeCookieCloudDetail(w, http.StatusMethodNotAllowed, "方法不允许")
			return
		}
		if !cookieCloudUpdateAuthorized(r, settings.CookieCloudAuthHeader) {
			writeCookieCloudDetail(w, http.StatusForbidden, "CookieCloud认证失败")
			return
		}
		a.cookieCloudUpdate(w, r)
	case strings.HasPrefix(path, "/get/"):
		uuid := strings.TrimPrefix(path, "/get/")
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeCookieCloudDetail(w, http.StatusMethodNotAllowed, "方法不允许")
			return
		}
		a.cookieCloudGet(w, r, uuid)
	default:
		writeCookieCloudDetail(w, http.StatusNotFound, "Item not found")
	}
}

func cookieCloudUpdateAuthorized(r *http.Request, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return true
	}
	provided := strings.TrimSpace(r.Header.Get("X-CookieCloud-Auth"))
	return hmac.Equal([]byte(provided), []byte(expected))
}

func (a *App) cookieCloudUpdate(w http.ResponseWriter, r *http.Request) {
	raw, err := cookieCloudBody(w, r)
	if err != nil {
		writeCookieCloudDetail(w, http.StatusBadRequest, "请求内容无效或过大")
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		writeCookieCloudDetail(w, http.StatusBadRequest, "请求内容必须是JSON对象")
		return
	}
	uuid, ok := cookieCloudString(fields["uuid"])
	if !ok || utf8.RuneCountInString(uuid) < 5 || !cookieUUIDPattern.MatchString(uuid) {
		writeCookieCloudDetail(w, http.StatusBadRequest, "uuid无效")
		return
	}
	encrypted, ok := cookieCloudString(fields["encrypted"])
	if !ok || encrypted == "" {
		writeCookieCloudDetail(w, http.StatusBadRequest, "encrypted不能为空")
		return
	}
	if len(encrypted) > cookieCloudMaxPayload {
		writeCookieCloudDetail(w, http.StatusBadRequest, "encrypted超过8MiB上限")
		return
	}
	if err := cookiecloud.SaveLocal(a.Dir, uuid, encrypted); err != nil {
		writeCookieCloudDetail(w, http.StatusInternalServerError, "CookieCloud数据保存失败")
		return
	}
	writeCookieCloudJSON(w, http.StatusOK, map[string]string{"action": "done"})
}

func (a *App) cookieCloudGet(w http.ResponseWriter, r *http.Request, uuid string) {
	if !cookieUUIDPattern.MatchString(uuid) {
		writeCookieCloudDetail(w, http.StatusBadRequest, "uuid无效")
		return
	}
	raw, err := cookiecloud.ReadLocal(a.Dir, uuid)
	if err != nil {
		writeCookieCloudDetail(w, http.StatusNotFound, "Item not found")
		return
	}
	if r.Method == http.MethodGet {
		writeCookieCloudRaw(w, http.StatusOK, raw)
		return
	}
	body, err := cookieCloudBody(w, r)
	if err != nil {
		writeCookieCloudDetail(w, http.StatusBadRequest, "请求内容无效或过大")
		return
	}
	if len(strings.TrimSpace(string(body))) == 0 || strings.TrimSpace(string(body)) == "null" {
		writeCookieCloudRaw(w, http.StatusOK, raw)
		return
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		writeCookieCloudDetail(w, http.StatusBadRequest, "请求内容必须是JSON对象")
		return
	}
	password, ok := cookieCloudString(fields["password"])
	if !ok {
		writeCookieCloudDetail(w, http.StatusBadRequest, "缺少password字段")
		return
	}
	decoded, err := cookiecloud.DecodeStored(raw, uuid, password)
	if err != nil {
		// get_decrypted_cookie_data returns null for a wrong password; a corrupt
		// stored payload is a server-side error.
		if cookieCloudStoredServerError(err) {
			writeCookieCloudDetail(w, http.StatusInternalServerError, "CookieCloud数据格式错误")
			return
		}
		writeCookieCloudJSON(w, http.StatusOK, nil)
		return
	}
	writeCookieCloudJSON(w, http.StatusOK, decoded)
}

func cookieCloudStoredServerError(err error) bool {
	switch err.Error() {
	case "CookieCloud数据格式错误", "未获取到cookie密文":
		return true
	}
	return false
}

func cookieCloudBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	body := http.MaxBytesReader(w, r.Body, cookieCloudMaxPayload+(2<<20))
	var reader io.Reader = body
	for _, encoding := range r.Header.Values("Content-Encoding") {
		if strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
			gz, err := gzip.NewReader(body)
			if err != nil {
				return nil, err
			}
			defer gz.Close()
			reader = gz
			break
		}
	}
	return io.ReadAll(io.LimitReader(reader, cookieCloudMaxPayload+(2<<20)))
}

func cookieCloudString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func writeCookieCloudDetail(w http.ResponseWriter, status int, detail string) {
	writeCookieCloudJSON(w, status, map[string]string{"detail": detail})
}

func writeCookieCloudJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeCookieCloudRaw(w http.ResponseWriter, status int, raw []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
