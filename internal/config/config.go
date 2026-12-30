// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package config holds the daemon's runtime settings.
//
// Values flow: defaults → YAML file → UNIFI_* env overrides →
// validation. The result is a single typed [Config] the rest of the
// daemon reads from. Env always wins over the file so the Home
// Assistant add-on and env-only `docker run` deployments need no config
// file at all (see CONCEPT.md §7).
//
// Duration-valued settings are stored as plain seconds in the YAML —
// that is what operators expect in a config file — and exposed through
// `…Duration()` accessors so callers never juggle raw ints.
package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
)

// Daemon-wide constants.
const (
	// EnvPrefix is prepended to every config key to form its environment
	// variable name, e.g. UNIFI_HOST.
	EnvPrefix = "UNIFI_"
	// AppDirName is the directory under $XDG_CONFIG_HOME the config file
	// is looked up in.
	AppDirName = "unifi2mqtt"
	// ConfigFile is the config file's name.
	ConfigFile = "config.yaml"
	// ClientIDPrefix seeds the MQTT client identifier.
	ClientIDPrefix = "unifi2mqtt-"
)

// Secret is a configuration value that must never reach a log line, an
// error message, the diagnostic web UI or an MQTT payload.
//
// It implements [fmt.Stringer], [json.Marshaler] and [slog.LogValuer],
// which covers every accidental path a value normally leaks through —
// `slog.Any("cfg", cfg)`, a `%v` in an error, a JSON dump of the config
// in the web UI. Reading the actual value requires the deliberate,
// greppable [Secret.Reveal].
type Secret string

const redacted = "***"

// String implements fmt.Stringer with the redacted placeholder.
func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return redacted
}

// MarshalJSON implements json.Marshaler with the redacted placeholder.
func (s Secret) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// LogValue implements slog.LogValuer with the redacted placeholder.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(s.String())
}

// Reveal returns the actual secret. Every call site is a deliberate
// decision to handle plaintext — keep them few and obvious.
func (s Secret) Reveal() string { return string(s) }

// IsSet reports whether the secret carries a value.
func (s Secret) IsSet() bool { return s != "" }

