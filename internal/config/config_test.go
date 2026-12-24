// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// minimal is the smallest config that passes validation. Tests start
// from it and change one thing at a time.
const minimal = `
HOST: 192.168.1.1
API_KEY: secret-key
MQTT_SERVER: broker.local
`

func loadYAML(t *testing.T, yaml string, env MapEnv) (*Config, error) {
	t.Helper()
	if env == nil {
		env = MapEnv{}
	}
	return Load(strings.NewReader(yaml), env)
}

func mustLoad(t *testing.T, yaml string, env MapEnv) *Config {
	t.Helper()
	cfg, err := loadYAML(t, yaml, env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func TestLoadAppliesDefaults(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal, nil)

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Port", cfg.Port, DefaultPort},
		{"Site", cfg.Site, DefaultSite},
		{"HTTPTimeout", cfg.HTTPTimeout, DefaultHTTPTimeout},
		{"MQTTPort", cfg.MQTTPort, DefaultMQTTPort},
		{"MQTTTopic", cfg.MQTTTopic, DefaultMQTTTopic},
		{"MQTTMaintenance", cfg.MQTTMaintenance, true},
		{"MQTTStatsInterval", cfg.MQTTStatsInterval, 60},
		{"RefreshDevices", cfg.RefreshDevices, DefaultRefreshDevices},
		{"RefreshClients", cfg.RefreshClients, DefaultRefreshClients},
		{"Clients.Max", cfg.Clients.Max, DefaultClientsMax},
		{"Clients.AwayTimeout", cfg.Clients.AwayTimeout, DefaultClientsAwayTimeout},
		{"Language", cfg.Language, DefaultLanguage},
		{"WebBind", cfg.WebBind, DefaultWebBind},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}

	// Safe-by-default: nothing is published or controllable until asked.
	if cfg.Clients.Enable {
		t.Error("Clients.Enable defaults to true, want false")
	}
	if cfg.Controls.Enable {
		t.Error("Controls.Enable defaults to true, want false")
	}
	if cfg.ClassicEnable {
		t.Error("ClassicEnable defaults to true, want false")
	}
}

// A key present in the file must win over the default even when it sets
// the zero value — the classic trap of "defaulting after decode".
func TestLoadExplicitZeroBeatsDefault(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+`
CLIENTS:
  EXCLUDE_GUESTS: false
`, nil)

	if cfg.Clients.ExcludeGuests {
		t.Error("CLIENTS.EXCLUDE_GUESTS: false was overwritten by the default true")
	}
}

// The mqtt-smarthome maintenance keys: on by default, switchable off in
// the file and through UNIFI_*, and a stats interval of 0 is "off"
// rather than "unset" — only a negative one is refused.
func TestMaintenanceKeys(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+"MQTT_MAINTENANCE: false\nMQTT_STATS_INTERVAL: 0\n", nil)
	if cfg.MQTTMaintenance || cfg.MQTTStatsInterval != 0 {
		t.Errorf("file: maintenance=%v stats=%d, want false and 0", cfg.MQTTMaintenance, cfg.MQTTStatsInterval)
	}

	cfg = mustLoad(t, minimal, MapEnv{
		"UNIFI_MQTT_MAINTENANCE":    "false",
		"UNIFI_MQTT_STATS_INTERVAL": "300",
	})
	if cfg.MQTTMaintenance || cfg.MQTTStatsInterval != 300 {
		t.Errorf("env: maintenance=%v stats=%d, want false and 300", cfg.MQTTMaintenance, cfg.MQTTStatsInterval)
	}

	if _, err := loadYAML(t, minimal+"MQTT_STATS_INTERVAL: -1\n", nil); err == nil ||
		!strings.Contains(err.Error(), "MQTT_STATS_INTERVAL") {
		t.Errorf("a negative stats interval loaded: %v", err)
	}
}

// FORCE_REPUBLISH went with 2.0.0; a config that still carries it must
// keep loading rather than fail the upgrade.
func TestRemovedForceRepublishStillLoads(t *testing.T) {
	t.Parallel()

	mustLoad(t, minimal+"FORCE_REPUBLISH: 600\n", MapEnv{"UNIFI_FORCE_REPUBLISH": "600"})
}

