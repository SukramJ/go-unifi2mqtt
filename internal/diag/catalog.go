// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package diag is this bridge's part of the diagnostic reports
// (go-bridgeui diagreport): its codes and their guided steps, the
// classifier that reads a report's error into a code, the typed error data
// of a step, the attempts that become connection reports, the environment
// every report carries, and where the reports are kept. CONCEPT.md §12
// names the signal behind every code.
package diag

import "github.com/SukramJ/go-bridgeui/diagreport"

// The codes of this bridge. A code once published keeps its meaning.
const (
	// CodeConsoleUnreachable: the console did not answer (dial, DNS,
	// timeout).
	CodeConsoleUnreachable diagreport.Code = "console-unreachable"
	// CodeConsoleTLS: the console's certificate was refused.
	CodeConsoleTLS diagreport.Code = "console-tls"
	// CodeAPIKeyRefused: the Integration API answered 401 to the API key.
	CodeAPIKeyRefused diagreport.Code = "api-key-refused"
	// CodeCapabilityForbidden: the console answered 403: the key's admin
	// lacks the permission.
	CodeCapabilityForbidden diagreport.Code = "capability-forbidden"
	// CodeIntegrationAPIMissing: neither path prefix has the Integration
	// API (a UniFi Network without it, or not a UniFi console).
	CodeIntegrationAPIMissing diagreport.Code = "integration-api-missing"
	// CodeSiteNotFound: SITE names no site of this console.
	CodeSiteNotFound diagreport.Code = "site-not-found"
	// CodeSiteReserved: the site's reference would publish under a
	// reserved topic level.
	CodeSiteReserved diagreport.Code = "site-reserved"
	// CodeRateLimited: the console kept answering 429 after the advertised
	// wait.
	CodeRateLimited diagreport.Code = "rate-limited"
	// CodeConsoleServerError: the console answered with a server error
	// (5xx).
	CodeConsoleServerError diagreport.Code = "console-server-error"
	// CodeConsoleBadResponse: the console answered with another status or
	// with data the bridge cannot read.
	CodeConsoleBadResponse diagreport.Code = "console-bad-response"
	// CodeConsoleVersionUntested: the console's UniFi Network is older
	// than the version this bridge is verified against (a hint, the start
	// succeeds).
	CodeConsoleVersionUntested diagreport.Code = "console-version-untested"
	// CodeClassicLoginFailed: the classic layer's login was refused or no
	// login endpoint answered.
	CodeClassicLoginFailed diagreport.Code = "classic-login-failed"
	// CodeClassic2FA: the classic account requires two-factor
	// authentication.
	CodeClassic2FA diagreport.Code = "classic-2fa-required"
	// CodeCapabilityUnavailable: a command needs the classic layer, which
	// is off or degraded.
	CodeCapabilityUnavailable diagreport.Code = "capability-unavailable"
	// CodeCommandTargetUnknown: a command names a device, port, client or
	// SSID the bridge has not published in this run.
	CodeCommandTargetUnknown diagreport.Code = "command-target-unknown"
	// CodeCommandRefused: the console refused the command (4xx, or an
	// error in the body of a 200).
	CodeCommandRefused diagreport.Code = "command-refused"
	// CodeCommandQueueFull: more commands arrived than the queue holds.
	CodeCommandQueueFull diagreport.Code = "command-queue-full"
	// CodeCommandExpired: a command waited more than two minutes behind
	// others and was dropped.
	CodeCommandExpired diagreport.Code = "command-expired"
)

// The guided step ids of this bridge's codes.
const (
	GuideCheckConsole   = "check-console"
	GuideCheckTLS       = "check-console-tls"
	GuideNewAPIKey      = "new-api-key"
	GuideAdminRole      = "check-admin-role"
	GuideUpdateNetwork  = "update-network"
	GuideCheckSite      = "check-site"
	GuideRenameTopic    = "rename-site-topic"
	GuideRaiseIntervals = "raise-refresh-intervals"
	GuideWaitReconnect  = "wait-reconnect"
	GuideClassicAccount = "check-classic-account"
	GuideClassic2FA     = "classic-local-admin"
	GuideEnableClassic  = "enable-classic"
	GuideWaitPoll       = "wait-next-poll"
	GuideCheckCommand   = "check-command-target"
	GuideSlowAutomation = "slow-automation"
	GuideSendAgain      = "send-command-again"
)

