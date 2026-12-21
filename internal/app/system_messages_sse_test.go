package app

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSystemMessageHTTPRejectsBadOriginAndAnonymous(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	if w := callTest(t, h, "GET", "/api/system/message", "", nil, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous stream status = %d", w.Code)
	}
	cookie := setupTestAdmin(t, a)
	for _, tc := range []struct {
		name   string
		origin string
		site   string
	}{
		{name: "missing origin and fetch metadata"},
		{name: "cross-site fetch metadata", site: "cross-site"},
		{name: "foreign origin", origin: "http://evil.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/system/message", nil)
			req.AddCookie(cookie)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.site != "" {
				req.Header.Set("Sec-Fetch-Site", tc.site)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
		})
	}
}

func readSystemMessageStream(t *testing.T, srv *httptest.Server, cookie *http.Cookie, query string, d time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/system/message"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status = %d, content-type = %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil && ctx.Err() == nil {
		t.Fatalf("read stream: %v", err)
	}
	return string(body)
}

func TestSystemMessageStreamHeartbeatAndSharedFIFO(t *testing.T) {
	a := newTestApp(t)
	cookie := setupTestAdmin(t, a)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	// Nothing queued: only SSE comment heartbeats, no empty data events.
	idle := readSystemMessageStream(t, srv, cookie, "", 250*time.Millisecond)
	if !strings.Contains(idle, ": heartbeat\n\n") || strings.Contains(idle, "data:") {
		t.Fatalf("idle stream frames = %q", idle)
	}

	a.systemMessages.put("plugin", nil, "first message", nil, time.Now())
	a.systemMessages.put("system", nil, "second message", nil, time.Now())
	// role is an ignored compatibility argument: both streams share one FIFO.
	first := readSystemMessageStream(t, srv, cookie, "?role=user", 250*time.Millisecond)
	if !strings.Contains(first, `"text":"first message"`) || !strings.Contains(first, `"type":"plugin"`) || strings.Contains(first, "second message") {
		t.Fatalf("first stream frames = %q", first)
	}
	second := readSystemMessageStream(t, srv, cookie, "?role=user", 250*time.Millisecond)
	if !strings.Contains(second, `"text":"second message"`) || strings.Contains(second, "first message") {
		t.Fatalf("second stream frames = %q", second)
	}
	if raw := a.systemMessages.get("system"); len(raw) != 0 {
		t.Fatalf("stream consumed too many messages: %q", raw)
	}
}

func TestSystemMessageStreamEndsOnLogoutWithoutTakingMessage(t *testing.T) {
	a := newTestApp(t)
	cookie := setupTestAdmin(t, a)
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/system/message", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookie)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, ": heartbeat") {
		t.Fatalf("first keepalive line = %q, %v", line, err)
	}

	// Queue a message after the first tick, then log out through the real API.
	a.systemMessages.put("system", nil, "after logout", nil, time.Now())
	logout, err := http.NewRequest(http.MethodPost, srv.URL+"/api/auth/logout", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	logout.AddCookie(cookie)
	logout.Header.Set("Origin", srv.URL)
	logout.Header.Set("Content-Type", "application/json")
	logoutResp, err := http.DefaultClient.Do(logout)
	if err != nil {
		t.Fatalf("logout request: %v", err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d", logoutResp.StatusCode)
	}

	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, reader)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("stream survived logout past one heartbeat interval")
	}
	// The auth check runs before taking a message, so logout must not consume it.
	if raw := a.systemMessages.get("system"); len(raw) == 0 || !bytes.Contains(raw, []byte("after logout")) {
		t.Fatalf("logout consumed a queued message: %q", raw)
	}
}