func TestLoadEmptyReaderIsEnvOnly(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, "", MapEnv{
		"UNIFI_HOST":        "10.0.0.1",
		"UNIFI_API_KEY":     "k",
		"UNIFI_MQTT_SERVER": "broker",
	})

	if cfg.Host != "10.0.0.1" {
		t.Errorf("Host = %q, want 10.0.0.1", cfg.Host)
	}
	if cfg.Port != DefaultPort {
		t.Errorf("Port = %d, want the default %d", cfg.Port, DefaultPort)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+`
PORT: 8443
SITE: office
CLIENTS:
  ENABLE: false
  TYPES: [WIRED]
  VLANS: [1]
`, MapEnv{
		"UNIFI_PORT":           "11443",
		"UNIFI_SITE":           "home",
		"UNIFI_CLIENTS_ENABLE": "true",
		"UNIFI_CLIENTS_TYPES":  "WIRELESS,VPN",
		"UNIFI_CLIENTS_VLANS":  "10, 20 ,30",
	})

	if cfg.Port != 11443 {
		t.Errorf("Port = %d, want 11443 (env must win)", cfg.Port)
	}
	if cfg.Site != "home" {
		t.Errorf("Site = %q, want home", cfg.Site)
	}
	if !cfg.Clients.Enable {
		t.Error("Clients.Enable = false, want true from env")
	}
	if got, want := strings.Join(cfg.Clients.Types, ","), "WIRELESS,VPN"; got != want {
		t.Errorf("Clients.Types = %q, want %q", got, want)
	}
	if got, want := len(cfg.Clients.VLANs), 3; got != want {
		t.Fatalf("Clients.VLANs has %d entries, want %d", got, want)
	}
	if cfg.Clients.VLANs[1] != 20 {
		t.Errorf("Clients.VLANs[1] = %d, want 20 (whitespace must be trimmed)", cfg.Clients.VLANs[1])
	}
}

// An empty list variable is how an operator says "no restriction on
// this dimension" — it has to clear the default, not be ignored.
func TestEnvEmptyListClearsDefault(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal, MapEnv{"UNIFI_CLIENTS_TYPES": ""})
	if len(cfg.Clients.Types) != 0 {
		t.Errorf("Clients.Types = %v, want empty", cfg.Clients.Types)
	}
}

func TestEnvBooleanForms(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"true", "TRUE", "1", "yes", "on", "y", "t"} {
		cfg := mustLoad(t, minimal, MapEnv{"UNIFI_DEBUG": v})
		if !cfg.Debug {
			t.Errorf("UNIFI_DEBUG=%q did not parse as true", v)
		}
	}
	for _, v := range []string{"false", "FALSE", "0", "no", "off", "n", "f"} {
		cfg := mustLoad(t, minimal, MapEnv{"UNIFI_DEBUG": v})
		if cfg.Debug {
			t.Errorf("UNIFI_DEBUG=%q did not parse as false", v)
		}
	}
}

func TestEnvInvalidValueIsAnError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ key, val string }{
		{"UNIFI_PORT", "not-a-number"},
		{"UNIFI_DEBUG", "maybe"},
		{"UNIFI_CLIENTS_VLANS", "10,twenty"},
	} {
		if _, err := loadYAML(t, minimal, MapEnv{tc.key: tc.val}); err == nil {
			t.Errorf("%s=%q was accepted, want an error", tc.key, tc.val)
		}
	}
}

// Enabling TLS without also naming a port should land on 8883 rather
// than trying TLS against the plaintext port.
func TestMQTTTLSPicksTheTLSPort(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+"MQTT_TLS: true\n", nil)
	if cfg.MQTTPort != DefaultMQTTTLSPort {
		t.Errorf("MQTTPort = %d, want %d", cfg.MQTTPort, DefaultMQTTTLSPort)
	}
	if got, want := cfg.MQTTBrokerURL(), "tls://broker.local:8883"; got != want {
		t.Errorf("MQTTBrokerURL() = %q, want %q", got, want)
	}

	// An explicit port must survive, 1883 included: a broker may well
	// speak TLS there.
	for _, port := range []int{9999, 1883} {
		cfg = mustLoad(t, fmt.Sprintf("%sMQTT_TLS: true\nMQTT_PORT: %d\n", minimal, port), nil)
		if cfg.MQTTPort != port {
			t.Errorf("config file: MQTTPort = %d, want the explicit %d", cfg.MQTTPort, port)
		}
		cfg = mustLoad(t, minimal+"MQTT_TLS: true\n", MapEnv{"UNIFI_MQTT_PORT": strconv.Itoa(port)})
		if cfg.MQTTPort != port {
			t.Errorf("environment: MQTTPort = %d, want the explicit %d", cfg.MQTTPort, port)
		}
	}
}