// Config is the validated daemon configuration.
//
// The YAML keys are upper-case with underscores, matching the sibling
// projects; the two nested blocks (CLIENTS, CONTROLS) group settings
// that are meaningless on their own.
type Config struct {
	// --- UniFi console (Integration API) ---

	// Host is the console's IP or hostname.
	Host string `yaml:"HOST"`
	// Port is the HTTPS port: 443 on UniFi OS, 8443 on a standalone
	// software controller, 11443 on UniFi OS Server.
	Port int `yaml:"PORT"`
	// APIKey authenticates against the Integration API. Created in
	// Settings → Control Plane → Integrations; it inherits the creating
	// admin's permissions.
	APIKey Secret `yaml:"API_KEY"`
	// Site is the site to bridge, "default" on most installs.
	Site string `yaml:"SITE"`

	// VerifyTLS enables certificate verification for the console.
	// Off by default because consoles serve a self-signed certificate on
	// their LAN address; CAFile is the better way to get verification
	// back (CONCEPT.md §10).
	VerifyTLS bool `yaml:"VERIFY_TLS"`
	// CAFile is an optional PEM bundle trusted in addition to the system
	// roots. Setting it turns verification on, whatever VerifyTLS says.
	CAFile string `yaml:"CA_FILE"`

	// HTTPTimeout is the per-request timeout in seconds.
	HTTPTimeout int `yaml:"HTTP_TIMEOUT"`
	// HTTPRetries is the retry count for 5xx, network errors and 429.
	// A 429 is one of them; only its wait differs, which is the one
	// Retry-After names.
	HTTPRetries int `yaml:"HTTP_RETRIES"`

	// --- Classic controller API (optional fallback) ---

	// ClassicEnable turns on the cookie-session client against the
	// classic API, which supplies site health, per-client SSID/signal,
	// PoE power draw, client blocking and WLAN toggles (CONCEPT.md §2.2).
	ClassicEnable   bool   `yaml:"CLASSIC_ENABLE"`
	ClassicUsername string `yaml:"CLASSIC_USERNAME"`
	ClassicPassword Secret `yaml:"CLASSIC_PASSWORD"`

	// --- MQTT ---

	MQTTServer   string `yaml:"MQTT_SERVER"`
	MQTTPort     int    `yaml:"MQTT_PORT"`
	MQTTLogin    string `yaml:"MQTT_LOGIN"`
	MQTTPassword Secret `yaml:"MQTT_PASSWORD"`
	// MQTTTopic is the instance name, `<name>` in every
	// `<name>/<function>/<item...>` topic (mqtt-smarthome 2.0 §3). It is
	// the only thing that keeps two instances on one broker apart —
	// nothing checks it — and the default `unifi` is also the default
	// instance name of hobbyquaker's Node.js adapter unifi2mqtt.
	MQTTTopic string `yaml:"MQTT_TOPIC"`
	// MQTTMaintenance enables the mqtt-smarthome maintenance topics
	// (`<name>/maintenance/…`: runtime log level, restart, process
	// statistics). On by default, as spec §7 recommends; anyone allowed
	// to publish on the broker can then restart the daemon, so an
	// unsecured broker wants it off.
	MQTTMaintenance bool `yaml:"MQTT_MAINTENANCE"`
	// MQTTStatsInterval is the period of `<name>/maintenance/stats` in
	// seconds; 0 switches the topic off.
	MQTTStatsInterval int `yaml:"MQTT_STATS_INTERVAL"`
	// MQTTTLS dials tls:// instead of tcp://. It replaced MQTT_SSL; a
	// config still carrying the old key is refused at load (see
	// renamedKeys).
	MQTTTLS bool `yaml:"MQTT_TLS"`
	// MQTTClientID is the identifier this daemon presents to the broker.
	// Empty means the derived default, ClientIDPrefix + MQTTTopic, which
	// is the id every installation presented before this key existed —
	// so nothing has to be set, and nothing already running sees its
	// first restart after the upgrade as a session takeover.
	//
	// Set it when two daemons share a broker. MQTT requires the broker
	// to disconnect the session it already holds when a second client
	// presents that session's identifier (3.1.1 §3.1.4 / 5.0 §3.1.4),
	// so two clients on one id do not coexist: they evict each other in
	// a loop, each reconnecting into the other's session, both last
	// wills firing, and nothing in either log saying why.
	MQTTClientID string `yaml:"MQTT_CLIENT_ID"`
	// MQTTTLSInsecure disables broker certificate verification. Only
	// meaningful together with MQTTTLS, and only ever for a self-signed
	// broker the operator controls. MQTTTLSCA is the better fix.
	MQTTTLSInsecure bool `yaml:"MQTT_TLS_INSECURE"`
	// MQTTTLSCA is an optional PEM bundle the broker's certificate is
	// verified against — the broker's counterpart of CAFile, with one
	// difference: it *replaces* the system roots rather than adding to
	// them, so the broker is trusted only if it chains to this bundle.
	// Only meaningful together with MQTTTLS; mutually exclusive with
	// MQTTTLSInsecure.
	MQTTTLSCA string `yaml:"MQTT_TLS_CA"`

	// --- Home Assistant discovery ---

	HASSEnable    bool   `yaml:"HASS_ENABLE"`
	HASSBaseTopic string `yaml:"HASS_BASE_TOPIC"`
	// HASSBirthTopic is where Home Assistant announces itself (its MQTT
	// birth message). Empty means go-hamqtt's default,
	// `homeassistant/status`, which is Home Assistant's default whatever
	// the discovery prefix; set it only when the birth topic was changed
	// in Home Assistant's MQTT integration options.
	HASSBirthTopic string `yaml:"HASS_BIRTH_TOPIC"`
	// HASSBirthGracetime is the delay in seconds between Home Assistant
	// announcing "online" and the daemon republishing discovery.
	HASSBirthGracetime int `yaml:"HASS_BIRTH_GRACETIME"`
	// HASSCleanup enables the orphan reconcile: on start the daemon
	// reads the retained discovery configs under HASS_BASE_TOPIC and
	// clears the ones it published since it started but no longer
	// announces. Configs of its own shape that it did not publish are
	// reported in the log and left alone.
	//
	// It exists as a switch because the sweep deletes Home Assistant
	// entities, and an operator who wants nothing removed automatically
	// should be able to say so.
	HASSCleanup bool `yaml:"HASS_CLEANUP"`

	// --- Polling cadences (seconds) ---

	RefreshDevices int `yaml:"REFRESH_DEVICES"`
	// RefreshDeviceStats decouples the expensive per-device statistics
	// calls from the cheap device list. Zero means "same as
	// RefreshDevices" (CONCEPT.md §8.2).
	RefreshDeviceStats int `yaml:"REFRESH_DEVICE_STATS"`
	RefreshClients     int `yaml:"REFRESH_CLIENTS"`
	RefreshHealth      int `yaml:"REFRESH_HEALTH"`
	RefreshStatic      int `yaml:"REFRESH_STATIC"`

	// --- Nested blocks ---

	Clients  ClientsConfig  `yaml:"CLIENTS"`
	Controls ControlsConfig `yaml:"CONTROLS"`

	// --- Web UI ---

	WebEnable   bool   `yaml:"WEB_ENABLE"`
	WebBind     string `yaml:"WEB_BIND"`
	WebUser     string `yaml:"WEB_USER"`
	WebPassword Secret `yaml:"WEB_PASSWORD"`
	// WebAllowedHosts are the names the page is opened by, without port;
	// without credentials it answers only these, its IP address,
	// localhost and the name in WEB_BIND.
	WebAllowedHosts []string `yaml:"WEB_ALLOWED_HOSTS"`
	// WebTrustedProxies are the addresses or CIDR prefixes of proxies that
	// sign their users in and may name any host, such as Home Assistant's
	// Ingress.
	WebTrustedProxies []string `yaml:"WEB_TRUSTED_PROXIES"`
	// WebAllowedPeers are the addresses or CIDR prefixes that may connect
	// at all; empty means every address.
	WebAllowedPeers []string `yaml:"WEB_ALLOWED_PEERS"`

	// --- General ---

	// Language selects the display language for Home Assistant friendly
	// names and the web UI. Entity ids and unique_ids stay English
	// regardless, so switching never re-creates entities
	// (CONCEPT.md §6.2).
	Language string `yaml:"LANGUAGE"`
	Debug    bool   `yaml:"DEBUG"`
}

