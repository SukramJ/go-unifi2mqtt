// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	bridgeui "github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// withReports gives h's coordinator a report store in memory over a
// capture its logger writes to.
func withReports(t *testing.T, h *harness) *diagreport.Store {
	t.Helper()
	red := diagreport.NewRedactor()
	capture := diagreport.NewCapture(slog.DiscardHandler, diagreport.CaptureOptions{Redactor: red})
	st, err := diagreport.Open(diagreport.Options{
		Bridge: diag.Bridge(), Capture: capture, Catalog: diag.Catalog(),
		Classifiers: []diagreport.Classifier{diag.Classify}, Describe: diag.Describe,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.c.diag = newDiagState(st, append([]string{"192.0.2.1"}, diag.SiteIdentifiers(h.c.site.ID, h.c.site.Name, h.c.site.Internal)...))
	h.c.log = slog.New(capture)
	return st
}

// waitReport waits for the first report of kind.
func waitReport(t *testing.T, st *diagreport.Store, kind diagreport.Kind) *diagreport.Report {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if l := st.List(kind); len(l) > 0 {
			r, err := st.Get(l[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %s report", kind)
	return nil
}

// pollAll runs every poll once, as the loops would.
func pollAll(t *testing.T, h *harness) {
	t.Helper()
	ctx := t.Context()
	for _, fn := range []func(context.Context) error{h.c.refreshStatic, h.c.refreshDevices, h.c.refreshDeviceStats, h.c.refreshClients} {
		if err := fn(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func profileCapabilities(p diagreport.DeviceProfile) map[string]diagreport.Capability {
	out := map[string]diagreport.Capability{}
	for i := range p.Capabilities {
		out[p.Capabilities[i].Key] = p.Capabilities[i]
	}
	return out
}

// The site's profile lists the devices with their features, ports and
// radios, and the clients as counts only: no client's name, MAC or
// address reaches either variant.
func TestDeviceProfileOfTheSite(t *testing.T) {
	h := controlHarness(t, "")
	st := withReports(t, h)
	h.src.clients = sampleClients()
	h.src.devices[0].Features = []string{"switching", "ups"}
	pollAll(t, h)

	o := h.c.Onboarding("default")
	rec := st.Begin(diagreport.KindDevice, diagreport.Begin{Subject: "default", Trigger: "request", KeepLog: true})
	mdl, p, err := o.DeviceProfile(rec.Context(t.Context()), "default")
	if err != nil {
		t.Fatal(err)
	}
	if mdl != "UniFi Network 10.5.67" || !p.Known {
		t.Errorf("model %q known %v", mdl, p.Known)
	}
	caps := profileCapabilities(p)
	for key, want := range map[string]diagreport.Coverage{
		"UCG-Ultra#1":                 diagreport.CoverageCurated,
		"UCG-Ultra#1.feature.ups":     diagreport.CoverageUnknown,
		"USW-Pro-24-PoE#1.port.1":     diagreport.CoverageCurated,
		"U6-Pro#1.radio.5g":           diagreport.CoverageCurated,
		"clients.type.WIRELESS":       diagreport.CoverageCurated,
		"clients.filtered":            diagreport.CoverageSkipped,
		"classic.health":              diagreport.CoverageCurated,
		"USW-Pro-24-PoE#1.statistics": diagreport.CoverageCurated,
	} {
		if c, ok := caps[key]; !ok || c.Coverage != want {
			t.Errorf("%s: %+v, want coverage %s", key, c, want)
		}
	}
	if v := caps["clients.total"].Value; v != "6" {
		t.Errorf("clients.total = %q", v)
	}
	if v := caps["clients.type.WIRELESS"].Value; v != "3" {
		t.Errorf("clients.type.WIRELESS = %q", v)
	}
	if v := caps["U6-Pro#1.uplink"].Value; v != "USW-Pro-24-PoE#1" {
		t.Errorf("uplink = %q", v)
	}
	rec.SetDevice(p)
	full := rec.Finish(nil)
	for _, r := range []*diagreport.Report{full, full.Public()} {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, cl := range sampleClients() {
			for _, s := range []string{cl.Name, cl.MAC.String(), cl.MAC.Colon(), cl.ID, addrString(cl.IP)} {
				// The fixtures' short ids ("c2") occur in any hex digest.
				if len(s) > 3 && strings.Contains(string(raw), s) {
					t.Errorf("%s variant carries client value %q", r.Variant, s)
				}
			}
		}
		if r.Variant == diagreport.Public {
			for _, s := range []string{"Gateway", "00:00:5e:00:53:01", "192.0.2.1", "site-uuid"} {
				if strings.Contains(string(raw), s) {
					t.Errorf("public variant carries %q", s)
				}
			}
		}
	}
	if _, _, err := o.DeviceProfile(t.Context(), "other"); !errors.Is(err, bridgeui.ErrUnknownDevice) {
		t.Errorf("other site: %v", err)
	}
}

// Every report the coordinator cuts names the devices, the networks and the
// SSIDs it knows by then, so that the public variant hides them.
func TestReportsIdentifyNetworksAndSSIDs(t *testing.T) {
	h := controlHarness(t, "")
	st := withReports(t, h)
	pollAll(t, h)
	h.c.noteWLANs([]model.WLAN{{ID: "w1", Name: "KimsWLAN"}})
	h.c.mu.Lock()
	h.c.networks = []model.Network{{ID: "n1", Name: "KimsNet"}}
	h.c.mu.Unlock()

	h.c.pollAttempt("static")(errors.New("no answer for KimsWLAN in KimsNet at Gateway"))
	r := waitReport(t, st, diagreport.KindConnection)
	issue := r.Issue()
	for _, n := range []string{"KimsWLAN", "KimsNet", "Gateway"} {
		if strings.Contains(issue, n) {
			t.Errorf("the issue carries %q", n)
		}
	}
	if !strings.Contains(issue, "no answer for") {
		t.Errorf("the error is missing:\n%s", issue)
	}
}

// The learn recording follows the polls: a device going offline and a
// new client are changes.
func TestWatchFollowsThePolls(t *testing.T) {
	h := controlHarness(t, "")
	st := withReports(t, h)
	h.src.clients = sampleClients()[:2]
	pollAll(t, h)

	rec := st.Begin(diagreport.KindRecording, diagreport.Begin{Subject: "default", Trigger: "request"})
	baseline, interval, stop, err := h.c.Onboarding("default").Watch(t.Context(), "default", rec)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	rec.StartRecording(baseline, time.Minute, interval)
	if interval != h.c.cfg.RefreshDevicesDuration() || len(baseline) == 0 {
		t.Errorf("interval %s, baseline %d", interval, len(baseline))
	}

	h.src.mu.Lock()
	h.src.devices[0].State = model.DeviceOffline
	h.src.clients = sampleClients()[:3]
	h.src.mu.Unlock()
	pollAll(t, h)
	rec.StopRecording("test")
	r := rec.Finish(nil)
	got := map[string]string{}
	for _, c := range r.Recording.Changes {
		got[c.Key] = c.From + "→" + c.To
	}
	if got["UCG-Ultra#1.state"] != "ONLINE→OFFLINE" {
		t.Errorf("state change: %v", got)
	}
	if got["clients.total"] != "2→3" {
		t.Errorf("client count change: %v", got)
	}
}

// A command the console refuses leaves a report with the request, the
// console's answer classified, and the target after the nudged poll.
func TestCommandReport(t *testing.T) {
	old := commandFollow
	commandFollow = 10 * time.Millisecond
	t.Cleanup(func() { commandFollow = old })

	h := controlHarness(t, "")
	st := withReports(t, h)
	pollAll(t, h)
	h.src.actuatorErr = &unifi.APIError{Status: 400, Method: "POST", Path: "/v1/x", Code: "api.err.NoPoe"}
	runCommands(t, h.c)
	deliver(h.c, "unifi/set/default/device/00005e005302/port/25/cmd/power_cycle", "PRESS", false)

	r := waitReport(t, st, diagreport.KindCommand)
	if r.Diagnosis.Code != diag.CodeCommandRefused || r.Model != "USW-Pro-24-PoE" {
		t.Errorf("code %q model %q", r.Diagnosis.Code, r.Model)
	}
	if len(r.Sections) != 1 || !strings.Contains(fmt.Sprint(r.Sections[0].Attrs), "port_state") {
		t.Errorf("readback: %+v", r.Sections)
	}
	if len(r.Log) == 0 {
		t.Error("the command's log did not reach its report")
	}
}

// A command the bridge cannot parse is a report too.
func TestRefusedCommandReport(t *testing.T) {
	h := controlHarness(t, "")
	st := withReports(t, h)
	deliver(h.c, "unifi/set/default/device/not-a-mac/cmd/restart", "PRESS", false)
	r := waitReport(t, st, diagreport.KindCommand)
	if r.Diagnosis.Code != diagreport.CodeCommandUnroutable {
		t.Errorf("code %q", r.Diagnosis.Code)
	}
}

// The device poll's first outcome and a failed poll are connection
// reports; the failure carries the console's code.
func TestPollReports(t *testing.T) {
	h := newHarness(t, nil)
	st := withReports(t, h)
	h.src.devicesErr = fmt.Errorf("unifi: GET /devices: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		_ = h.c.loopWithNudge(ctx, "devices", time.Hour, nil, h.c.refreshDevices)
		close(done)
	}()
	r := waitReport(t, st, diagreport.KindConnection)
	cancel()
	<-done
	if r.Trigger != "start" || r.Diagnosis.Code != diag.CodeConsoleUnreachable || r.Subject != diag.Subject {
		t.Errorf("trigger %q code %q subject %q", r.Trigger, r.Diagnosis.Code, r.Subject)
	}
}
