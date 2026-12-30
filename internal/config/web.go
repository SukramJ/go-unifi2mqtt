// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// WebTrustedProxyPrefixes are WEB_TRUSTED_PROXIES as prefixes.
func (c *Config) WebTrustedProxyPrefixes() []netip.Prefix { return prefixes(c.WebTrustedProxies) }

// WebAllowedPeerPrefixes are WEB_ALLOWED_PEERS as prefixes.
func (c *Config) WebAllowedPeerPrefixes() []netip.Prefix { return prefixes(c.WebAllowedPeers) }

// prefixes reads a list [Config.Validate] accepted. An entry that does not
// parse becomes the zero prefix, which contains no address: a list of
// peers never turns into an empty one, which would mean every address.
func prefixes(list []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		p, _ := parsePrefix(s)
		out = append(out, p)
	}
	return out
}

// parsePrefix reads an address or a CIDR prefix. A bare address is the
// prefix that holds it alone.
func parsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil {
		a = a.Unmap().WithZone("")
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return netip.Prefix{}, errors.New("not an IP address or a CIDR prefix")
	}
	if p.Addr().Is4In6() {
		// The page compares an IPv4 peer as IPv4, so this would match nobody.
		return netip.Prefix{}, errors.New("write an IPv4 prefix as such, e.g. 192.0.2.0/24")
	}
	return p, nil
}

// validateWeb checks who may open the web UI.
func validateWeb(c *Config) []string {
	var errs []string
	if (c.WebUser == "") != !c.WebPassword.IsSet() {
		errs = append(errs, "WEB_USER and WEB_PASSWORD must both be set or both be empty")
	}
	for _, h := range c.WebAllowedHosts {
		if !isHostName(h) {
			errs = append(errs, fmt.Sprintf(
				"WEB_ALLOWED_HOSTS contains %q (want a host name without scheme, port or path)", h,
			))
		}
	}
	for _, l := range []struct {
		key   string
		items []string
	}{
		{"WEB_TRUSTED_PROXIES", c.WebTrustedProxies},
		{"WEB_ALLOWED_PEERS", c.WebAllowedPeers},
	} {
		for _, s := range l.items {
			if _, err := parsePrefix(s); err != nil {
				errs = append(errs, fmt.Sprintf("%s contains %q: %v", l.key, s, err))
			}
		}
	}
	return errs
}

// isHostName reports whether s is a bare name or address, as the page
// compares it with the Host header.
func isHostName(s string) bool {
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	return s != "" && !strings.ContainsAny(s, " \t\r\n/\\:@?#*,[]")
}