// TLS on the plaintext port is far more often a leftover than a choice,
// so it is taken as written and said at startup.
func TestTLSOnThePlaintextPortWarns(t *testing.T) {
	t.Parallel()

	warned := func(cfg *Config) bool {
		return slices.ContainsFunc(cfg.Warnings(), func(w string) bool { return strings.Contains(w, "MQTT_PORT") })
	}
	if !warned(mustLoad(t, minimal+"MQTT_TLS: true\nMQTT_PORT: 1883\n", nil)) {
		t.Error("no warning for MQTT_TLS on port 1883")
	}
	if warned(mustLoad(t, minimal+"MQTT_TLS: true\n", nil)) || warned(mustLoad(t, minimal+"MQTT_PORT: 1883\n", nil)) {
		t.Error("a warning about MQTT_PORT where nothing is odd")
	}
}

func TestMQTTTLSKeys(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal, nil)
	if cfg.MQTTTLS || cfg.MQTTTLSInsecure || cfg.MQTTTLSCA != "" {
		t.Errorf("TLS defaults = %v/%v/%q, want off/off/empty",
			cfg.MQTTTLS, cfg.MQTTTLSInsecure, cfg.MQTTTLSCA)
	}

	cfg = mustLoad(t, minimal+"MQTT_TLS: true\nMQTT_TLS_CA: /ssl/ca.crt\n", nil)
	if !cfg.MQTTTLS || cfg.MQTTTLSCA != "/ssl/ca.crt" {
		t.Errorf("from YAML: MQTTTLS=%v MQTTTLSCA=%q", cfg.MQTTTLS, cfg.MQTTTLSCA)
	}

	cfg = mustLoad(t, minimal, MapEnv{
		"UNIFI_MQTT_TLS":          "true",
		"UNIFI_MQTT_TLS_INSECURE": "true",
	})
	if !cfg.MQTTTLS || !cfg.MQTTTLSInsecure {
		t.Errorf("from env: MQTTTLS=%v MQTTTLSInsecure=%v", cfg.MQTTTLS, cfg.MQTTTLSInsecure)
	}
	if got, want := cfg.MQTTBrokerURL(), "tls://broker.local:8883"; got != want {
		t.Errorf("MQTTBrokerURL() = %q, want %q", got, want)
	}

	cfg = mustLoad(t, minimal+"MQTT_TLS: true\n", MapEnv{"UNIFI_MQTT_TLS_CA": "/share/ca.pem"})
	if cfg.MQTTTLSCA != "/share/ca.pem" {
		t.Errorf("MQTTTLSCA = %q, want the env value", cfg.MQTTTLSCA)
	}
}

