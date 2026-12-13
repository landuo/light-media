package sites

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"golang.org/x/net/html"
	"light-media/internal/logging"
)

// Probe performs the connectivity/login check MoviePilot's SiteChain.test uses
// before a CookieCloud cookie is allowed to replace or create a site. It is
// deliberately a single page request for cookie sites, not the full account
// collection path.
func (c *Client) Probe(ctx context.Context, public bool) error {
	switch c.config.Kind {
	case "mteam":
		profile, err := c.statsJSON(ctx, "api/member/profile", map[string]any{})
		if err != nil {
			return err
		}
		if len(profile) == 0 {
			return errors.New("site_authentication_failed")
		}
		return nil
	case "rousi":
		_, err := c.rousiAPI(ctx, "api/v1/profile", nil)
		return err
	}
	body, status, err := c.probePage(ctx)
	if err != nil {
		return err
	}
	if public {
		if status != http.StatusOK {
			return errors.New("site_http_error")
		}
		return nil
	}
	switch status {
	case http.StatusOK, http.StatusInternalServerError, http.StatusForbidden:
	default:
		return errors.New("site_http_error")
	}
	if hasLoginChallenge(body) {
		return errors.New("site_login_challenge")
	}
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return errors.New("site_authentication_or_template_changed")
	}
	if findFirst(document, func(node *html.Node) bool {
		return node.Data == "input" && strings.EqualFold(attribute(node, "type"), "password")
	}) != nil {
		return errors.New("site_authentication_failed")
	}
	if siteLoginMarkers(document) {
		return nil
	}
	return errors.New("site_authentication_or_template_changed")
}

func (c *Client) probePage(ctx context.Context) ([]byte, int, error) {
	ctx = logging.SiteContext(ctx, c.config.ID)
	ctx, _ = logging.Target(ctx, "site")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base.String(), nil)
	if err != nil {
		return nil, 0, errors.New("site_invalid_request")
	}
	userAgent := c.config.UserAgent
	if userAgent == "" {
		userAgent = "light-media/0.1"
	}
	request.Header.Set("User-Agent", userAgent)
	if c.config.Cookie != "" {
		request.Header.Set("Cookie", c.config.Cookie)
	}
	if c.requestGuard != nil {
		if err := c.requestGuard(ctx); err != nil {
			return nil, 0, err
		}
	}
	response, err := c.http.Do(request)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, context.DeadlineExceeded
		}
		if errors.Is(err, context.Canceled) {
			return nil, 0, context.Canceled
		}
		return nil, 0, errors.New("site_transport_error")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, htmlLimit+1))
	if err != nil {
		return nil, 0, errors.New("site_read_error")
	}
	if int64(len(body)) > htmlLimit {
		return nil, 0, errors.New("site_body_limit")
	}
	return body, response.StatusCode, nil
}

// siteLoginMarkers ports SiteUtils.is_logged_in's positive markers.
func siteLoginMarkers(root *html.Node) bool {
	return findFirst(root, func(node *html.Node) bool {
		switch node.Data {
		case "a":
			for _, attr := range node.Attr {
				value := strings.ToLower(attr.Val)
				switch strings.ToLower(attr.Key) {
				case "href":
					if strings.Contains(value, "logout") || strings.Contains(value, "mybonus") || strings.Contains(value, "usercp") {
						return true
					}
				case "data-url":
					if strings.Contains(value, "logout") {
						return true
					}
				case "onclick":
					if strings.Contains(value, "logout") {
						return true
					}
				case "lay-on":
					if strings.Contains(value, "logout") {
						return true
					}
				case "id":
					if attr.Val == "myitem" {
						return true
					}
				}
			}
		case "form":
			for _, attr := range node.Attr {
				if strings.EqualFold(attr.Key, "action") && strings.Contains(strings.ToLower(attr.Val), "logout") {
					return true
				}
			}
		case "div":
			for _, attr := range node.Attr {
				if strings.EqualFold(attr.Key, "class") && strings.TrimSpace(attr.Val) == "user-info-side" {
					return true
				}
			}
		}
		return false
	}) != nil
}
