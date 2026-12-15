package app

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// trustedProxyPrefixes validates the configured reverse-proxy addresses.
// Host names are intentionally not accepted: the trust decision must not depend
// on a resolver that the request itself could influence.
func trustedProxyPrefixes(entries []string) ([]netip.Prefix, error) {
	if len(entries) > 64 {
		return nil, errors.New("可信代理数量超过上限")
	}
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return nil, errors.New("可信代理地址不能为空")
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil || !prefix.IsValid() {
			return nil, errors.New("可信代理须为IP或CIDR")
		}
		prefix = prefix.Masked()
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		prefixes = append(prefixes, prefix)
	}
	return prefixes, nil
}

func prefixContains(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func hostWithoutPort(value string) string {
	value = strings.TrimSpace(value)
	if host, _, err := net.SplitHostPort(value); err == nil {
		return host
	}
	return strings.Trim(value, "[]")
}

func forwardedAddress(value string) (netip.Addr, bool) {
	value = strings.TrimSpace(value)
	if addr, err := netip.ParseAddr(value); err == nil {
		return addr.Unmap(), true
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

var loopbackTrustedProxyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
}

// loginClientHost returns the address used to rate-limit a login. Forwarded
// headers are consulted only when the direct peer is a trusted reverse proxy:
// an explicitly configured address/network, or loopback when the setting is
// empty (the common same-host proxy setup). A remote proxy still needs to be
// listed by the administrator.
func loginClientHost(r *http.Request, trusted []string) string {
	peer := hostWithoutPort(r.RemoteAddr)
	peerAddr, err := netip.ParseAddr(peer)
	if err != nil {
		return peer
	}
	peerAddr = peerAddr.Unmap()
	prefixes, err := trustedProxyPrefixes(trusted)
	if err != nil {
		return peerAddr.String()
	}
	if len(prefixes) == 0 {
		prefixes = loopbackTrustedProxyPrefixes
	}
	if !prefixContains(prefixes, peerAddr) {
		return peerAddr.String()
	}
	raw := []string{}
	for _, value := range r.Header.Values("X-Forwarded-For") {
		raw = append(raw, strings.Split(value, ",")...)
	}
	chain := make([]netip.Addr, 0, len(raw)+1)
	for _, value := range raw {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		addr, ok := forwardedAddress(value)
		if !ok {
			return peerAddr.String()
		}
		chain = append(chain, addr)
	}
	chain = append(chain, peerAddr)
	for i := len(chain) - 1; i >= 0; i-- {
		if !prefixContains(prefixes, chain[i]) {
			return chain[i].String()
		}
	}
	return chain[0].String()
}