// MQTT_SSL was renamed, and a stale MQTT_SSL: true read as "TLS off"
// would connect in plaintext without a word. So any old key, wherever it
// is set and whatever its value, stops the load and names the new key.
func TestRenamedMQTTSSLKeysAreRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, yaml string
		env        MapEnv
		want       string
	}{
		{"yaml MQTT_SSL", minimal + "MQTT_SSL: true\n", nil, "MQTT_SSL was renamed to MQTT_TLS"},
		{"yaml MQTT_SSL false", minimal + "MQTT_SSL: false\n", nil, "MQTT_SSL was renamed to MQTT_TLS"},
		{
			"yaml MQTT_SSL_INSECURE", minimal + "MQTT_TLS: true\nMQTT_SSL_INSECURE: true\n", nil,
			"MQTT_SSL_INSECURE was renamed to MQTT_TLS_INSECURE",
		},
		{
			"env MQTT_SSL", minimal,
			MapEnv{"UNIFI_MQTT_SSL": "true"},
			"UNIFI_MQTT_SSL was renamed to UNIFI_MQTT_TLS",
		},
		{
			"env MQTT_SSL_INSECURE", minimal,
			MapEnv{"UNIFI_MQTT_SSL_INSECURE": "false"},
			"UNIFI_MQTT_SSL_INSECURE was renamed to UNIFI_MQTT_TLS_INSECURE",
		},
		{
			// The env-only path (add-on, docker run) has no YAML at all.
			"env only", "",
			MapEnv{
				"UNIFI_HOST": "h", "UNIFI_API_KEY": "k", "UNIFI_MQTT_SERVER": "b",
				"UNIFI_MQTT_SSL": "1",
			},
			"UNIFI_MQTT_SSL was renamed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := loadYAML(t, tc.yaml, tc.env)
			if err == nil {
				t.Fatal("Load accepted a renamed key, want an error")
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("error %v does not wrap ErrInvalidConfig", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}

	// The refusal applies to the --once path too: a stale key is stale
	// whichever command reads the file.
	if _, err := Load(strings.NewReader(minimal+"MQTT_SSL: true\n"), MapEnv{}, WithoutMQTT()); err == nil {
		t.Error("WithoutMQTT() accepted MQTT_SSL, want an error")
	}
}

// MQTT_SERVER is joined into the broker URL and is the TLS server name,
// so anything but a bare host is refused instead of producing a URL that
// does not parse or a name no certificate carries.
func TestMQTTServerMustBeABareHost(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		"tls://broker.local", "tcp://broker.local:1883", "broker.local:8883",
		"broker.local/", "user@broker.local", "' broker.local'", "\"broker local\"",
	} {
		_, err := loadYAML(t, "HOST: h\nAPI_KEY: k\nMQTT_SERVER: "+bad+"\n", nil)
		if err == nil || !strings.Contains(err.Error(), "bare host name") {
			t.Errorf("MQTT_SERVER %s: err = %v, want a bare-host error", bad, err)
		}
	}

	for _, tc := range []struct{ server, url string }{
		{"broker.local", "tcp://broker.local:1883"},
		{"192.0.2.7", "tcp://192.0.2.7:1883"},
		{`"2001:db8::7"`, "tcp://[2001:db8::7]:1883"},
	} {
		cfg := mustLoad(t, "HOST: h\nAPI_KEY: k\nMQTT_SERVER: "+tc.server+"\n", nil)
		if got := cfg.MQTTBrokerURL(); got != tc.url {
			t.Errorf("MQTT_SERVER %s: MQTTBrokerURL() = %q, want %q", tc.server, got, tc.url)
		}
	}
}

func TestDerivedValues(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+"PORT: 8443\nMQTT_TOPIC: unifi-home\n", nil)

	if got, want := cfg.BaseURL(), "https://192.168.1.1:8443"; got != want {
		t.Errorf("BaseURL() = %q, want %q", got, want)
	}
	if got, want := cfg.MQTTBrokerURL(), "tcp://broker.local:1883"; got != want {
		t.Errorf("MQTTBrokerURL() = %q, want %q", got, want)
	}
	if got, want := cfg.ClientID(), "unifi2mqtt-unifi-home"; got != want {
		t.Errorf("ClientID() = %q, want %q", got, want)
	}
}

// REFRESH_DEVICE_STATS is opt-in: unset it must follow REFRESH_DEVICES
// rather than collapsing to a zero interval.
func TestRefreshDeviceStatsFallsBack(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal+"REFRESH_DEVICES: 90\n", nil)
	if got, want := cfg.RefreshDeviceStatsDuration(), cfg.RefreshDevicesDuration(); got != want {
		t.Errorf("RefreshDeviceStatsDuration() = %v, want %v", got, want)
	}

	cfg = mustLoad(t, minimal+"REFRESH_DEVICES: 90\nREFRESH_DEVICE_STATS: 300\n", nil)
	if got, want := cfg.RefreshDeviceStatsDuration().Seconds(), 300.0; got != want {
		t.Errorf("RefreshDeviceStatsDuration() = %v s, want %v s", got, want)
	}
}

