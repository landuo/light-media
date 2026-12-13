package app

import (
	"strings"

	"light-media/internal/cookiecloud"
)

const defaultCookieCloudInterval = 60 * 24

// applyCookieCloudDefaults keeps old configurations on the MoviePilot defaults
// without persisting them until the user next saves settings.
func applyCookieCloudDefaults(c *Settings) {
	if strings.TrimSpace(c.CookieCloudHost) == "" {
		c.CookieCloudHost = cookiecloud.DefaultHost
	}
	if c.CookieCloudInterval == nil {
		value := defaultCookieCloudInterval
		c.CookieCloudInterval = &value
	}
}

func cookieCloudInterval(c Settings) int {
	if c.CookieCloudInterval == nil {
		return defaultCookieCloudInterval
	}
	return *c.CookieCloudInterval
}

func normalizeCookieCloudSettings(c *Settings) {
	c.CookieCloudHost = strings.TrimRight(strings.TrimSpace(c.CookieCloudHost), "/")
	c.CookieCloudKey = strings.TrimSpace(c.CookieCloudKey)
	c.CookieCloudPassword = strings.TrimSpace(c.CookieCloudPassword)
	c.CookieCloudBlacklist = strings.TrimSpace(c.CookieCloudBlacklist)
	c.CookieCloudAuthHeader = strings.TrimSpace(c.CookieCloudAuthHeader)
	if c.CookieCloudHost == "" {
		c.CookieCloudHost = cookiecloud.DefaultHost
	}
	if c.CookieCloudInterval == nil {
		value := defaultCookieCloudInterval
		c.CookieCloudInterval = &value
	}
}

func validateCookieCloudSettings(c Settings) error {
	if err := cookiecloud.ValidateHost(c.CookieCloudHost); err != nil {
		return bad("INVALID_COOKIECLOUD_HOST", err.Error())
	}
	if c.CookieCloudKey != "" && !cookiecloud.ValidKey(c.CookieCloudKey) {
		return bad("INVALID_COOKIECLOUD_KEY", "CookieCloud用户KEY只能包含字母、数字、下划线和短横线，最长128字")
	}
	if len(c.CookieCloudPassword) > 8192 || invalidSiteImportText(c.CookieCloudPassword, 8192) {
		return bad("INVALID_COOKIECLOUD_PASSWORD", "CookieCloud加密密码格式无效或过长")
	}
	if len(c.CookieCloudAuthHeader) > 8192 || invalidSiteImportText(c.CookieCloudAuthHeader, 8192) {
		return bad("INVALID_COOKIECLOUD_AUTH", "CookieCloud上传认证头格式无效或过长")
	}
	if len(c.CookieCloudBlacklist) > 64<<10 || invalidSiteImportText(c.CookieCloudBlacklist, 64<<10) {
		return bad("INVALID_COOKIECLOUD_BLACKLIST", "CookieCloud同步黑名单格式无效或过长")
	}
	if c.CookieCloudInterval != nil && (*c.CookieCloudInterval < 0 || *c.CookieCloudInterval > 525600) {
		return bad("INVALID_COOKIECLOUD_INTERVAL", "CookieCloud同步间隔须为0到525600分钟")
	}
	return nil
}

func cookieCloudConfigured(c Settings) bool {
	return strings.TrimSpace(c.CookieCloudKey) != "" && strings.TrimSpace(c.CookieCloudPassword) != ""
}
