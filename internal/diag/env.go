// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package diag

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/version"
)

// Repository is where issues about this bridge go.
const Repository = "SukramJ/go-unifi2mqtt"

// appName names the bridge in reports and in the state directory.
const appName = "unifi2mqtt"

// Dir is the directory the reports are kept in: <data>/diagreports, where
// data is UNIFI_DATA_DIR (the add-on sets /data), else the XDG state
// directory. Empty when none can be found: the reports then stay in memory.
func Dir(getenv func(string) string) string {
	if d := getenv(config.EnvPrefix + "DATA_DIR"); d != "" {
		return filepath.Join(d, "diagreports")
	}
	if d := getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, appName, "diagreports")
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".local", "state", appName, "diagreports")
	}
	return ""
}

// Install names how the bridge runs: the Home Assistant add-on (the
// Supervisor sets SUPERVISOR_TOKEN), a container, or a plain binary.
func Install(getenv func(string) string, exists func(string) bool) string {
	switch {
	case getenv("SUPERVISOR_TOKEN") != "":
		return "addon"
	case exists("/.dockerenv") || exists("/run/.containerenv"):
		return "container"
	default:
		return "binary"
	}
}

// Bridge names this build for the reports.
func Bridge() diagreport.Bridge {
	return diagreport.Bridge{
		Name:       appName,
		Version:    version.Version,
		Commit:     version.Commit,
		Install:    Install(os.Getenv, fileExists),
		Repository: Repository,
		// The texts of the bug report form's installation options.
		InstallOptions: map[string]string{
			"addon":     "Home Assistant add-on",
			"container": "Docker image",
			"binary":    "Binary (release archive)",
		},
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Environment is the configuration as a report shows it: its shape and
// the switches that change behaviour, never a secret, a host or a
// client filter's values. cfg is read when a report begins; nil (no
// configuration yet) yields nothing but the uptime. console is the
// console's UniFi Network version once known.
func Environment(cfg func() *config.Config, console func() string) func() []diagreport.Attr {
	start := time.Now()
	return func() []diagreport.Attr {
		out := make([]diagreport.Attr, 0, 32)
		out = append(out, diagreport.Attr{Key: "uptime", Value: time.Since(start).Round(time.Second).String()})
		if v := console(); v != "" {
			out = append(out, diagreport.Attr{Key: "version", Value: "UniFi Network " + v})
		}
		c := cfg()
		if c == nil {
			return out
		}
		b := strconv.FormatBool
		n := strconv.Itoa
		return append(out,
			diagreport.Attr{Key: "verify_tls", Value: b(c.VerifyTLS)},
			diagreport.Attr{Key: "ca_file", Value: b(c.CAFile != "")},
			diagreport.Attr{Key: "http_timeout", Value: c.HTTPTimeoutDuration().String()},
			diagreport.Attr{Key: "http_retries", Value: n(c.HTTPRetries)},
			diagreport.Attr{Key: "classic_enable", Value: b(c.ClassicEnable)},
			diagreport.Attr{Key: "refresh_devices", Value: c.RefreshDevicesDuration().String()},
			diagreport.Attr{Key: "refresh_device_stats", Value: c.RefreshDeviceStatsDuration().String()},
			diagreport.Attr{Key: "refresh_clients", Value: c.RefreshClientsDuration().String()},
			diagreport.Attr{Key: "refresh_health", Value: c.RefreshHealthDuration().String()},
			diagreport.Attr{Key: "refresh_static", Value: c.RefreshStaticDuration().String()},
			diagreport.Attr{Key: "clients_enable", Value: b(c.Clients.Enable)},
			diagreport.Attr{Key: "clients_filters", Value: n(len(c.Clients.Types)) + " types, " + n(len(c.Clients.Networks)) + " networks, " +
				n(len(c.Clients.VLANs)) + " VLANs, " + n(len(c.Clients.SSIDs)) + " SSIDs, " + n(len(c.Clients.IncludeMACs)) + " included, " +
				n(len(c.Clients.ExcludeMACs)) + " excluded"},
			diagreport.Attr{Key: "clients_exclude_guests", Value: b(c.Clients.ExcludeGuests)},
			diagreport.Attr{Key: "clients_max", Value: n(c.Clients.Max)},
			diagreport.Attr{Key: "controls_enable", Value: b(c.Controls.Enable)},
			diagreport.Attr{Key: "mqtt_tls", Value: b(c.MQTTTLS)},
			diagreport.Attr{Key: "mqtt_login", Value: b(c.MQTTLogin != "")},
			diagreport.Attr{Key: "mqtt_maintenance", Value: b(c.MQTTMaintenance)},
			diagreport.Attr{Key: "hass_enable", Value: b(c.HASSEnable)},
			diagreport.Attr{Key: "web_auth", Value: b(c.WebUser != "" || c.WebPassword.IsSet())},
			diagreport.Attr{Key: "language", Value: c.Language},
			diagreport.Attr{Key: "debug", Value: b(c.Debug)},
		)
	}
}

// Secrets are the secret values of the running configuration the
// redactor must know: the API key and the passwords.
func Secrets(cfg *config.Config) []string {
	return []string{cfg.APIKey.Reveal(), cfg.ClassicPassword.Reveal(), cfg.MQTTPassword.Reveal(), cfg.WebPassword.Reveal()}
}

// SecretKeys are the attribute keys that carry a secret, beside the
// redactor's own list.
var SecretKeys = []string{"api_key", "apikey", "x-api-key", "password", "token", "csrf", "csrf_token", "cookie", "secret"}

// Identifiers are the values the public variant hashes in every report and
// no pattern can find: this machine's names ([Machine]), and those the
// configuration holds — the console's and the broker's host, the site, the
// logins, the instance name, the names the page is opened by, the networks
// and SSIDs of the client filter, and the paths of the CA files.
func Identifiers(cfg *config.Config) []string {
	bind, _, _ := net.SplitHostPort(cfg.WebBind)
	return slices.Concat(Machine(), particular(
		cfg.Host, cfg.Site, cfg.MQTTServer, cfg.MQTTLogin, cfg.ClassicUsername, cfg.WebUser,
		cfg.MQTTTopic, cfg.MQTTClientID, bind, cfg.CAFile, cfg.MQTTTLSCA,
	), particular(cfg.WebAllowedHosts...), particular(cfg.Clients.Networks...), particular(cfg.Clients.SSIDs...))
}

// Machine names the computer the bridge runs on and its user: the host
// name, the home directory and the name in it. A path in the log, --config
// among them, may have both.
func Machine() []string {
	host, _ := os.Hostname()
	out := particular(host)
	if home, err := os.UserHomeDir(); err == nil && home != "/" && home != "/root" {
		out = append(out, home)
		out = append(out, particular(filepath.Base(home))...)
	}
	return out
}

// common are names every installation may have. They identify nobody, and
// hashing them would make the log's own names unreadable.
var common = map[string]bool{
	"": true, "localhost": true, "default": true, "mqtt": true, "mosquitto": true, "core-mosquitto": true,
	"homeassistant": true, "nonroot": true, config.DefaultMQTTTopic: true, appName: true,
}

// particular leaves out the common names.
func particular(names ...string) []string {
	var out []string
	for _, n := range names {
		if n = strings.TrimSpace(n); !common[strings.ToLower(n)] {
			out = append(out, n)
		}
	}
	return out
}

// SiteIdentifiers are the site's identifying values: its UUID and its
// names. The stock reference and name "default" name nothing and stay,
// or every "default" in a report's text would be hashed.
func SiteIdentifiers(id, name, internal string) []string {
	var out []string
	for _, v := range []string{id, name, internal} {
		if v != "" && !strings.EqualFold(v, "default") {
			out = append(out, v)
		}
	}
	return out
}
