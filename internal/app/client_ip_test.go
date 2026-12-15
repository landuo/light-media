package app

import (
	"net/http/httptest"
	"testing"
)

func TestLoginClientHostTrustsForwardedHeadersOnlyFromConfiguredProxy(t *testing.T) {
	var trusted []string
	makeRequest := func(remote, xff string) string {
		r := httptest.NewRequest("POST", "/api/auth/login", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return loginClientHost(r, trusted)
	}
	cases := []struct {
		name, remote, xff string
		trusted           []string
		want              string
	}{
		{"unconfigured remote proxy is not trusted", "192.0.2.10:1234", "198.51.100.7", nil, "192.0.2.10"},
		{"unconfigured loopback proxy is trusted", "127.0.0.1:1234", "198.51.100.7", nil, "198.51.100.7"},
		{"unconfigured loopback IPv6 proxy is trusted", "[::1]:1234", "198.51.100.7", nil, "198.51.100.7"},
		{"trusted CIDR uses forwarded client", "192.0.2.10:1234", "198.51.100.7", []string{"192.0.2.0/24"}, "198.51.100.7"},
		{"trusted single address", "192.0.2.10:1234", "198.51.100.7", []string{"192.0.2.10"}, "198.51.100.7"},
		{"rightmost untrusted wins", "192.0.2.10:1234", "198.51.100.7, 203.0.113.9", []string{"192.0.2.0/24", "203.0.113.0/24"}, "198.51.100.7"},
		{"malformed forwarded header falls back to peer", "192.0.2.10:1234", "not-an-address", []string{"192.0.2.0/24"}, "192.0.2.10"},
		{"ipv6 peer and client", "[2001:db8::10]:1234", "2001:db8::20", []string{"2001:db8::10"}, "2001:db8::20"},
	}
	for _, c := range cases {
		trusted = c.trusted
		if got := makeRequest(c.remote, c.xff); got != c.want {
			t.Fatalf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestValidateSettingsRejectsInvalidTrustedProxy(t *testing.T) {
	if err := validateSettings(Settings{TrustedProxies: []string{"not-an-address"}}); err == nil {
		t.Fatal("invalid trusted proxy was accepted")
	}
	if err := validateSettings(Settings{TrustedProxies: []string{"192.168.1.0/24"}}); err != nil {
		t.Fatalf("valid trusted proxy rejected: %v", err)
	}
}

func TestLoginRateLimitSeparatesTrustedForwardedClients(t *testing.T) {
	a := newTestApp(t)
	setupTestAdmin(t, a)
	a.cfgMu.Lock()
	a.config.TrustedProxies = []string{"192.0.2.0/24"}
	a.cfgMu.Unlock()
	a.invalidateSettings()
	fail := func(forwarded string) int {
		w := proxyRequest(t, a.Handler(), "POST", "/light-media/api/auth/login",
			`{"username":"wrong","password":"not-the-password"}`, "https://media.example.invalid:28443", nil,
			map[string]string{"X-Forwarded-For": forwarded})
		return w.Code
	}
	for i := 0; i < 10; i++ {
		if code := fail("198.51.100.1"); code != 401 {
			t.Fatalf("failure %d: got %d want 401", i, code)
		}
	}
	if code := fail("198.51.100.1"); code != 429 {
		t.Fatalf("exhausted client: got %d want 429", code)
	}
	if code := fail("198.51.100.2"); code != 401 {
		t.Fatalf("second forwarded client shared the first client's budget: %d", code)
	}
}

func TestLoginClientHostIgnoresRealIPHeader(t *testing.T) {
	r := httptest.NewRequest("POST", "/api/auth/login", nil)
	r.RemoteAddr = "192.0.2.10:1234"
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	r.Header.Set("X-Real-IP", "203.0.113.5")
	if got := loginClientHost(r, []string{"192.0.2.0/24"}); got != "198.51.100.7" {
		t.Fatalf("X-Real-IP replaced the forwarded client: %q", got)
	}
}
