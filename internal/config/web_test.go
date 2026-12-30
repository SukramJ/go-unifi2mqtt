// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

const webOn = minimal + "WEB_ENABLE: true\n"

// Who may open the page comes from the file or the environment; a bare
// address is a prefix of its own.
func TestWebAccessLists(t *testing.T) {
	t.Parallel()

	fromFile := mustLoad(t, webOn+`
WEB_ALLOWED_HOSTS: [nas.local, bridge]
WEB_TRUSTED_PROXIES: [172.30.32.2]
WEB_ALLOWED_PEERS: [192.0.2.0/24, "::1"]
`, nil)
	fromEnv := mustLoad(t, webOn, MapEnv{
		"UNIFI_WEB_ALLOWED_HOSTS":   "nas.local, bridge",
		"UNIFI_WEB_TRUSTED_PROXIES": "172.30.32.2/32",
		"UNIFI_WEB_ALLOWED_PEERS":   "192.0.2.0/24,::1",
	})
	pfx := netip.MustParsePrefix
	for name, cfg := range map[string]*Config{"file": fromFile, "env": fromEnv} {
		if want := []string{"nas.local", "bridge"}; !slices.Equal(cfg.WebAllowedHosts, want) {
			t.Errorf("%s: hosts = %v, want %v", name, cfg.WebAllowedHosts, want)
		}
		if got, want := cfg.WebTrustedProxyPrefixes(), []netip.Prefix{pfx("172.30.32.2/32")}; !slices.Equal(got, want) {
			t.Errorf("%s: proxies = %v, want %v", name, got, want)
		}
		if got, want := cfg.WebAllowedPeerPrefixes(), []netip.Prefix{pfx("192.0.2.0/24"), pfx("::1/128")}; !slices.Equal(got, want) {
			t.Errorf("%s: peers = %v, want %v", name, got, want)
		}
	}

	cfg := mustLoad(t, webOn, nil)
	if len(cfg.WebAllowedHosts)+len(cfg.WebTrustedProxyPrefixes())+len(cfg.WebAllowedPeerPrefixes()) != 0 {
		t.Errorf("the lists are not empty by default: %+v", cfg)
	}
}

func TestWebAccessIsValidated(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, yaml string
		want       []string // nil: accepted
	}{
		{"user without password", "WEB_USER: a\n", []string{"WEB_USER and WEB_PASSWORD"}},
		{"password without user", "WEB_PASSWORD: b\n", []string{"WEB_USER and WEB_PASSWORD"}},
		{"both", "WEB_USER: a\nWEB_PASSWORD: b\n", nil},
		{"host with port", "WEB_ALLOWED_HOSTS: [\"nas.local:8080\"]\n", []string{"WEB_ALLOWED_HOSTS", "nas.local:8080"}},
		{"host as URL", "WEB_ALLOWED_HOSTS: [\"http://nas.local\"]\n", []string{"WEB_ALLOWED_HOSTS", "http://nas.local"}},
		{"empty host", "WEB_ALLOWED_HOSTS: [\"\"]\n", []string{"WEB_ALLOWED_HOSTS"}},
		{"proxy by name", "WEB_TRUSTED_PROXIES: [proxy.lan]\n", []string{"WEB_TRUSTED_PROXIES", "proxy.lan"}},
		{"peer with a bad length", "WEB_ALLOWED_PEERS: [192.0.2.0/33]\n", []string{"WEB_ALLOWED_PEERS", "192.0.2.0/33"}},
		{"IPv4 prefix in IPv6 form", "WEB_ALLOWED_PEERS: [\"::ffff:192.0.2.0/120\"]\n", []string{"WEB_ALLOWED_PEERS"}},
	} {
		_, err := loadYAML(t, webOn+tt.yaml, nil)
		if tt.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: error = %v, want ErrInvalidConfig", tt.name, err)
			continue
		}
		for _, s := range tt.want {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%s: %v does not name %q", tt.name, err, s)
			}
		}
	}
	if _, err := loadYAML(t, minimal+"WEB_USER: a\n", nil); err != nil {
		t.Errorf("refused with the web UI off: %v", err)
	}
}

// A list whose entries do not parse still admits nobody.
func TestUnreadablePeersAdmitNobody(t *testing.T) {
	t.Parallel()

	got := (&Config{WebAllowedPeers: []string{"x"}}).WebAllowedPeerPrefixes()
	if len(got) != 1 || got[0].Contains(netip.MustParseAddr("192.0.2.1")) {
		t.Errorf("peers = %v", got)
	}
}

// The report of a failed start names what the configuration holds, also
// when it was refused.
func TestRefusedConfigIsReturnedForTheReport(t *testing.T) {
	t.Parallel()

	cfg, err := Load(strings.NewReader(minimal+"MQTT_LOGIN: bridge-login\nPORT: 0\n"), MapEnv{})
	if err == nil || cfg == nil || cfg.MQTTLogin != "bridge-login" {
		t.Errorf("cfg = %v, err = %v", cfg, err)
	}
}
