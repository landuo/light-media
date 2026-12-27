package sites

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const (
	pttTestID      = "133105"
	pttTestPasskey = "0123456789abcdef0123456789abcdef"
	pttTestUID     = "123456"
	pttTestCookie  = "synthetic-cookie"
)

func pttTestDetailsPage(anchors ...string) []byte {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><body><a href="logout.php">退出</a>`)
	for _, anchor := range anchors {
		b.WriteString(`<a href="` + strings.ReplaceAll(anchor, "&", "&amp;") + `">下载</a>`)
	}
	b.WriteString(`</body></html>`)
	return []byte(b.String())
}

func pttTestLink(extra string) string {
	return "download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + extra
}

func pttTestClient(t *testing.T, base string) *Client {
	t.Helper()
	c, err := New(Config{ID: "ptt", Kind: "nexusphp", BaseURL: base, Cookie: pttTestCookie, UserAgent: "SyntheticBrowser/1.0"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPTTimeDownloadHost(t *testing.T) {
	for _, raw := range []string{"https://www.pttime.org", "https://pttime.org", "https://www.pttime.top", "https://pttime.top"} {
		u, err := url.Parse(raw)
		if err != nil || !pttDownloadHost(u) {
			t.Errorf("PTTime host rejected: %s", raw)
		}
	}
	for _, raw := range []string{"https://pttime.org.evil.invalid", "https://evilpttime.org", "https://www.pttime.top.evil.invalid", "https://example.com"} {
		u, _ := url.Parse(raw)
		if pttDownloadHost(u) {
			t.Errorf("non-PTTime host accepted: %s", raw)
		}
	}
}

func TestPTTimeTorrentUsesDetailPasskeyLink(t *testing.T) {
	for _, tc := range []struct {
		name         string
		base         string
		anchor       string
		wantUID      string
		subscription bool
	}{
		{"main-host", "https://www.pttime.org", pttTestLink("&uid=" + pttTestUID), pttTestUID, false},
		{"alternate-host-subscription", "https://www.pttime.top", pttTestLink("&uid=" + pttTestUID), pttTestUID, true},
		{"bare-host-passkey-only", "https://pttime.org", pttTestLink(""), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := pttTestClient(t, tc.base)
			base, err := url.Parse(tc.base)
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme != "https" || !strings.EqualFold(r.URL.Hostname(), base.Hostname()) {
					t.Errorf("request left configured origin: %s", r.URL.Host)
				}
				if r.Header.Get("Cookie") != pttTestCookie || r.Header.Get("User-Agent") != "SyntheticBrowser/1.0" {
					t.Error("wrong authentication or user agent")
				}
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/details.php":
					if r.Method != http.MethodGet || r.URL.RawQuery != "id="+pttTestID {
						t.Errorf("wrong detail request: %s %s", r.Method, r.URL.RawQuery)
					}
					return response(pttTestDetailsPage("download.php?id="+pttTestID, tc.anchor), 200), nil
				case "/download.php":
					q := r.URL.Query()
					if q.Get("id") != pttTestID || q.Get("passkey") != pttTestPasskey || q.Get("uid") != tc.wantUID {
						t.Errorf("wrong passkey link components: id=%q uid=%q", q.Get("id"), q.Get("uid"))
					}
					if tc.wantUID == "" {
						if len(q) != 2 {
							t.Errorf("unrequested uid reached download: %v", q)
						}
					} else if len(q) != 3 {
						t.Errorf("download query keys = %v", q)
					}
					return response(validTorrent(), 200), nil
				default:
					t.Errorf("unexpected request path: %s", r.URL.Path)
					return response(nil, http.StatusInternalServerError), nil
				}
			})

			var b []byte
			if tc.subscription {
				b, err = c.SubscriptionTorrent(context.Background(), pttTestID)
			} else {
				b, err = c.Torrent(context.Background(), pttTestID)
			}
			if err != nil || !bytes.Equal(b, validTorrent()) {
				t.Fatalf("PTTime material: %v", err)
			}
			if len(paths) != 2 || paths[0] != "/details.php" || paths[1] != "/download.php" {
				t.Fatalf("requests = %v, want detail then download", paths)
			}
		})
	}
}

func TestPTTimeTorrentRejectsUnsafeDetailLinks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		anchor string
		want   string
	}{
		{"ordinary-link-only", "download.php?id=" + pttTestID, "site_download_link_missing"},
		{"wrong-id", "download.php?id=133106&passkey=" + pttTestPasskey + "&uid=" + pttTestUID, "site_download_link_missing"},
		{"subpath", "nested/download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&uid=" + pttTestUID, "site_download_link_missing"},
		{"foreign-host", "https://evil.invalid/download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"foreign-suffix", "https://www.pttime.org.evil.invalid/download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"userinfo", "https://user@www.pttime.org/download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"fragment", pttTestLink("&uid="+pttTestUID) + "#fragment", "site_unsafe_download_link"},
		{"missing-passkey", "download.php?id=" + pttTestID + "&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"empty-passkey", "download.php?id=" + pttTestID + "&passkey=&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"short-passkey", "download.php?id=" + pttTestID + "&passkey=synthetic&uid=" + pttTestUID, "site_unsafe_download_link"},
		{"extra-parameter", pttTestLink("&uid=" + pttTestUID + "&foo=bar"), "site_unsafe_download_link"},
		{"extra-parameter-without-uid", "download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&foo=bar", "site_unsafe_download_link"},
		{"duplicate-passkey", pttTestLink("&passkey=" + pttTestPasskey + "&uid=" + pttTestUID), "site_unsafe_download_link"},
		{"duplicate-uid", "download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&uid=" + pttTestUID + "&uid=654321", "site_unsafe_download_link"},
		{"non-numeric-uid", pttTestLink("&uid=abc123"), "site_unsafe_download_link"},
		{"empty-uid", pttTestLink("&uid="), "site_unsafe_download_link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := pttTestClient(t, "https://www.pttime.org")
			requests := 0
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.URL.Path != "/details.php" {
					t.Errorf("unsafe link triggered %s", r.URL.Path)
					return response(nil, http.StatusInternalServerError), nil
				}
				return response(pttTestDetailsPage(tc.anchor), 200), nil
			})
			_, err := c.Torrent(context.Background(), pttTestID)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %s", err, tc.want)
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want only the detail page", requests)
			}
			if strings.Contains(err.Error(), pttTestPasskey) {
				t.Fatal("passkey leaked through error")
			}
		})
	}
}

func TestPTTimeDetailsWithoutSessionMarkerDoesNotDownload(t *testing.T) {
	c := pttTestClient(t, "https://www.pttime.org")
	requests := 0
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path != "/details.php" {
			t.Errorf("unsigned page triggered %s", r.URL.Path)
			return response(nil, http.StatusInternalServerError), nil
		}
		return response([]byte(`<html><body><a href="`+pttTestLink("&uid="+pttTestUID)+`">下载</a></body></html>`), 200), nil
	})
	_, err := c.Torrent(context.Background(), pttTestID)
	if err == nil || err.Error() != "site_authentication_or_template_changed" {
		t.Fatalf("error = %v, want session marker failure", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want only the detail page", requests)
	}
}

func TestPTTimePasskeyDownloadStillRejectsRedirects(t *testing.T) {
	c := pttTestClient(t, "https://www.pttime.org")
	requests := 0
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		switch r.URL.Path {
		case "/details.php":
			return response(pttTestDetailsPage(pttTestLink("&uid="+pttTestUID)), 200), nil
		case "/download.php":
			res := response(nil, http.StatusFound)
			res.Header.Set("Location", "https://evil.invalid/torrent")
			return res, nil
		default:
			t.Errorf("unexpected redirect follow: %s", r.URL.Path)
			return response(nil, http.StatusInternalServerError), nil
		}
	})
	_, err := c.SubscriptionTorrent(context.Background(), pttTestID)
	if err == nil || err.Error() != "site_redirect_blocked" {
		t.Fatalf("error = %v, want blocked redirect", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want detail and download only", requests)
	}
}

func TestNonPTTGenericDownloadDoesNotFetchDetails(t *testing.T) {
	c, err := New(Config{ID: "generic", Kind: "nexusphp", BaseURL: "https://example.com", Cookie: "synthetic-cookie"})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Path != "/download.php" || r.URL.RawQuery != "id="+pttTestID {
			t.Errorf("unexpected generic request: %s", r.URL.Path)
			return response(nil, http.StatusInternalServerError), nil
		}
		return response(validTorrent(), 200), nil
	})
	if b, err := c.Torrent(context.Background(), pttTestID); err != nil || !bytes.Equal(b, validTorrent()) {
		t.Fatalf("generic material: %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want bare download only", requests)
	}
}

func TestHHanPasskeyLinkRejectsUIDAndUnknownParameters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		anchor string
	}{
		{"uid-not-allowed", pttTestLink("&uid=" + pttTestUID)},
		{"extra-parameter-with-uid", pttTestLink("&uid=" + pttTestUID + "&foo=bar")},
		{"extra-parameter-without-uid", "download.php?id=" + pttTestID + "&passkey=" + pttTestPasskey + "&foo=bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{ID: "hhan", Kind: "hhanclub", BaseURL: "https://hhanclub.net", Cookie: pttTestCookie})
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.URL.Path != "/details.php" {
					t.Errorf("unsafe HHan link triggered %s", r.URL.Path)
					return response(nil, http.StatusInternalServerError), nil
				}
				return response(pttTestDetailsPage(tc.anchor), 200), nil
			})
			_, err = c.Torrent(context.Background(), pttTestID)
			if err == nil || err.Error() != "site_unsafe_download_link" {
				t.Fatalf("error = %v, want unsafe link rejection", err)
			}
			if requests != 1 {
				t.Fatalf("requests = %d, want only the detail page", requests)
			}
			if strings.Contains(err.Error(), pttTestPasskey) {
				t.Fatal("passkey leaked through error")
			}
		})
	}
}
