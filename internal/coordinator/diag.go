// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// commandFollow is how long a command report stays open after the
// failure, so the nudged poll and its log reach it. A test shortens it.
var commandFollow = 3 * time.Second

// commandHistory is the log before the failure a command report starts
// with: the command's arrival and dispatch.
const commandHistory = 30 * time.Second

// diagState is the coordinator's part of the diagnostic reports: the
// console's attempts, the open command reports, and the last polled
// state the device profile and the learn recording read — the devices
// with their details and statistics, the WLAN catalogue, the site health
// and the clients as counts only (no client's name, address or MAC is
// kept here).
type diagState struct {
	reports *diagreport.Store
	console *diag.Attempts
	// ids are the configuration's and the site's identifying values;
	// every report names them for the public variant.
	ids []string

	mu sync.Mutex
	// commandOpen holds the targets with an open command report.
	commandOpen map[string]bool
	devices     []model.Device
	stats       map[model.MAC]model.DeviceStats
	wlans       []model.WLAN
	wlansKnown  bool
	health      *model.Health
	clients     *clientCounts
	watchers    map[int]func()
	nextWatch   int
}

// clientCounts is what a client poll leaves for the reports: counts by
// kind, never a client's identity.
type clientCounts struct {
	total, published int
	byType           map[model.ClientType]int
	guests           int
	authorized       int
	// byVLAN counts by the resolved VLAN, -1 for a client no network
	// matched.
	byVLAN map[int]int
	// byUplink counts by the uplink device; the zero MAC for none.
	byUplink map[model.MAC]int
	// The classic layer's fields, by how many clients carry them.
	withHostname, withSSID, withSignal int
}

// newDiagState builds the attempts over reports (nil records nothing).
// The console's poll loops already retry within a call (HTTP_RETRIES),
// so the first failed poll of a run is a report.
func newDiagState(reports *diagreport.Store, ids []string) diagState {
	return diagState{
		reports: reports,
		console: &diag.Attempts{Store: reports, FailAfter: 1},
		ids:     ids,
		stats:   map[model.MAC]model.DeviceStats{},
	}
}

// identify names the configuration's, the site's, the devices', the
// networks' and the SSIDs' identifiers in rec.
func (c *Coordinator) identify(rec *diagreport.Recorder) {
	rec.Identify("site", c.diag.ids...)
	c.diag.mu.Lock()
	devices, wlans := c.diag.devices, c.diag.wlans
	c.diag.mu.Unlock()
	rec.Identify("device", deviceIdentifiers(devices)...)
	c.mu.RLock()
	networks := c.networks
	c.mu.RUnlock()
	for i := range wlans {
		rec.Identify("network", diag.SiteIdentifiers(wlans[i].ID, wlans[i].Name, "")...)
	}
	for i := range networks {
		rec.Identify("network", diag.SiteIdentifiers(networks[i].ID, networks[i].Name, "")...)
	}
}

// deviceIdentifiers are the devices' MACs (both spellings), UUIDs, names
// and addresses.
func deviceIdentifiers(devices []model.Device) []string {
	out := make([]string, 0, 6*len(devices))
	for i := range devices {
		d := &devices[i]
		out = append(out, d.MAC.String(), d.MAC.Colon(), d.ID, d.ClassicID, d.Name, addrString(d.IP))
	}
	return out
}

// pollAttempt is the attempt of one poll loop. The device poll is the
// console's upstream and gets a start report; the other loops report
// failures only. The health loop has none: its failures are the classic
// layer's, which reports them itself.
func (c *Coordinator) pollAttempt(loop string) func(error, ...diagreport.Attr) {
	if c.diag.reports == nil || loop == "health" {
		return nil
	}
	return c.diag.console.Attempt(diag.Attempt{
		Subject: diag.Subject, Step: loop, Quiet: loop != "devices", Identify: c.identify,
	})
}

// noteDevices keeps the device poll's devices, merged with their details.
func (c *Coordinator) noteDevices(devices []model.Device) {
	c.diag.mu.Lock()
	c.diag.devices = slices.Clone(devices)
	c.diag.mu.Unlock()
	c.fireWatchers()
}

// noteStats keeps one device's statistics.
func (c *Coordinator) noteStats(mac model.MAC, s model.DeviceStats) {
	c.diag.mu.Lock()
	c.diag.stats[mac] = s
	c.diag.mu.Unlock()
}

// noteWLANs keeps the WLAN catalogue.
func (c *Coordinator) noteWLANs(wlans []model.WLAN) {
	c.diag.mu.Lock()
	c.diag.wlans, c.diag.wlansKnown = slices.Clone(wlans), true
	c.diag.mu.Unlock()
	c.fireWatchers()
}