// ClientsConfig governs whether and which network clients are published.
//
// Defaults are deliberately restrictive: publishing every client of a
// busy network would create hundreds of Home Assistant entities on the
// first start (CONCEPT.md §6.3).
type ClientsConfig struct {
	Enable bool `yaml:"ENABLE"`

	// Types limits publication by connection type: WIRED, WIRELESS, VPN,
	// TELEPORT. Empty means no restriction on this dimension.
	Types []string `yaml:"TYPES"`
	// Networks and VLANs filter by the network a client's IP falls into,
	// resolved against the site's network catalogue.
	Networks []string `yaml:"NETWORKS"`
	VLANs    []int    `yaml:"VLANS"`
	// SSIDs filters wireless clients by SSID. Requires ClassicEnable —
	// the Integration API does not report a client's SSID.
	SSIDs []string `yaml:"SSIDS"`

	// IncludeMACs, when non-empty, restricts publication to exactly
	// these addresses and bypasses every other filter. It is an
	// either/or, not an additive.
	IncludeMACs []string `yaml:"INCLUDE_MACS"`
	// ExcludeMACs is checked first and always wins.
	ExcludeMACs []string `yaml:"EXCLUDE_MACS"`

	ExcludeGuests bool `yaml:"EXCLUDE_GUESTS"`

	// Max bounds the new clients: one that is listed and not published yet
	// is skipped with a warning when Max listed clients have a place. One
	// that is published keeps its place, so more than Max can be published
	// at a time. [ClientsConfig.KnownLimit] bounds what accumulates over
	// time.
	Max int `yaml:"MAX"`
	// AwayTimeout is how long a client may be absent from the poll
	// before presence flips to not_home, in seconds. Below
	// 2×RefreshClients this causes flapping while clients roam.
	AwayTimeout int `yaml:"AWAY_TIMEOUT"`

	// SignalSensor adds a signal-strength sensor per wireless client.
	// Requires CLASSIC_ENABLE — the Integration API does not report it.
	// Off by default because it is one more entity per client, and the
	// value only means anything for wireless ones.
	SignalSensor bool `yaml:"SIGNAL_SENSOR"`
}

// ManyClients is the value above which CLIENTS.MAX draws a warning
// (CONCEPT.md §7.2).
const ManyClients = 500

