// Package sites implements native PT adapters and the standard NexusPHP protocol.
// Secret-bearing torrent URLs are resolved only inside Torrent and never appear
// in Resource or errors.
package sites

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"light-media/internal/logging"
	"light-media/internal/metainfo"
	"light-media/internal/networkproxy"
)

type Config struct {
	// Injected from the encrypted host site options; never serialized by Config.
	MessageToken string `json:"-"`
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	BaseURL      string `json:"base_url"`
	Cookie       string `json:"cookie,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	UserAgent    string `json:"ua,omitempty"`
	Timeout      int    `json:"timeout,omitempty"`
}

type Resource struct {
	sourceRecord *sourceTorrentRecord
	// A plugin override's complete source TorrentInfo remains private to this
	// fresh host operation. It is not a fetched torrent/material receipt and is
	// never exposed in public Resource JSON or cached as a credential-bearing URL.
	ModuleSourceFields json.RawMessage `json:"-"`
	ModuleMediaFields  json.RawMessage `json:"-"`
	HitAndRun          bool            `json:"hit_and_run"`
	Labels             []string        `json:"labels,omitempty"`
	SourceSubtitle     *string         `json:"source_subtitle,omitempty"`
	PriorityOrder      int             `json:"pri_order,omitempty"`
	ID                 string          `json:"id"`
	SiteID             string          `json:"site_id"`
	Title              string          `json:"title"`
	Subtitle           string          `json:"subtitle"`
	Size               int64           `json:"size"`
	Seeders            int             `json:"seeders"`
	Leechers           int             `json:"leechers"`
	PublishedAt        string          `json:"published_at"`
	DownloadFactor     float64         `json:"download_factor"`
	UploadFactor       float64         `json:"upload_factor"`
	PromotionEnd       string          `json:"promotion_end"`
	Free               bool            `json:"free"`
	DetailsURL         string          `json:"details_url"`
	Hash               string          `json:"hash,omitempty"`
	Resolution         string          `json:"resolution"`
	Codec              string          `json:"codec"`
	Source             string          `json:"source"`
}

type SearchResult struct {
	Resources []Resource `json:"resources"`
	Page      int        `json:"page"`
	HasMore   bool       `json:"has_more"`
}

type Client struct {
	closeProxyTransport func()
	requestGuard        func(context.Context) error
	config              Config
	base                *url.URL
	http                *http.Client
}

var numericID = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
var imdbID = regexp.MustCompile(`^tt[0-9]+$`)
var configID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

const htmlLimit = 8 << 20
const torrentLimit = 32 << 20

func NewWithProxy(c Config, proxy networkproxy.Config) (*Client, error) {
	client, err := New(c)
	if err != nil {
		return nil, err
	}
	if proxy.HTTP == "" && proxy.HTTPS == "" {
		return client, nil
	}
	transport, err := proxy.Transport(nil)
	if err != nil {
		return nil, err
	}
	client.http.Transport = logging.Transport(transport)
	client.closeProxyTransport = transport.(interface{ CloseIdleConnections() }).CloseIdleConnections
	return client, nil
}

func (c *Client) CloseIdleConnections() {
	if c.closeProxyTransport != nil {
		c.closeProxyTransport()
	}
}

func New(c Config) (*Client, error) {
	switch c.Kind {
	case "mteam", "hhanclub", "ubits", "jiayuan", "1ptba", "nexusphp", "rousi":
	default:
		return nil, errors.New("site_unsupported_kind")
	}
	if !configID.MatchString(c.ID) || strings.ContainsAny(c.Cookie+c.APIKey+c.MessageToken, "\r\n") || !validUserAgent(c.UserAgent) || c.Timeout < 0 || c.Timeout > 120 {
		return nil, errors.New("site_invalid_config")
	}
	if c.Kind == "nexusphp" {
		origin, err := NormalizeNexusPHPOrigin(c.BaseURL)
		if err != nil {
			return nil, err
		}
		c.BaseURL = origin
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("site_invalid_origin")
	}
	// Plain HTTP is available solely for local test fixtures. Production PT
	// authentication must not travel over an unencrypted connection.
	if u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, errors.New("site_https_required")
	}
	if c.Kind == "mteam" {
		if c.APIKey == "" {
			return nil, errors.New("site_api_key_required")
		}
		if !mteamAPI(u) {
			return nil, errors.New("site_mteam_origin_not_allowed")
		}
	} else if c.Kind == "rousi" {
		if !rousiOrigin(u) {
			return nil, errors.New("site_rousi_origin_not_allowed")
		}
	} else if c.Cookie == "" {
		return nil, errors.New("site_cookie_required")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	timeout := 25 * time.Second
	if c.Timeout > 0 {
		timeout = time.Duration(c.Timeout) * time.Second
	}
	var transport http.RoundTripper
	if c.Kind == "nexusphp" {
		transport = publicSiteTransport()
	}
	return &Client{config: c, base: u, http: &http.Client{
		Timeout:       timeout,
		Transport:     logging.Transport(transport),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Search accepts a one-based page. Zero selects the first page.
func (c *Client) Search(ctx context.Context, query string, page int) (SearchResult, error) {
	ctx = logging.SiteContext(ctx, c.config.ID)
	if len(query) > 512 || page > 10000 {
		return SearchResult{}, errors.New("site_invalid_search")
	}
	if page <= 0 {
		page = 1
	}
	ctx, _ = logging.Target(ctx, "site")
	if c.config.Kind == "mteam" {
		return c.searchMTeam(ctx, query, page)
	}
	if c.config.Kind == "rousi" {
		return c.searchRousi(ctx, query, page)
	}
	u := c.endpoint("torrents.php")
	q := url.Values{"search": {query}, "page": {strconv.Itoa(page - 1)}, "search_area": {"0"}, "search_mode": {"0"}}
	// Nexus' IMDb search area is only valid for an exact IMDb identifier.
	if imdbID.MatchString(query) {
		q.Set("search_area", "4")
	}
	u.RawQuery = q.Encode()
	b, _, err := c.request(ctx, http.MethodGet, u, nil, c.auth(), htmlLimit)
	if err != nil {
		return SearchResult{}, err
	}
	return c.parseHTML(b, u, page)
}

// Torrent takes a stable numeric site ID, never a caller supplied URL. The
// tracker passkey remains in metainfo and is delivered only to the downloader.
func (c *Client) Torrent(ctx context.Context, resourceID string) ([]byte, error) {
	return c.torrent(ctx, resourceID, false, false)
}

// SubscriptionTorrent keeps local admission failures distinct from a tracker
// response that conclusively failed to supply material.
func (c *Client) SubscriptionTorrent(ctx context.Context, resourceID string) ([]byte, error) {
	return c.torrent(ctx, resourceID, false, true)
}

// BrushTorrent adds only the ordinary NexusPHP download-tip bypass requested
// by BrushFlow. Specialized material providers retain their own token paths.
func (c *Client) BrushTorrent(ctx context.Context, resourceID string, skipTips bool) ([]byte, error) {
	return c.torrent(ctx, resourceID, skipTips, false)
}

func (c *Client) torrent(ctx context.Context, resourceID string, skipTips, subscription bool) ([]byte, error) {
	ctx = logging.SiteContext(ctx, c.config.ID)
	ctx, _ = logging.Target(ctx, "material")
	u, headers, err := c.torrentRequest(ctx, resourceID, skipTips)
	if err != nil {
		return nil, err
	}
	b, redirect, err := c.request(ctx, http.MethodGet, u, nil, headers, torrentLimit)
	if err != nil && redirect != "" && c.config.Kind == "mteam" {
		next, e := url.Parse(redirect)
		if e != nil || len(redirect) > 8192 {
			return nil, errors.New("site_invalid_material_redirect")
		}
		next = u.ResolveReference(next)
		if !c.allowedMaterial(next) {
			return nil, errors.New("site_material_redirect_blocked")
		}
		u, headers = next, nil
		b, _, err = c.request(ctx, http.MethodGet, u, nil, headers, torrentLimit)
	}
	if err != nil {
		var response *siteHTTPResponseError
		if subscription && errors.As(err, &response) && subscriptionMaterialHTTPFailure(response.status) {
			return nil, markSubscriptionMaterialFailure(err)
		}
		return nil, err
	}
	if subscription {
		b, err = c.confirmSubscriptionTorrent(ctx, u, headers, b)
		if err != nil {
			return nil, err
		}
	}
	if _, err = metainfo.ProductInspect(b); err != nil {
		err = errors.New("site_invalid_metainfo")
		if subscription && !bytes.HasPrefix(b, []byte("magnet:")) {
			err = markSubscriptionMaterialFailure(err)
		}
		return nil, err
	}
	return b, nil
}

func (c *Client) torrentRequest(ctx context.Context, resourceID string, skipTips bool) (*url.URL, map[string]string, error) {
	if !numericID.MatchString(resourceID) {
		return nil, nil, errors.New("site_invalid_resource_id")
	}
	switch c.config.Kind {
	case "mteam":
		u, err := c.mteamTorrentURL(ctx, resourceID)
		return u, nil, err // The signed URL and CDN never receive API credentials.
	case "rousi":
		u, err := c.rousiTorrentURL(ctx, resourceID)
		return u, nil, err
	case "hhanclub":
		u, err := c.hhanTorrentURL(ctx, resourceID)
		return u, c.auth(), err
	default:
		// PTTime redirects bare download.php links to a notice page; its detail
		// page carries the same-origin passkey/uid link that returns the torrent.
		if pttDownloadHost(c.base) {
			u, err := c.pttTorrentURL(ctx, resourceID)
			return u, c.auth(), err
		}
		u := c.endpoint("download.php")
		query := url.Values{"id": {resourceID}}
		if skipTips {
			query.Set("letdown", "1")
		}
		u.RawQuery = query.Encode()
		return u, c.auth(), nil
	}
}

func (c *Client) endpoint(path string) *url.URL {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/" + path
	u.RawPath, u.RawQuery, u.Fragment = "", "", ""
	return &u
}

func (c *Client) auth() map[string]string {
	if c.config.Kind == "mteam" {
		return map[string]string{"x-api-key": c.config.APIKey, "Content-Type": "application/json"}
	}
	return map[string]string{"Cookie": c.config.Cookie}
}

func (c *Client) request(ctx context.Context, method string, u *url.URL, body []byte, headers map[string]string, limit int64) ([]byte, string, error) {
	return c.requestHTTP(ctx, method, u, body, headers, limit, nil, nil)
}

func (c *Client) requestWithBrushReply(ctx context.Context, method string, u *url.URL, body []byte, headers map[string]string, limit int64, reply *BrushRecipeResponse) ([]byte, string, error) {
	return c.requestHTTP(ctx, method, u, body, headers, limit, reply, nil)
}

func (c *Client) requestHTTP(ctx context.Context, method string, u *url.URL, body []byte, headers map[string]string, limit int64, reply *BrushRecipeResponse, contentType *string) ([]byte, string, error) {
	if (len(headers) > 0 || c.config.Kind == "nexusphp") && !sameOrigin(u, c.base) {
		return nil, "", errors.New("site_credential_origin_mismatch")
	}
	req, err := http.NewRequestWithContext(logging.EndpointContext(ctx, "material", u.String()), method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, "", errors.New("site_invalid_request")
	}
	userAgent := c.config.UserAgent
	if userAgent == "" {
		userAgent = "light-media/0.1"
	}
	req.Header.Set("User-Agent", userAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c.requestGuard != nil {
		if err = c.requestGuard(ctx); err != nil {
			if trace := sourceStatsTrace(ctx); trace != nil {
				trace.guardError = err
			}
			return nil, "", err
		}
	}
	started := time.Now()
	res, err := c.http.Do(req)
	if elapsed := time.Since(started); elapsed > time.Second {
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		// Path only: queries may carry passkeys or API keys.
		log.Printf("site slow request path=%s elapsed_ms=%d status=%d err=%v", u.Path, elapsed.Milliseconds(), status, err)
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", context.DeadlineExceeded
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", context.Canceled
		}
		return nil, "", errors.New("site_transport_error")
	}
	defer res.Body.Close()
	if contentType != nil {
		*contentType = res.Header.Get("Content-Type")
	}
	if reply != nil {
		reply.Status = res.StatusCode
		reply.ContentType = res.Header.Get("Content-Type")
		reply.ContentEncoding = res.Header.Get("Content-Encoding")
	}
	if trace := sourceStatsTrace(ctx); trace != nil {
		trace.status = res.StatusCode
		trace.contentType = res.Header.Get("Content-Type")
	}
	// MoviePilot's account reader parses bodies for these status codes. Keep
	// this exception scoped to its DTO collection; searches remain strict.
	sourceBody := sourceStatsTrace(ctx) != nil && (res.StatusCode == 403 || res.StatusCode == 500)
	switch {
	case res.StatusCode == 401:
		return nil, "", &siteHTTPResponseError{status: res.StatusCode, message: "site_authentication_failed"}
	case res.StatusCode == 403 && !sourceBody:
		return nil, "", &siteHTTPResponseError{status: res.StatusCode, message: "site_forbidden_or_challenge"}
	case res.StatusCode == 429:
		return nil, "", &siteHTTPResponseError{status: res.StatusCode, message: "site_rate_limited"}
	case res.StatusCode >= 300 && res.StatusCode < 400 && (reply == nil || brushRecipeRedirect(res.StatusCode) && res.Header.Get("Location") != ""):
		return nil, res.Header.Get("Location"), errors.New("site_redirect_blocked")
	case (res.StatusCode < 200 || res.StatusCode >= 300 && reply == nil || res.StatusCode >= 400) && !sourceBody:
		return nil, "", &siteHTTPResponseError{status: res.StatusCode, message: "site_http_error"}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", context.DeadlineExceeded
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", context.Canceled
		}
		return nil, "", errors.New("site_read_error")
	}
	if int64(len(b)) > limit {
		return nil, "", errors.New("site_body_limit")
	}
	return b, "", nil
}

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && a.User == nil && b.User == nil && a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && originPort(a) == originPort(b) && a.Fragment == ""
}

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func mteamAPI(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && u.User == nil && (strings.EqualFold(u.Hostname(), "api.m-team.cc") || strings.EqualFold(u.Hostname(), "api.m-team.io") || strings.EqualFold(u.Hostname(), "test2.m-team.cc"))
}

func mteamMaterial(u *url.URL) bool {
	if u == nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	return strings.EqualFold(u.Hostname(), "fr1.halomt.com") || mteamAPI(u)
}

func (c *Client) allowedMaterial(u *url.URL) bool {
	return mteamMaterial(u) && (sameOrigin(u, c.base) || strings.EqualFold(u.Hostname(), "fr1.halomt.com"))
}

func pttDownloadHost(u *url.URL) bool {
	if u == nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "pttime.org", "www.pttime.org", "pttime.top", "www.pttime.top":
		return true
	}
	return false
}

// SetRequestGuard installs the owning application admission/quota check. Configure before use.
func (c *Client) SetRequestGuard(guard func(context.Context) error) { c.requestGuard = guard }

func rousiOrigin(u *url.URL) bool {
	if u == nil || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "rousi.pro", "www.rousi.pro":
		return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443")
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}
