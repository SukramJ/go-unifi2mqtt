// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package config_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/SukramJ/go-unifi2mqtt/internal/version"
)

// The Home Assistant add-on has four files that must agree about the
// same set of options, and every disagreement fails silently in a
// different way:
//
//	config.yaml options    what the user can set
//	config.yaml schema     an option missing here makes the Supervisor
//	                       reject the whole configuration
//	translations/*.yaml    a missing entry shows the raw key
//	                       ("clients_signal_sensor") on the settings page
//	script/run.sh          an option missing here is silently ignored
//	                       at runtime — the worst of the four, because
//	                       everything looks fine
//
// These tests catch an option that is unreachable from the add-on before
// a release does.

const addonDir = "../../addon"

type addonConfig struct {
	Version string         `yaml:"version"`
	Options map[string]any `yaml:"options"`
	Schema  map[string]any `yaml:"schema"`
}

type translation struct {
	Configuration map[string]struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	} `yaml:"configuration"`
}

func loadAddon(t *testing.T) addonConfig {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(addonDir, "config.yaml"))
	if err != nil {
		t.Fatalf("read add-on config: %v", err)
	}
	var cfg addonConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse add-on config: %v", err)
	}
	return cfg
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// missing returns everything in want that is absent from have.
func missing(want []string, have map[string]bool) []string {
	var out []string
	for _, k := range want {
		if !have[k] {
			out = append(out, k)
		}
	}
	return out
}

func TestAddonOptionsAndSchemaAgree(t *testing.T) {
	t.Parallel()

	cfg := loadAddon(t)
	inSchema := make(map[string]bool, len(cfg.Schema))
	for k := range cfg.Schema {
		inSchema[k] = true
	}
	inOptions := make(map[string]bool, len(cfg.Options))
	for k := range cfg.Options {
		inOptions[k] = true
	}

	if got := missing(keys(cfg.Options), inSchema); len(got) > 0 {
		t.Errorf("options without a schema entry (the Supervisor rejects the config): %v", got)
	}
	if got := missing(keys(cfg.Schema), inOptions); len(got) > 0 {
		t.Errorf("schema entries with no default: %v", got)
	}
}

// Without a translation the settings page shows the raw key, which is
// how "clients_signal_sensor" ends up in front of a user.
func TestAddonTranslationsCoverEveryOption(t *testing.T) {
	t.Parallel()

	cfg := loadAddon(t)
	for _, lang := range []string{"en", "de"} {
		raw, err := os.ReadFile(filepath.Join(addonDir, "translations", lang+".yaml"))
		if err != nil {
			t.Errorf("read %s translations: %v", lang, err)
			continue
		}
		var tr translation
		if err := yaml.Unmarshal(raw, &tr); err != nil {
			t.Errorf("parse %s translations: %v", lang, err)
			continue
		}

		have := make(map[string]bool, len(tr.Configuration))
		for k, v := range tr.Configuration {
			have[k] = true
			if strings.TrimSpace(v.Name) == "" {
				t.Errorf("%s: option %q has no name", lang, k)
			}
			if strings.TrimSpace(v.Description) == "" {
				t.Errorf("%s: option %q has no description", lang, k)
			}
		}

		if got := missing(keys(cfg.Options), have); len(got) > 0 {
			t.Errorf("%s: options shown as raw keys on the settings page: %v", lang, got)
		}
		for k := range tr.Configuration {
			if _, ok := cfg.Options[k]; !ok {
				t.Errorf("%s: translation for %q, which is not an option", lang, k)
			}
		}
	}
}

// An option the entrypoint never reads is silently ignored: the user
// sets it, the page accepts it, and nothing happens.
func TestRunScriptPassesEveryOption(t *testing.T) {
	t.Parallel()

	cfg := loadAddon(t)
	raw, err := os.ReadFile("../../script/run.sh")
	if err != nil {
		t.Fatalf("read run.sh: %v", err)
	}

	referenced := make(map[string]bool)
	for _, m := range regexp.MustCompile(`bashio::config '([a-z_]+)`).FindAllStringSubmatch(string(raw), -1) {
		referenced[m[1]] = true
	}

	if got := missing(keys(cfg.Options), referenced); len(got) > 0 {
		t.Errorf("options never read by run.sh (silently ignored at runtime): %v", got)
	}
	for k := range referenced {
		if _, ok := cfg.Options[k]; !ok {
			t.Errorf("run.sh reads %q, which is not an add-on option", k)
		}
	}
}