// KnownLimit is how many clients keep their topics and entities, those
// that are away included: [ManyClients], and with a larger Max room for a
// complete change of who is there.
func (c *ClientsConfig) KnownLimit() int { return max(ManyClients, 2*c.Max) }

// ControlsConfig selects which write-back entities are exposed. With
// Enable false the daemon is strictly read-only, which pairs with a
// read-only UniFi admin for the API key.
//
// GuestAuthorize and ClientBlock act on published clients, so they have no
// effect while [ClientsConfig.Enable] is false.
type ControlsConfig struct {
	Enable bool `yaml:"ENABLE"`

	DeviceRestart  bool `yaml:"DEVICE_RESTART"`
	PortPowerCycle bool `yaml:"PORT_POWER_CYCLE"`
	GuestAuthorize bool `yaml:"GUEST_AUTHORIZE"`

	// These three need the classic API layer.
	DeviceLocate bool `yaml:"DEVICE_LOCATE"`
	ClientBlock  bool `yaml:"CLIENT_BLOCK"`
	WLANEnable   bool `yaml:"WLAN_ENABLE"`
}

// BaseURL returns the console's origin, e.g. "https://192.168.1.1:443".
func (c *Config) BaseURL() string {
	return fmt.Sprintf("https://%s:%d", c.Host, c.Port)
}

// MQTTBrokerURL returns the broker URL in the scheme go-mqtt expects.
func (c *Config) MQTTBrokerURL() string {
	scheme := "tcp"
	if c.MQTTTLS {
		scheme = "tls"
	}
	return scheme + "://" + net.JoinHostPort(c.MQTTServer, strconv.Itoa(c.MQTTPort))
}

// ClientID is the MQTT client identifier this daemon presents.
//
// MQTT_CLIENT_ID when set; otherwise ClientIDPrefix + MQTTTopic, which
// is what every installation presented before the key existed.
//
// The derived default is *not* a separation mechanism. It comes from
// MQTT_TOPIC; the site does not enter it. Two daemons bridging two sites
// of one console with the shipped configuration present the same id and
// evict each other in a loop.
//
// Changing MQTT_TOPIC does separate the sessions, and is the documented
// way to run two bridges — but it moves the availability topic and
// nothing else: all config topics, all unique_ids and all device
// identifiers are byte-identical between two instances, which
// MQTT_CLIENT_ID does not change either (CONCEPT.md §6.6).
func (c *Config) ClientID() string {
	if id := strings.TrimSpace(c.MQTTClientID); id != "" {
		return id
	}
	return ClientIDPrefix + c.MQTTTopic
}

// Duration accessors. The YAML stores plain seconds; these are what the
// rest of the daemon consumes.

// HTTPTimeoutDuration is the per-request timeout.
func (c *Config) HTTPTimeoutDuration() time.Duration { return secs(c.HTTPTimeout) }

// RefreshDevicesDuration is the device-list poll interval.
func (c *Config) RefreshDevicesDuration() time.Duration { return secs(c.RefreshDevices) }

// RefreshDeviceStatsDuration is the per-device statistics poll
// interval, falling back to the device-list cadence when unset.
func (c *Config) RefreshDeviceStatsDuration() time.Duration {
	if c.RefreshDeviceStats <= 0 {
		return secs(c.RefreshDevices)
	}
	return secs(c.RefreshDeviceStats)
}

// RefreshClientsDuration is the client-list poll interval.
func (c *Config) RefreshClientsDuration() time.Duration { return secs(c.RefreshClients) }

// RefreshHealthDuration is the site-health poll interval.
func (c *Config) RefreshHealthDuration() time.Duration { return secs(c.RefreshHealth) }

// RefreshStaticDuration is the catalogue poll interval.
func (c *Config) RefreshStaticDuration() time.Duration { return secs(c.RefreshStatic) }

// HASSBirthGracetimeDuration is the delay after Home Assistant's birth
// message.
func (c *Config) HASSBirthGracetimeDuration() time.Duration { return secs(c.HASSBirthGracetime) }

// AwayTimeoutDuration is the presence grace period.
func (c *ClientsConfig) AwayTimeoutDuration() time.Duration { return secs(c.AwayTimeout) }

func secs(n int) time.Duration { return time.Duration(n) * time.Second }
