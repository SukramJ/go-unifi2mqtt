// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package diag

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/SukramJ/go-bridgeui/diagreport"
	"sukramj.dev/go-mqtt"
	"sukramj.dev/go-mqtt/protocol"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi/classic"
)

// The step names of the reports; Classify reads which one failed.
const (
	StepConfig  = "config"
	StepMQTTTLS = "mqtt-tls"
	StepConsole = "console"
	StepSite    = "site"
	StepTopics  = "topics"
	StepMQTT    = "mqtt"
	// StepClassicLogin is the classic layer's login, the first step of
	// its connection reports; a capability's own step is its name.
	StepClassicLogin = "classic-login"
	// StepCommand is the one step of a command report.
	StepCommand = "command"
)

// The checks of the start report.
const (
	// CheckVersion compares the console's UniFi Network version with the
	// one this bridge is verified against.
	CheckVersion = "console-version"
	// CheckClassic is the classic layer's login, when CLASSIC_ENABLE is
	// on; its attribute "code" names the failure's code.
	CheckClassic = "classic-layer"
)

// Subject is the console's name in the reports and in its log records
// ("subject" attribute); ClassicSubject the classic layer's.
const (
	Subject        = "console"
	ClassicSubject = "classic"
)

// ErrTargetUnknown classes a command whose device, port, client or SSID the
// bridge does not publish.
var ErrTargetUnknown = errors.New("command target not published")

// marked is err with a class and its own text.
type marked struct{ class, err error }

func (e marked) Error() string   { return e.err.Error() }
func (e marked) Unwrap() []error { return []error{e.class, e.err} }

// TargetUnknown marks err as [ErrTargetUnknown], keeping its text.
func TargetUnknown(err error) error { return marked{ErrTargetUnknown, err} }

// Refusal is a command the bridge refused itself, named by its log event.
type Refusal struct{ Event string }

func (r *Refusal) Error() string { return "refused: " + r.Event }

// The refusal events (coordinator).
const (
	EventCommandRejected  = "coordinator.command_rejected"
	EventCommandQueueFull = "coordinator.command_queue_full"
	EventCommandExpired   = "coordinator.command_expired"
)

// Classify reads this bridge's failures into its codes and the common ones:
// the start by its failed step or its findings, a poll by its error, a
// command by its refusal or the console's answer.
func Classify(r *diagreport.Report, err error) (diagreport.Code, []string, bool) {
	if r.Kind == diagreport.KindStartup && err == nil {
		return startupFindings(r)
	}
	if err == nil {
		return "", nil, false
	}
	switch r.Kind {
	case diagreport.KindStartup:
		switch failedStep(r) {
		case StepConfig:
			return diagreport.CodeConfigInvalid, configEvidence(err), true
		case StepMQTTTLS:
			return diagreport.CodeMQTTTLS, []string{err.Error()}, true
		case StepTopics:
			return CodeSiteReserved, []string{err.Error()}, true
		case StepMQTT:
			return mqttCode(err)
		case StepConsole, StepSite:
			return ConsoleCode(err)
		}
	case diagreport.KindConnection:
		return ConsoleCode(err)
	case diagreport.KindCommand:
		return commandCode(err)
	case diagreport.KindDiscovery, diagreport.KindDevice, diagreport.KindRecording:
		// The built-in rules'.
	}
	return "", nil, false
}

// startupFindings classifies a start that succeeded with a warning: the
// classic layer that did not log in, then an untested console version.
func startupFindings(r *diagreport.Report) (diagreport.Code, []string, bool) {
	for _, check := range []string{CheckClassic, CheckVersion} {
		for _, f := range r.Findings {
			if f.Check != check || f.Result == diagreport.FindingOK {
				continue
			}
			if check == CheckVersion {
				return CodeConsoleVersionUntested, []string{f.Detail}, true
			}
			code := CodeClassicLoginFailed
			for _, a := range f.Attrs {
				if a.Key == "code" && a.Value != "" {
					code = diagreport.Code(a.Value)
				}
			}
			return code, []string{f.Detail}, true
		}
	}
	return "", nil, false
}

// commandCode classifies a refused or failed command.
func commandCode(err error) (diagreport.Code, []string, bool) {
	ev := []string{err.Error()}
	if rf, ok := errors.AsType[*Refusal](err); ok {
		switch rf.Event {
		case EventCommandQueueFull:
			return CodeCommandQueueFull, []string{rf.Event}, true
		case EventCommandExpired:
			return CodeCommandExpired, []string{rf.Event}, true
		}
		return diagreport.CodeCommandUnroutable, []string{rf.Event}, true
	}
	switch {
	case errors.Is(err, ErrTargetUnknown):
		return CodeCommandTargetUnknown, ev, true
	case errors.Is(err, unifi.ErrCapabilityUnavailable):
		return CodeCapabilityUnavailable, ev, true
	}
	// Below 400 it is the classic API's refusal in the body of a 200.
	if ae, ok := errors.AsType[*unifi.APIError](err); ok && ae.Status < 500 &&
		ae.Status != http.StatusUnauthorized && ae.Status != http.StatusForbidden && ae.Status != http.StatusTooManyRequests {
		return CodeCommandRefused, ev, true
	}
	return ConsoleCode(err)
}