// noteHealth keeps the site health.
func (c *Coordinator) noteHealth(h model.Health) {
	c.diag.mu.Lock()
	c.diag.health = &h
	c.diag.mu.Unlock()
	c.fireWatchers()
}

// forgetHealth drops the site health, which is no longer current.
func (c *Coordinator) forgetHealth() {
	c.diag.mu.Lock()
	c.diag.health = nil
	c.diag.mu.Unlock()
}

// noteClients counts a client poll: all clients the console reported,
// with their resolved network, and how many the filters kept.
func (c *Coordinator) noteClients(all []model.Client, published int) {
	cc := &clientCounts{
		total: len(all), published: published,
		byType: map[model.ClientType]int{}, byVLAN: map[int]int{}, byUplink: map[model.MAC]int{},
	}
	c.mu.RLock()
	networks := c.networks
	c.mu.RUnlock()
	for i := range all {
		cl := &all[i]
		cc.byType[cl.Type]++
		if cl.IsGuest {
			cc.guests++
			if cl.Authorized {
				cc.authorized++
			}
		}
		vlan := cl.VLAN
		if n, ok := model.ResolveNetwork(cl.IP, networks); ok {
			vlan = n.VLAN
		} else if vlan == 0 {
			vlan = -1
		}
		cc.byVLAN[vlan]++
		cc.byUplink[cl.UplinkMAC]++
		if cl.Hostname != "" {
			cc.withHostname++
		}
		if cl.SSID != "" {
			cc.withSSID++
		}
		if cl.SignalDBm != 0 {
			cc.withSignal++
		}
	}
	c.diag.mu.Lock()
	c.diag.clients = cc
	c.diag.mu.Unlock()
	c.fireWatchers()
}

// watch registers fn for every noted poll and returns the func that
// removes it.
func (c *Coordinator) watch(fn func()) func() {
	c.diag.mu.Lock()
	defer c.diag.mu.Unlock()
	if c.diag.watchers == nil {
		c.diag.watchers = map[int]func(){}
	}
	c.diag.nextWatch++
	n := c.diag.nextWatch
	c.diag.watchers[n] = fn
	return func() {
		c.diag.mu.Lock()
		delete(c.diag.watchers, n)
		c.diag.mu.Unlock()
	}
}

func (c *Coordinator) fireWatchers() {
	c.diag.mu.Lock()
	fns := slices.Collect(maps.Values(c.diag.watchers))
	c.diag.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// deviceKeys names each device in the profile and the recording by its
// model and a running number per model, in MAC order: a key that
// describes the product, not the installation.
func deviceKeys(devices []model.Device) map[model.MAC]string {
	sorted := slices.Clone(devices)
	slices.SortFunc(sorted, func(a, b model.Device) int { return strings.Compare(a.MAC.String(), b.MAC.String()) })
	n := map[string]int{}
	out := make(map[model.MAC]string, len(sorted))
	for i := range sorted {
		m := sorted[i].Model
		if m == "" {
			m = "device"
		}
		n[m]++
		out[sorted[i].MAC] = m + "#" + strconv.Itoa(n[m])
	}
	return out
}

// reportCommand records a failed command: the request, the typed cause,
// the target's state after the nudged poll, and the log in between. One
// report per target at a time. It waits for the poll under Run's context and
// ends with it.
func (c *Coordinator) reportCommand(cmd command, err error) {
	if c.diag.reports == nil || err == nil {
		return
	}
	target := cmd.subject()
	c.diag.mu.Lock()
	if c.diag.commandOpen[target] {
		c.diag.mu.Unlock()
		return
	}
	if c.diag.commandOpen == nil {
		c.diag.commandOpen = map[string]bool{}
	}
	c.diag.commandOpen[target] = true
	c.diag.mu.Unlock()

	rec := c.diag.reports.Begin(diagreport.KindCommand, diagreport.Begin{
		Subject: target, Model: c.modelOf(cmd.mac), Trigger: "set", History: commandHistory, KeepLog: true,
	})
	c.identify(rec)
	rec.Identify("target", target, cmd.id)
	st := rec.Step(diag.StepCommand,
		diagreport.Attr{Key: "topic", Value: cmd.topic},
		diagreport.Attr{Key: "payload", Value: cmd.payload},
		diagreport.Attr{Key: "command", Value: cmd.kind.String()},
	)
	st.End(err)
	run, ok := c.runCtx.Load().(context.Context)
	if !ok {
		run = context.Background()
	}
	c.reporting.Go(func() {
		timer := time.NewTimer(commandFollow)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-run.Done(): // the bridge stops: the report as it is
		}
		if s, ok := c.readback(cmd); ok {
			rec.Section(s)
		}
		rec.Finish(err)
		c.diag.mu.Lock()
		delete(c.diag.commandOpen, target)
		c.diag.mu.Unlock()
	})
}