// The form always sends a port, so an untouched 1883 and a typed one look
// the same to the entrypoint. With mqtt_tls on, it therefore leaves 1883
// to the program, which picks 8883 — as the option's description says. A
// port the Home Assistant service announces as its TLS port is a
// statement and goes through as it is.
func TestRunScriptPicksThePort(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"plain", []string{"opt_mqtt_server=b", "opt_mqtt_port=1883", "opt_mqtt_tls=false"}, "port=1883 tls=false"},
		{"tls with the form's default", []string{"opt_mqtt_server=b", "opt_mqtt_port=1883", "opt_mqtt_tls=true"}, "port=unset tls=true"},
		{"tls with a port", []string{"opt_mqtt_server=b", "opt_mqtt_port=8884", "opt_mqtt_tls=true"}, "port=8884 tls=true"},
		{"service", []string{"svc_host=s", "svc_port=1883", "svc_ssl=false", "opt_mqtt_tls=false"}, "port=1883 tls=false"},
		{"service, tls switched on by hand", []string{"svc_host=s", "svc_port=1883", "svc_ssl=false", "opt_mqtt_tls=true"}, "port=unset tls=true"},
		{"service speaking tls on 1883", []string{"svc_host=s", "svc_port=1883", "svc_ssl=true", "opt_mqtt_tls=false"}, "port=1883 tls=true"},
		{"fallback with tls", []string{"opt_mqtt_tls=true"}, "port=unset tls=true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := runScript(t, `port=${UNIFI_MQTT_PORT-unset} tls=$UNIFI_MQTT_TLS`, tt.env...); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// Without a password the page serves Ingress alone, also on a mapped port;
// with one it asks for it, whoever connects. Half a login goes through as it
// is, and the daemon refuses it.
func TestRunScriptSaysWhoMayOpenThePage(t *testing.T) {
	t.Parallel()

	const show = `user=${UNIFI_WEB_USER-unset} password=${UNIFI_WEB_PASSWORD-unset} ` +
		`proxies=${UNIFI_WEB_TRUSTED_PROXIES-unset} peers=${UNIFI_WEB_ALLOWED_PEERS-unset}`
	for _, tt := range []struct {
		name string
		env  []string
		want string
	}{
		{"no login", nil, "user=unset password=unset proxies=172.30.32.2/32 peers=172.30.32.2/32"},
		{"login", []string{"opt_web_user=a", "opt_web_password=b"}, "user=a password=b proxies=172.30.32.2/32 peers=unset"},
		{"user alone", []string{"opt_web_user=a"}, "user=a password=unset proxies=172.30.32.2/32 peers=172.30.32.2/32"},
		{"password alone", []string{"opt_web_password=b"}, "user=unset password=b proxies=172.30.32.2/32 peers=unset"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := runScript(t, show, tt.env...); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The console's CA file reaches the daemon as it is typed and leaves the
// verification switch alone: the daemon verifies because the file is set.
// Left empty, the daemon sees no CA file at all.
func TestRunScriptPassesTheConsoleCAFile(t *testing.T) {
	t.Parallel()

	const show = `ca=${UNIFI_CA_FILE-unset} verify=${UNIFI_VERIFY_TLS-unset}`
	for _, tt := range []struct {
		name string
		env  []string
		want string
	}{
		{"empty", []string{"opt_unifi_verify_tls=false"}, "ca=unset verify=false"},
		{"empty, verified", []string{"opt_unifi_verify_tls=true"}, "ca=unset verify=true"},
		{"set", []string{"opt_unifi_verify_tls=false", "opt_unifi_ca_file=/ssl/unifi ca.pem"}, "ca=/ssl/unifi ca.pem verify=false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := runScript(t, show, tt.env...); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// runScript runs run.sh with the options (opt_<name>) and the MQTT service
// (svc_<key>) in env, and returns show, a shell text, as it expands where
// the script would start the daemon.
func runScript(t *testing.T, show string, env ...string) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	stub := `
bashio::config() { local v="opt_${1%% *}"; printf '%s' "${!v}"; }
bashio::config.has_value() { local v="opt_$1"; [ -n "${!v}" ]; }
bashio::services.available() { [ -n "$svc_host" ]; }
bashio::services() { local v="svc_$2"; printf '%s' "${!v}"; }
bashio::var.true() { [ "$1" = "true" ]; }
bashio::log.info() { :; }
bashio::log.warning() { :; }
exec() { printf '%s\n' "` + show + `"; exit 0; }
. ../../script/run.sh
`
	cmd := exec.CommandContext(t.Context(), bash, "-c", stub)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run.sh: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// Whatever git keeps out because it holds credentials must stay out of
// the image build as well: `COPY . .` puts everything else into a layer of
// the builder stage, and builder layers end up in caches and registries.
func TestDockerignoreCoversTheCredentialFiles(t *testing.T) {
	t.Parallel()

	lines := func(path string) []string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(string(raw), "\n")
	}
	ignored := lines("../../.dockerignore")
	checked := 0
	for _, pattern := range lines("../../.gitignore") {
		if strings.HasPrefix(pattern, "#") ||
			!strings.Contains(pattern, "cred") && !strings.HasPrefix(pattern, ".env") && pattern != "/config.yaml" {
			continue
		}
		checked++
		// Docker matches from the root of the context, git at any depth
		// unless the pattern starts with a slash.
		want := "**/" + pattern
		if rooted, ok := strings.CutPrefix(pattern, "/"); ok {
			want = rooted
		}
		if !slices.Contains(ignored, want) {
			t.Errorf(".gitignore has %q, .dockerignore lacks %q", pattern, want)
		}
	}
	if checked < 6 {
		t.Errorf("only %d credential patterns found in .gitignore, want at least 6", checked)
	}
}

// The add-on version must equal the binary's: the Supervisor pulls
// ghcr.io/...-addon-{arch}:<version>, so a mismatch means it pulls an
// image that does not exist, or silently runs an older one.
func TestAddonVersionMatchesTheBinary(t *testing.T) {
	t.Parallel()

	if got := loadAddon(t).Version; got != version.Version {
		t.Errorf("add-on version %q != binary version %q", got, version.Version)
	}
}