// ConsoleCode classifies an error of the console, either API surface:
// the classic login first (its refusal wraps the console's 401), then
// the transport, then the console's answer.
func ConsoleCode(err error) (diagreport.Code, []string, bool) {
	ev := []string{err.Error()}
	switch {
	case errors.Is(err, classic.ErrTwoFactorRequired):
		return CodeClassic2FA, ev, true
	case errors.Is(err, classic.ErrLoginRejected):
		return CodeClassicLoginFailed, ev, true
	case isTLS(err):
		return CodeConsoleTLS, ev, true
	case isNet(err):
		return CodeConsoleUnreachable, ev, true
	case errors.Is(err, classic.ErrNoLoginEndpoint):
		return CodeClassicLoginFailed, ev, true
	case errors.Is(err, unifi.ErrUnauthorized):
		return CodeAPIKeyRefused, ev, true
	case errors.Is(err, unifi.ErrForbidden):
		return CodeCapabilityForbidden, ev, true
	case errors.Is(err, unifi.ErrNoIntegrationAPI):
		return CodeIntegrationAPIMissing, ev, true
	case errors.Is(err, unifi.ErrSiteNotFound):
		return CodeSiteNotFound, ev, true
	case errors.Is(err, unifi.ErrRateLimited):
		return CodeRateLimited, ev, true
	case errors.Is(err, unifi.ErrCapabilityUnavailable):
		return CodeCapabilityUnavailable, ev, true
	}
	if ae, ok := errors.AsType[*unifi.APIError](err); ok {
		if ae.Status >= 500 {
			return CodeConsoleServerError, ev, true
		}
		return CodeConsoleBadResponse, ev, true
	}
	if _, ok := errors.AsType[*unifi.DecodeError](err); ok {
		return CodeConsoleBadResponse, ev, true
	}
	return "", nil, false
}

// ClassicCode is the code of the classic layer's login failure, for the
// start report's finding.
func ClassicCode(err error) diagreport.Code {
	if code, _, ok := ConsoleCode(err); ok {
		return code
	}
	return CodeClassicLoginFailed
}

// failedStep names the last failed step of r, "" when none failed.
func failedStep(r *diagreport.Report) string {
	for i := len(r.Steps) - 1; i >= 0; i-- {
		if r.Steps[i].Result == diagreport.StepFailed {
			return r.Steps[i].Name
		}
	}
	return ""
}

// configEvidence is the validation's issues, one per line of the error.
func configEvidence(err error) []string {
	if errors.Is(err, config.ErrInvalidConfig) {
		return splitLines(err.Error())
	}
	return []string{err.Error()}
}

func splitLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "- ")); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func mqttCode(err error) (diagreport.Code, []string, bool) {
	if re, ok := errors.AsType[*mqtt.ReasonError](err); ok {
		ev := []string{"broker reason code 0x" + strconv.FormatUint(uint64(re.Code), 16) + " " + re.Code.String()}
		if re.Code == protocol.NotAuthorized || re.Code == protocol.BadUserNameOrPassword {
			return diagreport.CodeMQTTAuthRefused, ev, true
		}
		return diagreport.CodeInternal, ev, true
	}
	if isTLS(err) {
		return diagreport.CodeMQTTTLS, []string{err.Error()}, true
	}
	if isNet(err) {
		return diagreport.CodeMQTTUnreachable, []string{err.Error()}, true
	}
	return "", nil, false
}

func isTLS(err error) bool {
	if errors.Is(err, mqtt.ErrInvalidCAFile) {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	_, ok := errors.AsType[tls.RecordHeaderError](err)
	return ok
}

func isNet(err error) bool {
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// Describe adds the typed fields of this bridge's errors to a step's
// error: the console's HTTP status and error identifier, the broker's
// reason code, the refusal event, the sentinel, the network operation.
func Describe(err error) *diagreport.StepError {
	if ae, ok := errors.AsType[*unifi.APIError](err); ok {
		return &diagreport.StepError{Class: "APIError", Status: strconv.Itoa(ae.Status), Code: ae.Code, Message: err.Error()}
	}
	if re, ok := errors.AsType[*mqtt.ReasonError](err); ok {
		return &diagreport.StepError{
			Class: "ReasonError", Status: fmt.Sprintf("0x%02x %s", byte(re.Code), re.Code), Code: re.Packet, Message: err.Error(),
		}
	}
	if rf, ok := errors.AsType[*Refusal](err); ok {
		return &diagreport.StepError{Class: "Refusal", Code: rf.Event, Message: err.Error()}
	}
	for _, s := range []struct {
		err   error
		class string
	}{
		{classic.ErrTwoFactorRequired, "ErrTwoFactorRequired"},
		{classic.ErrLoginRejected, "ErrLoginRejected"},
		{classic.ErrNoLoginEndpoint, "ErrNoLoginEndpoint"},
		{unifi.ErrNoIntegrationAPI, "ErrNoIntegrationAPI"},
		{unifi.ErrSiteNotFound, "ErrSiteNotFound"},
		{unifi.ErrCapabilityUnavailable, "ErrCapabilityUnavailable"},
		{ErrTargetUnknown, "ErrTargetUnknown"},
	} {
		if errors.Is(err, s.err) {
			return &diagreport.StepError{Class: s.class, Message: err.Error()}
		}
	}
	if _, ok := errors.AsType[*unifi.DecodeError](err); ok {
		return &diagreport.StepError{Class: "DecodeError", Message: err.Error()}
	}
	if oe, ok := errors.AsType[*net.OpError](err); ok {
		return &diagreport.StepError{Class: "net.OpError", Code: oe.Op, Message: err.Error()}
	}
	return nil
}