var (
	issue      = diagreport.Guide{ID: diagreport.GuideReportIssue, Text: "Open an issue with this report."}
	console    = diagreport.Guide{ID: GuideCheckConsole, Text: "Check HOST and PORT, that the console is powered and reachable from the bridge, and the bridge's DNS."}
	tlsG       = diagreport.Guide{ID: GuideCheckTLS, Text: "The console's certificate was refused: set CA_FILE to the certificate that signed it, or, to connect without verification, set VERIFY_TLS to false and no CA_FILE. HOST must be a name or address the certificate carries."}
	apiKey     = diagreport.Guide{ID: GuideNewAPIKey, Text: "Create a new API key in UniFi Network → Settings → Control Plane → Integrations and set it as API_KEY."}
	adminRole  = diagreport.Guide{ID: GuideAdminRole, Text: "Create the API key as an admin with full rights on this site; a read-only admin cannot use the controls."}
	update     = diagreport.Guide{ID: GuideUpdateNetwork, Text: "Update UniFi Network on the console to 10.5 or newer, and check that HOST points to the console itself."}
	site       = diagreport.Guide{ID: GuideCheckSite, Text: "Set SITE to the site's reference as the evidence lists it (usually \"default\")."}
	renameSite = diagreport.Guide{ID: GuideRenameTopic, Text: "The site's reference is a reserved topic level: rename the site in UniFi Network, or run one bridge per site with a different MQTT_TOPIC."}
	intervals  = diagreport.Guide{ID: GuideRaiseIntervals, Text: "Raise REFRESH_DEVICES, REFRESH_DEVICE_STATS and REFRESH_CLIENTS, and check other tools polling the same console."}
	reconnect  = diagreport.Guide{ID: GuideWaitReconnect, Text: "Wait: the bridge retries at the next poll; a console that is updating or rebooting answers again on its own."}
	classicAcc = diagreport.Guide{ID: GuideClassicAccount, Text: "Check CLASSIC_USERNAME and CLASSIC_PASSWORD: a local admin of the console, not a Ubiquiti (SSO) account."}
	classic2FA = diagreport.Guide{ID: GuideClassic2FA, Text: "Create a local admin without two-factor authentication for the bridge and use it as CLASSIC_USERNAME."}
	classicOn  = diagreport.Guide{ID: GuideEnableClassic, Text: "This control needs the classic layer: set CLASSIC_ENABLE and its account; if it is on, check the classic-layer reports for why it degraded."}
	waitPoll   = diagreport.Guide{ID: GuideWaitPoll, Text: "Wait for the next poll after adopting or connecting the target, then send the command again."}
	cmdTarget  = diagreport.Guide{ID: GuideCheckCommand, Text: "Check that the console allows this action for the target (a port without PoE cannot be power-cycled, a client that is no guest cannot be authorized)."}
	slowDown   = diagreport.Guide{ID: GuideSlowAutomation, Text: "Check automations that send many commands at once; the bridge runs them one at a time."}
	sendAgain  = diagreport.Guide{ID: GuideSendAgain, Text: "Send the command again once the console answers; the reports before this one say why it did not."}
)

// Catalog returns this bridge's codes; they extend the common catalog.
func Catalog() diagreport.Catalog {
	c := diagreport.Catalog{}
	for _, e := range []diagreport.Entry{
		{Code: CodeConsoleUnreachable, Responsibility: diagreport.ResponsibilityEnvironment, Summary: "The UniFi console could not be reached.", Steps: []diagreport.Guide{console, reconnect}},
		{Code: CodeConsoleTLS, Responsibility: diagreport.ResponsibilityUser, Summary: "The console's TLS certificate was refused.", Steps: []diagreport.Guide{tlsG}},
		{Code: CodeAPIKeyRefused, Responsibility: diagreport.ResponsibilityUser, Summary: "The console refused the API key.", Steps: []diagreport.Guide{apiKey}},
		{Code: CodeCapabilityForbidden, Responsibility: diagreport.ResponsibilityUser, Summary: "The API key's admin lacks the permission for this.", Steps: []diagreport.Guide{adminRole}},
		{Code: CodeIntegrationAPIMissing, Responsibility: diagreport.ResponsibilityUser, Summary: "The console offers no UniFi Network Integration API.", Steps: []diagreport.Guide{update}},
		{Code: CodeSiteNotFound, Responsibility: diagreport.ResponsibilityUser, Summary: "The configured site does not exist on this console.", Steps: []diagreport.Guide{site}},
		{Code: CodeSiteReserved, Responsibility: diagreport.ResponsibilityUser, Summary: "The site's name collides with a reserved MQTT topic level.", Steps: []diagreport.Guide{renameSite}},
		{Code: CodeRateLimited, Responsibility: diagreport.ResponsibilityUser, Summary: "The console limits the bridge's requests.", Steps: []diagreport.Guide{intervals, reconnect}},
		{Code: CodeConsoleServerError, Responsibility: diagreport.ResponsibilityDevice, Summary: "The console answered with a server error.", Steps: []diagreport.Guide{reconnect}},
		{Code: CodeConsoleBadResponse, Responsibility: diagreport.ResponsibilityBridge, Summary: "The console answered in a way the bridge cannot use.", Steps: []diagreport.Guide{issue}},
		{Code: CodeConsoleVersionUntested, Responsibility: diagreport.ResponsibilityUser, Summary: "The console's UniFi Network is older than the version this bridge is verified against.", Steps: []diagreport.Guide{update}},
		{Code: CodeClassicLoginFailed, Responsibility: diagreport.ResponsibilityUser, Summary: "The classic layer could not log in; site health, client details, PoE wattage and its controls are unavailable.", Steps: []diagreport.Guide{classicAcc}},
		{Code: CodeClassic2FA, Responsibility: diagreport.ResponsibilityUser, Summary: "The classic layer's account requires two-factor authentication.", Steps: []diagreport.Guide{classic2FA}},
		{Code: CodeCapabilityUnavailable, Responsibility: diagreport.ResponsibilityUser, Summary: "The command needs the classic layer, which is off or degraded.", Steps: []diagreport.Guide{classicOn}},
		{Code: CodeCommandTargetUnknown, Responsibility: diagreport.ResponsibilityUser, Summary: "The command names a device, port, client or SSID this bridge does not publish.", Steps: []diagreport.Guide{waitPoll}},
		{Code: CodeCommandRefused, Responsibility: diagreport.ResponsibilityDevice, Summary: "The console refused the command.", Steps: []diagreport.Guide{cmdTarget, issue}},
		{Code: CodeCommandQueueFull, Responsibility: diagreport.ResponsibilityUser, Summary: "More commands arrived than the bridge can queue; some were dropped.", Steps: []diagreport.Guide{slowDown}},
		{Code: CodeCommandExpired, Responsibility: diagreport.ResponsibilityEnvironment, Summary: "A command waited too long for the console and was dropped.", Steps: []diagreport.Guide{sendAgain}},
	} {
		c[e.Code] = e
	}
	return c
}
