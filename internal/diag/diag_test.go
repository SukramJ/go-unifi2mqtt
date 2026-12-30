// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package diag

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-mqtt"
	"sukramj.dev/go-mqtt/protocol"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/classic"
)

func memReports(t *testing.T, secrets ...string) (*diagreport.Store, *slog.Logger) {
	t.Helper()
	red := diagreport.NewRedactor(secrets...)
	red.AddSecretKey(SecretKeys...)
	capture := diagreport.NewCapture(slog.DiscardHandler, diagreport.CaptureOptions{Redactor: red})
	st, err := diagreport.Open(diagreport.Options{
		Bridge: Bridge(), Capture: capture, Catalog: Catalog(),
		Classifiers: []diagreport.Classifier{Classify}, Describe: Describe,
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, slog.New(capture)
}

func reportsOf(t *testing.T, st *diagreport.Store, kind diagreport.Kind) []*diagreport.Report {
	t.Helper()
	l := st.List(kind)
	out := make([]*diagreport.Report, 0, len(l))
	for i := range l {
		r, err := st.Get(l[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func netErr() error {
	return fmt.Errorf("unifi: GET /v1/info: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
}

func apiErr(status int) error {
	return fmt.Errorf("devices: %w", &unifi.APIError{Status: status, Method: "GET", Path: "/v1/sites/x/devices"})
}

func TestClassify(t *testing.T) {
	startup := func(step string) *diagreport.Report {
		return &diagreport.Report{Kind: diagreport.KindStartup, Steps: []diagreport.Step{
			{Name: StepConfig, Result: diagreport.StepSucceeded},
			{Name: step, Result: diagreport.StepFailed},
		}}
	}
	conn := &diagreport.Report{Kind: diagreport.KindConnection, Subject: Subject}
	cmd := &diagreport.Report{Kind: diagreport.KindCommand, Subject: "aa:bb:cc:dd:ee:ff"}
	for _, tc := range []struct {
		name string
		r    *diagreport.Report
		err  error
		want diagreport.Code
	}{
		{"config", startup(StepConfig), fmt.Errorf("%w:\n  - HOST: required", config.ErrInvalidConfig), diagreport.CodeConfigInvalid},
		{"mqtt tls", startup(StepMQTTTLS), fmt.Errorf("unifi2mqtt: MQTT_TLS_CA: %w", mqtt.ErrInvalidCAFile), diagreport.CodeMQTTTLS},
		{"reserved", startup(StepTopics), errors.New("coordinator: reserved site name"), CodeSiteReserved},
		{"mqtt auth", startup(StepMQTT), &mqtt.ReasonError{Code: protocol.BadUserNameOrPassword}, diagreport.CodeMQTTAuthRefused},
		{"mqtt net", startup(StepMQTT), netErr(), diagreport.CodeMQTTUnreachable},
		{"console net", startup(StepConsole), fmt.Errorf("%w: %w", unifi.ErrNoIntegrationAPI, netErr()), CodeConsoleUnreachable},
		{"no api", startup(StepConsole), fmt.Errorf("%w: %w", unifi.ErrNoIntegrationAPI, apiErr(404)), CodeIntegrationAPIMissing},
		{"key", startup(StepConsole), apiErr(401), CodeAPIKeyRefused},
		{"site", startup(StepSite), fmt.Errorf("integration: %w: %q", unifi.ErrSiteNotFound, "home"), CodeSiteNotFound},
		{"tls", conn, fmt.Errorf("unifi: GET /x: %w", x509UnknownAuthority()), CodeConsoleTLS},
		{"forbidden", conn, apiErr(403), CodeCapabilityForbidden},
		{"rate", conn, apiErr(429), CodeRateLimited},
		{"5xx", conn, apiErr(502), CodeConsoleServerError},
		{"404 on poll", conn, apiErr(404), CodeConsoleBadResponse},
		{"decode", conn, fmt.Errorf("unifi: GET /x: decode response: %w", &unifi.DecodeError{Err: errors.New("unexpected EOF")}), CodeConsoleBadResponse},
		{"2fa", conn, classic.ErrTwoFactorRequired, CodeClassic2FA},
		{"login rejected", conn, fmt.Errorf("%w — check: %w", classic.ErrLoginRejected, apiErr(403)), CodeClassicLoginFailed},
		{"no login endpoint", conn, fmt.Errorf("%w: %w", classic.ErrNoLoginEndpoint, apiErr(404)), CodeClassicLoginFailed},
		{"no login endpoint, net", conn, fmt.Errorf("%w: %w", classic.ErrNoLoginEndpoint, netErr()), CodeConsoleUnreachable},
		{"queue", cmd, &Refusal{Event: EventCommandQueueFull}, CodeCommandQueueFull},
		{"rejected", cmd, &Refusal{Event: EventCommandRejected}, diagreport.CodeCommandUnroutable},
		{"target", cmd, TargetUnknown(errors.New("coordinator: no device")), CodeCommandTargetUnknown},
		{"capability", cmd, unifi.ErrCapabilityUnavailable, CodeCapabilityUnavailable},
		{"command 400", cmd, apiErr(400), CodeCommandRefused},
		{"command refused in a 200", cmd, apiErr(200), CodeCommandRefused},
		{"command 401", cmd, apiErr(401), CodeAPIKeyRefused},
		{"command 5xx", cmd, apiErr(500), CodeConsoleServerError},
	} {
		got, ev, ok := Classify(tc.r, tc.err)
		if !ok || got != tc.want || len(ev) == 0 {
			t.Errorf("%s: got %q %v %v, want %q", tc.name, got, ev, ok, tc.want)
		}
		if _, known := Catalog()[got]; !known && !strings.HasPrefix(string(got), "mqtt-") &&
			got != diagreport.CodeConfigInvalid && got != diagreport.CodeCommandUnroutable {
			t.Errorf("%s: %q is in no catalog", tc.name, got)
		}
	}
	if _, _, ok := Classify(conn, errors.New("other")); ok {
		t.Error("an unknown error was classified")
	}

	// A start that succeeded with warnings: the classic finding first.
	ok := &diagreport.Report{Kind: diagreport.KindStartup, Findings: []diagreport.Finding{
		{Check: CheckVersion, Result: diagreport.FindingWarn, Detail: "UniFi Network 9.4.1 is older"},
		{Check: CheckClassic, Result: diagreport.FindingWarn, Detail: "2FA", Attrs: []diagreport.Attr{{Key: "code", Value: string(CodeClassic2FA)}}},
	}}
	if got, _, done := Classify(ok, nil); !done || got != CodeClassic2FA {
		t.Errorf("classic finding: %q %v", got, done)
	}
	ok.Findings[1].Result = diagreport.FindingOK
	if got, _, done := Classify(ok, nil); !done || got != CodeConsoleVersionUntested {
		t.Errorf("version finding: %q %v", got, done)
	}
	ok.Findings[0].Result = diagreport.FindingOK
	if _, _, done := Classify(ok, nil); done {
		t.Error("a clean start was classified")
	}
}

func x509UnknownAuthority() error {
	return &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
}

func TestClassicCode(t *testing.T) {
	if c := ClassicCode(classic.ErrTwoFactorRequired); c != CodeClassic2FA {
		t.Errorf("2fa: %q", c)
	}
	if c := ClassicCode(errors.New("odd")); c != CodeClassicLoginFailed {
		t.Errorf("fallback: %q", c)
	}
}

func TestDescribe(t *testing.T) {
	if se := Describe(fmt.Errorf("x: %w", &unifi.APIError{Status: 400, Code: "api.err.Invalid"})); se == nil || se.Class != "APIError" || se.Status != "400" || se.Code != "api.err.Invalid" {
		t.Errorf("api: %+v", se)
	}
	if se := Describe(&Refusal{Event: EventCommandRejected}); se == nil || se.Code != EventCommandRejected {
		t.Errorf("refusal: %+v", se)
	}
	if se := Describe(fmt.Errorf("%w: x", unifi.ErrSiteNotFound)); se == nil || se.Class != "ErrSiteNotFound" {
		t.Errorf("sentinel: %+v", se)
	}
	if se := Describe(errors.New("plain")); se != nil {
		t.Errorf("plain: %+v", se)
	}
}

func TestCatalogComplete(t *testing.T) {
	for code, e := range Catalog() {
		if e.Summary == "" || len(e.Steps) == 0 || e.Responsibility == "" {
			t.Errorf("%s: incomplete %+v", code, e)
		}
	}
}

func TestAttempts(t *testing.T) {
	st, _ := memReports(t)
	a := &Attempts{Store: st, FailAfter: 1}
	dev := Attempt{Subject: Subject, Step: "devices"}
	stats := Attempt{Subject: Subject, Step: "device_stats", Quiet: true}

	a.Attempt(dev)(nil)   // start report
	a.Attempt(stats)(nil) // quiet: nothing
	a.Attempt(dev)(nil)   // ordinary success: nothing
	a.Attempt(dev)(netErr())
	a.Attempt(dev)(netErr())      // same run: nothing
	a.Attempt(stats)(apiErr(502)) // a run of its own
	a.Attempt(dev)(nil)
	a.Attempt(dev)(netErr()) // a new run

	got := reportsOf(t, st, diagreport.KindConnection)
	if len(got) != 4 {
		t.Fatalf("%d connection reports, want 4", len(got))
	}
	codes := make([]string, 0, len(got))
	for _, r := range got {
		codes = append(codes, r.Trigger+":"+string(r.Diagnosis.Code))
	}
	joined := strings.Join(codes, " ")
	for _, want := range []string{"start:ok", "failure:" + string(CodeConsoleUnreachable), "failure:" + string(CodeConsoleServerError)} {
		if !strings.Contains(joined, want) {
			t.Errorf("reports %s lack %s", joined, want)
		}
	}
}

// A report never carries the API key or a password, in either variant,
// and the public one hashes the host and the site.
func TestSecretsInNoReport(t *testing.T) {
	cfg := &config.Config{
		Host: "unifi.home.example", Site: "home", APIKey: "fixture-api-key-value",
		ClassicUsername: "bridge-admin", ClassicPassword: "fixture-classic-password",
		MQTTServer: "broker.home.example", MQTTPassword: "fixture-mqtt-password", WebPassword: "fixture-web-password",
	}
	st, log := memReports(t, Secrets(cfg)...)
	a := &Attempts{Store: st}
	done := a.Attempt(Attempt{Subject: Subject, Step: "devices", Identifiers: Identifiers(cfg)})
	log.Warn("unifi.retry", slog.String("subject", Subject), slog.String("api_key", "fixture-api-key-value"),
		slog.String("err", "dial unifi.home.example: refused with fixture-classic-password and fixture-mqtt-password"),
		slog.String("password", "fixture-web-password"))
	done(fmt.Errorf("unifi: GET https://unifi.home.example/proxy: %w", netErr()))

	got := reportsOf(t, st, diagreport.KindConnection)
	if len(got) != 1 {
		t.Fatalf("%d reports", len(got))
	}
	for _, r := range []*diagreport.Report{got[0], got[0].Public()} {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range Secrets(cfg) {
			if strings.Contains(string(raw), s) {
				t.Errorf("%s variant carries %q", r.Variant, s)
			}
		}
		if r.Variant == diagreport.Public && strings.Contains(string(raw), "unifi.home.example") {
			t.Error("public variant carries the host")
		}
	}
	if len(got[0].Log) == 0 {
		t.Error("the report's log is empty: the subject did not reach the capture")
	}
}

// The issue text of a report holds no name of the installation, also where
// no pattern finds it: a host or a login in the middle of a sentence. Names
// every installation has stay readable.
func TestIssueHoldsNoNameOfTheInstallation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "kim-doe")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := &config.Config{
		Host: "console-attic", Site: "house7", MQTTServer: "brokerbox", MQTTLogin: "kimlogin",
		ClassicUsername: "kimadmin", WebUser: "kimweb", WebAllowedHosts: []string{"pagebox"},
		MQTTTopic: config.DefaultMQTTTopic,
		Clients:   config.ClientsConfig{SSIDs: []string{"KimsWLAN"}, Networks: []string{"KimsNet"}},
	}
	st, _ := memReports(t)
	rec := st.Begin(diagreport.KindStartup, diagreport.Begin{Trigger: "start", Global: true})
	rec.Identify("config", Identifiers(cfg)...)
	names := []string{
		"console-attic", "house7", "brokerbox", "kimlogin", "kimadmin", "kimweb", "pagebox", "KimsWLAN", "KimsNet", home, "kim-doe",
	}
	if host := Machine()[0]; host != home {
		names = append(names, host)
	}
	step := rec.Step(StepMQTT)
	err := errors.New("unifi mqtt start failed with " + strings.Join(names, " and "))
	step.End(err)
	r := rec.Finish(err)
	full, err := r.JSON(diagreport.Full)
	if err != nil {
		t.Fatal(err)
	}
	issue := r.Issue()
	for _, n := range names {
		if !strings.Contains(string(full), n) {
			t.Errorf("the full report lacks %q: the test proves nothing", n)
		}
		if strings.Contains(issue, n) {
			t.Errorf("the issue carries %q", n)
		}
	}
	if !strings.Contains(issue, "unifi mqtt start failed") {
		t.Errorf("a common name was hashed:\n%s", issue)
	}
}

func TestDirAndInstall(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if d := Dir(env(map[string]string{"UNIFI_DATA_DIR": "/data", "HOME": "/h"})); d != filepath.FromSlash("/data/diagreports") {
		t.Errorf("data dir: %s", d)
	}
	if d := Dir(env(map[string]string{"XDG_STATE_HOME": "/s"})); d != filepath.FromSlash("/s/unifi2mqtt/diagreports") {
		t.Errorf("xdg: %s", d)
	}
	if d := Dir(env(map[string]string{"HOME": "/h"})); d != filepath.FromSlash("/h/.local/state/unifi2mqtt/diagreports") {
		t.Errorf("home: %s", d)
	}
	if d := Dir(env(nil)); d != "" {
		t.Errorf("none: %s", d)
	}
	no := func(string) bool { return false }
	if i := Install(env(map[string]string{"SUPERVISOR_TOKEN": "x"}), no); i != "addon" {
		t.Errorf("addon: %s", i)
	}
	if i := Install(env(nil), func(p string) bool { return p == "/.dockerenv" }); i != "container" {
		t.Errorf("container: %s", i)
	}
	if i := Install(env(nil), no); i != "binary" {
		t.Errorf("binary: %s", i)
	}
}

func TestEnvironmentHasNoSecretOrHost(t *testing.T) {
	cfg := &config.Config{Host: "unifi.home.example", APIKey: "fixture-api-key-value", WebUser: "u", WebPassword: "fixture-web-password"}
	attrs := Environment(func() *config.Config { return cfg }, func() string { return "10.5.67" })()
	raw, _ := json.Marshal(attrs)
	for _, s := range []string{"unifi.home.example", "fixture-api-key-value", "fixture-web-password"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("environment carries %q", s)
		}
	}
	if !strings.Contains(string(raw), "10.5.67") {
		t.Error("environment lacks the console version")
	}
}