// reportsLast is how long the end of the bridge waits for open reports.
const reportsLast = 2 * time.Second

// finishReports waits for the reports that end with the bridge.
func (c *Coordinator) finishReports() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.reporting.Wait()
		if c.deviceReports != nil {
			c.deviceReports.Wait()
		}
	}()
	select {
	case <-done:
	case <-time.After(reportsLast):
		c.log.Warn("coordinator.reports_cut_off")
	}
}

// reportRefusal records a command the bridge refused before running it:
// one it could not parse, or one the full queue dropped.
func (c *Coordinator) reportRefusal(topic, payload, event, reason string) {
	if c.diag.reports == nil {
		return
	}
	rec := c.diag.reports.Begin(diagreport.KindCommand, diagreport.Begin{Trigger: "set", History: commandHistory, KeepLog: true})
	c.identify(rec)
	err := &diag.Refusal{Event: event}
	st := rec.Step(diag.StepCommand,
		diagreport.Attr{Key: "topic", Value: topic},
		diagreport.Attr{Key: "payload", Value: payload},
		diagreport.Attr{Key: "reason", Value: reason},
	)
	st.End(err)
	rec.Finish(err)
}

// modelOf names a device's product type for the reports.
func (c *Coordinator) modelOf(mac model.MAC) string {
	if mac.IsZero() {
		return ""
	}
	c.diag.mu.Lock()
	defer c.diag.mu.Unlock()
	for i := range c.diag.devices {
		if c.diag.devices[i].MAC == mac {
			return c.diag.devices[i].Model
		}
	}
	return ""
}

// readback is the target as the poll after the command reported it: what
// the console says, not what the hardware physically did.
func (c *Coordinator) readback(cmd command) (diagreport.Section, bool) {
	sec := diagreport.Section{
		Source: "console", Title: "Target after the command",
		Text: "The target as the poll after the command reported it. It says what the console reported, not what the hardware physically did; the locate LED and the SSID switch are read by the static poll, whose nudge may still be running.",
	}
	switch cmd.kind {
	case cmdKindRestart, cmdKindLocate, cmdKindPowerCycle:
		c.diag.mu.Lock()
		defer c.diag.mu.Unlock()
		for i := range c.diag.devices {
			d := &c.diag.devices[i]
			if d.MAC != cmd.mac {
				continue
			}
			sec.Attrs = append(sec.Attrs,
				diagreport.Attr{Key: "model", Value: d.Model},
				diagreport.Attr{Key: "state", Value: string(d.State)},
				diagreport.Attr{Key: "locating", Value: strconv.FormatBool(d.Locating)},
			)
			for _, p := range d.Ports {
				if cmd.kind == cmdKindPowerCycle && p.Idx == cmd.portIdx {
					sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "port_state", Value: string(p.State)})
					if p.PoE != nil {
						sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "poe_state", Value: p.PoE.State})
					} else {
						sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "poe", Value: "none"})
					}
				}
			}
			return sec, true
		}
	case cmdKindBlock, cmdKindAuthorize:
		key := cmd.id
		if !cmd.mac.IsZero() {
			key = cmd.mac.String()
		}
		c.mu.RLock()
		st, ok := c.clients[key]
		c.mu.RUnlock()
		if !ok {
			return sec, false
		}
		sec.Attrs = append(sec.Attrs,
			diagreport.Attr{Key: "type", Value: string(st.client.Type)},
			diagreport.Attr{Key: "home", Value: strconv.FormatBool(st.home)},
			diagreport.Attr{Key: "blocked", Value: strconv.FormatBool(st.client.Blocked)},
			diagreport.Attr{Key: "guest", Value: strconv.FormatBool(st.client.IsGuest)},
			diagreport.Attr{Key: "authorized", Value: strconv.FormatBool(st.client.Authorized)},
		)
		return sec, true
	case cmdKindWLAN:
		c.diag.mu.Lock()
		defer c.diag.mu.Unlock()
		for _, w := range c.diag.wlans {
			if w.ID == cmd.id {
				sec.Attrs = append(sec.Attrs, diagreport.Attr{Key: "enabled", Value: strconv.FormatBool(w.Enabled)})
				return sec, true
			}
		}
	}
	return sec, false
}

// subject is the command's target for the log and the reports: the MAC
// of a device or client, else the client's or SSID's id.
func (cmd command) subject() string {
	if !cmd.mac.IsZero() {
		return cmd.mac.Colon()
	}
	return cmd.id
}