func TestSecretRedaction(t *testing.T) {
	t.Parallel()

	cfg := mustLoad(t, minimal, nil)

	if got := cfg.APIKey.Reveal(); got != "secret-key" {
		t.Fatalf("Reveal() = %q, want the plaintext", got)
	}

	// The three paths a secret normally leaks through.
	if got := cfg.APIKey.String(); got != redacted {
		t.Errorf("String() = %q, want %q", got, redacted)
	}
	if s := fmt.Sprintf("%v/%s", cfg.APIKey, cfg.APIKey); strings.Contains(s, "secret-key") {
		t.Errorf("fmt formatting leaked the secret: %s", s)
	}
	blob, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if bytes.Contains(blob, []byte("secret-key")) {
		t.Errorf("JSON encoding leaked the secret: %s", blob)
	}

	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("test", slog.Any("cfg", cfg))
	if strings.Contains(buf.String(), "secret-key") {
		t.Errorf("slog leaked the secret: %s", buf.String())
	}
}

// An unset secret must stay empty rather than logging as "***", which
// would make "no password configured" look like "password configured".
func TestEmptySecretStaysEmpty(t *testing.T) {
	t.Parallel()

	var s Secret
	if got := s.String(); got != "" {
		t.Errorf("String() = %q for an unset secret, want empty", got)
	}
	if s.IsSet() {
		t.Error("IsSet() = true for an unset secret")
	}
}

// TestClientIDDefaultsToTheHistoricalLiteral pins the default client id.
//
// Two daemons with the shipped configuration both present
// "unifi2mqtt-unifi", and MQTT requires a broker to disconnect the
// session it already holds when a second client presents that session's
// identifier (3.1.1 §3.1.4 / 5.0 §3.1.4). They evict each other in a
// loop, each Lifecycle reconnecting into the other's session, both last
// wills firing repeatedly, and nothing in either log saying why.
//
// The default has to stay byte-identical to what installations already
// present: an upgrade that changed it would make every running
// installation's first restart look exactly like the takeover this key
// exists to prevent.
func TestClientIDDefaultsToTheHistoricalLiteral(t *testing.T) {
	t.Parallel()

	base := "HOST: h\nAPI_KEY: k\nMQTT_SERVER: b\n"
	for _, tc := range []struct {
		name string
		yaml string
		env  MapEnv
		want string
	}{
		{"shipped default", base, nil, "unifi2mqtt-unifi"},
		{
			"derived from MQTT_TOPIC", base + "MQTT_TOPIC: unifi-garage\n", nil,
			"unifi2mqtt-unifi-garage",
		},
		{"explicit key wins", base + "MQTT_CLIENT_ID: garage-bridge\n", nil, "garage-bridge"},
		{
			"explicit key wins over MQTT_TOPIC",
			base + "MQTT_TOPIC: unifi-garage\nMQTT_CLIENT_ID: garage-bridge\n", nil,
			"garage-bridge",
		},
		{"environment override", base, MapEnv{"UNIFI_MQTT_CLIENT_ID": "from-env"}, "from-env"},
		{"empty key falls back", base + `MQTT_CLIENT_ID: ""` + "\n", nil, "unifi2mqtt-unifi"},
	} {
		cfg, err := Load(strings.NewReader(tc.yaml), tc.env)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := cfg.ClientID(); got != tc.want {
			t.Errorf("%s: ClientID() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A blank or whitespace-bearing client id is legal on the wire and
// almost always a paste accident. Unrefused it produces the eviction
// loop this key exists to end, and that loop names nothing in any log.
func TestBlankClientIDIsRefused(t *testing.T) {
	t.Parallel()

	base := "HOST: h\nAPI_KEY: k\nMQTT_SERVER: b\n"
	for _, tc := range []struct {
		name    string
		yaml    string
		wantErr bool
	}{
		{"unset", base, false},
		{"a real id", base + "MQTT_CLIENT_ID: garage\n", false},
		{"blank", base + `MQTT_CLIENT_ID: "   "` + "\n", true},
		{"leading space", base + `MQTT_CLIENT_ID: " garage"` + "\n", true},
		{"trailing space", base + `MQTT_CLIENT_ID: "garage "` + "\n", true},
	} {
		_, err := Load(strings.NewReader(tc.yaml), MapEnv{})
		switch {
		case tc.wantErr && err == nil:
			t.Errorf("%s: Load() = nil, want an error naming MQTT_CLIENT_ID", tc.name)
		case tc.wantErr && !strings.Contains(err.Error(), "MQTT_CLIENT_ID"):
			t.Errorf("%s: Load() = %v, want an error naming MQTT_CLIENT_ID", tc.name, err)
		case !tc.wantErr && err != nil:
			t.Errorf("%s: Load() = %v, want nil", tc.name, err)
		}
	}
}
