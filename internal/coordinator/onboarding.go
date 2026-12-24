// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	bridgeui "github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	"github.com/SukramJ/go-unifi2mqtt/internal/hass"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// Onboarding offers the device actions of the diagnostics section. The
// dashboard's one device is the site, so both act on the whole site: the
// profile lists every adopted UniFi device with its features, ports and
// radios and what the bridge makes of each, the classic layer's
// capabilities, and the clients as counts by kind; the learn recording
// follows the same values from poll to poll. Clients appear as counts
// only, never by name, address or MAC. It
// satisfies go-bridgeui's Onboarding.
type Onboarding struct {
	c *Coordinator
	// site is the dashboard's device ID of the site (internal/web).
	site string
}

// Onboarding returns the coordinator's device actions for the site the
// dashboard shows as siteID.
func (c *Coordinator) Onboarding(siteID string) *Onboarding {
	return &Onboarding{c: c, site: siteID}
}

func (o *Onboarding) check(device string) error {
	if device != o.site {
		return fmt.Errorf("%w: %s", bridgeui.ErrUnknownDevice, device)
	}
	return nil
}

// model names the site's console for the reports.
func (o *Onboarding) model() string {
	if v := o.c.info.ApplicationVersion; v != "" {
		return "UniFi Network " + v
	}
	return "UniFi Network"
}

// noted is a copy of what the polls noted.
type noted struct {
	devices    []model.Device
	stats      map[model.MAC]model.DeviceStats
	wlans      []model.WLAN
	wlansKnown bool
	health     *model.Health
	clients    *clientCounts
}

// snapshot copies what the polls noted.
func (o *Onboarding) snapshot() noted {
	s := &o.c.diag
	s.mu.Lock()
	defer s.mu.Unlock()
	return noted{
		devices: slices.Clone(s.devices), stats: maps.Clone(s.stats), wlans: slices.Clone(s.wlans),
		wlansKnown: s.wlansKnown, health: s.health, clients: s.clients,
	}
}

// DeviceProfile reads the site's profile from the last polls. Every
// adopted device is a capability, and so are its features, ports and
// radios: curated when the discovery builder renders entities for it,
// generic for a device whose type the bridge does not know (it gets the
// base entities only), skipped for one the console marks unsupported,
// unknown for a feature the bridge does not interpret.
func (o *Onboarding) DeviceProfile(ctx context.Context, device string) (string, diagreport.DeviceProfile, error) {
	if err := o.check(device); err != nil {
		return "", diagreport.DeviceProfile{}, err
	}
	n := o.snapshot()
	devices := n.devices
	rec := diagreport.FromContext(ctx)
	o.c.identify(rec)

	p := diagreport.DeviceProfile{Identity: []diagreport.Attr{
		{Key: "version", Value: o.model()},
		{Key: "devices", Value: strconv.Itoa(len(devices))},
	}}
	keys := deviceKeys(devices)
	slices.SortFunc(devices, func(a, b model.Device) int { return strings.Compare(keys[a.MAC], keys[b.MAC]) })
	for i := range devices {
		caps := o.deviceCapabilities(&devices[i], keys, n.stats)
		for j := range caps {
			if caps[j].Coverage == diagreport.CoverageCurated {
				p.Known = true
			}
		}
		p.Capabilities = append(p.Capabilities, caps...)
	}
	p.Capabilities = append(p.Capabilities, o.siteCapabilities(n.wlans, n.wlansKnown, n.health)...)
	p.Capabilities = append(p.Capabilities, o.clientCapabilities(n.clients, keys)...)
	return o.model(), p, nil
}

func entities(infos []hass.EntityInfo) []diagreport.Entity {
	out := make([]diagreport.Entity, 0, len(infos))
	for _, e := range infos {
		out = append(out, diagreport.Entity{Platform: string(e.Platform), ObjectID: e.Key, Category: e.Category, DeviceClass: e.DeviceClass})
	}
	return out
}

// knownFeatures are the device features the bridge interprets.
var knownFeatures = map[string]string{
	"switching":   "ports (link, speed, PoE)",
	"accessPoint": "radios (channel, TX retries)",
	"gateway":     "device type gateway",
}

// deviceCapabilities are one device's capabilities.
func (o *Onboarding) deviceCapabilities(d *model.Device, keys map[model.MAC]string, stats map[model.MAC]model.DeviceStats) []diagreport.Capability {
	k := keys[d.MAC]
	hassOn := o.c.hass != nil
	withEntities := func(infos []hass.EntityInfo) []diagreport.Entity {
		if !hassOn {
			return nil
		}
		return entities(infos)
	}
	dev := diagreport.Capability{
		Key: k, Name: d.Model, Type: string(d.Type), Access: "read", Value: string(d.State),
		Values: stateValues(),
	}
	switch {
	case !d.Supported:
		dev.Coverage, dev.Reason = diagreport.CoverageSkipped, "the console reports the device as not supported (supported: false) and manages it only rudimentarily; most fields stay empty"
	case d.Type == model.DeviceOther:
		dev.Coverage, dev.Mapping = diagreport.CoverageGeneric, "base device entities only: the type is neither gateway, switch nor access point"
		dev.Entities = withEntities(hass.DeviceEntities())
	default:
		dev.Coverage, dev.Mapping = diagreport.CoverageCurated, "device type "+string(d.Type)
		dev.Entities = withEntities(hass.DeviceEntities())
	}
	out := []diagreport.Capability{
		dev,
		{Key: k + ".firmware", Type: "string", Access: "read", Value: d.Firmware, Coverage: diagreport.CoverageCurated, Mapping: "firmware, update_available"},
	}
	if up, ok := keys[d.UplinkMAC]; ok {
		out = append(out, diagreport.Capability{Key: k + ".uplink", Access: "read", Value: up, Coverage: diagreport.CoverageCurated, Mapping: "uplink topology (device attributes)"})
	}
	for _, f := range slices.Sorted(slices.Values(d.Features)) {
		c := diagreport.Capability{Key: k + ".feature." + f, Type: "feature", Access: "read", Value: "true"}
		if m, ok := knownFeatures[f]; ok {
			c.Coverage, c.Mapping = diagreport.CoverageCurated, m
		} else {
			c.Coverage, c.Reason = diagreport.CoverageUnknown, "feature not interpreted by the bridge"
		}
		out = append(out, c)
	}
	if s, ok := stats[d.MAC]; ok {
		out = append(out, diagreport.Capability{
			Key: k + ".statistics", Access: "read", Coverage: diagreport.CoverageCurated,
			Value:   fmt.Sprintf("cpu %.0f%%, memory %.0f%%, uptime %s, %d radio(s) with TX retries", s.CPUPct, s.MemoryPct, s.Uptime.Round(time.Second), len(s.RadioTxRetry)),
			Mapping: "uptime, cpu_utilization, memory_utilization, uplink_tx_bps, uplink_rx_bps",
		})
	}
	locate := diagreport.Capability{Key: k + ".locate", Type: "bool", Access: "readwrite", Value: strconv.FormatBool(d.Locating)}
	if o.c.caps.Has(unifi.CapDeviceLocate) {
		locate.Coverage, locate.Mapping = diagreport.CoverageCurated, "classic layer: locate switch"
	} else {
		locate.Coverage, locate.Reason = diagreport.CoverageSkipped, "needs the classic layer (CLASSIC_ENABLE)"
	}
	out = append(out, locate)
	for i := range d.Ports {
		pt := &d.Ports[i]
		c := diagreport.Capability{
			Key: k + ".port." + strconv.Itoa(pt.Idx), Type: pt.Connector, Access: "read", Unit: "Mbit/s",
			Range: "0.." + strconv.Itoa(pt.MaxSpeedMbps), Value: string(pt.State) + " " + strconv.Itoa(pt.SpeedMbps),
			Coverage: diagreport.CoverageCurated, Mapping: "port link, speed", Entities: withEntities(hass.PortEntities(pt)),
		}
		if pt.PoE != nil {
			c.Mapping += ", PoE " + pt.PoE.Standard + " (" + pt.PoE.State + ")"
		}
		out = append(out, c)
	}
	for i := range d.Radios {
		r := &d.Radios[i]
		out = append(out, diagreport.Capability{
			Key: k + ".radio." + model.BandSegment(r.FrequencyGHz), Type: r.Standard, Access: "read",
			Value:    "channel " + strconv.Itoa(r.Channel) + ", " + strconv.Itoa(r.ChannelWidth) + " MHz",
			Coverage: diagreport.CoverageCurated, Mapping: "radio channel, TX retries", Entities: withEntities(hass.RadioEntities(r)),
		})
	}
	return out
}

func stateValues() []string {
	out := make([]string, 0, 11)
	for _, s := range model.AllDeviceStates() {
		out = append(out, string(s))
	}
	return out
}

// siteCapabilities are the site's health, its WLAN catalogue (counts) and
// the classic layer's capabilities.
func (o *Onboarding) siteCapabilities(wlans []model.WLAN, wlansKnown bool, health *model.Health) []diagreport.Capability {
	var out []diagreport.Capability
	h := diagreport.Capability{Key: "site.health", Access: "read"}
	switch {
	case health != nil:
		h.Value = "wan " + health.WAN.Status + ", lan " + health.LAN.Status + ", wlan " + health.WLAN.Status + ", vpn " + health.VPN.Status
		h.Coverage, h.Mapping = diagreport.CoverageCurated, "classic layer: site health entities"
	case o.c.caps.Has(unifi.CapHealth):
		h.Coverage, h.Reason = diagreport.CoverageSkipped, "not polled yet"
	default:
		h.Coverage, h.Reason = diagreport.CoverageSkipped, "needs the classic layer (CLASSIC_ENABLE)"
	}
	out = append(out, h)
	if wlansKnown {
		on := 0
		for _, w := range wlans {
			if w.Enabled {
				on++
			}
		}
		out = append(out, diagreport.Capability{
			Key: "site.wlans", Access: "read", Value: strconv.Itoa(len(wlans)) + " SSIDs, " + strconv.Itoa(on) + " enabled",
			Coverage: diagreport.CoverageCurated, Mapping: "SSID enabled sensor (switch with CONTROLS.WLAN_ENABLE and the classic layer)",
		})
	}
	for _, cp := range []unifi.Capability{
		unifi.CapHealth, unifi.CapClientDetails, unifi.CapPortPower,
		unifi.CapClientBlock, unifi.CapDeviceLocate, unifi.CapWLANToggle,
	} {
		c := diagreport.Capability{Key: "classic." + string(cp), Type: "capability", Access: "read", Value: strconv.FormatBool(o.c.caps.Has(cp))}
		switch {
		case o.c.caps.Has(cp):
			c.Coverage, c.Mapping = diagreport.CoverageCurated, "classic layer"
		case !o.c.cfg.ClassicEnable:
			c.Coverage, c.Reason = diagreport.CoverageSkipped, "CLASSIC_ENABLE is off"
		default:
			c.Coverage, c.Reason = diagreport.CoverageSkipped, "the classic layer is degraded (see its connection reports)"
		}
		out = append(out, c)
	}
	return out
}

// clientCapabilities are the clients as counts by type, guest state,
// VLAN and uplink device, and how many carry the classic layer's fields.
func (o *Onboarding) clientCapabilities(cc *clientCounts, keys map[model.MAC]string) []diagreport.Capability {
	if !o.c.cfg.Clients.Enable {
		return []diagreport.Capability{{Key: "clients", Access: "read", Coverage: diagreport.CoverageSkipped, Reason: "CLIENTS.ENABLE is off; clients are not polled"}}
	}
	if cc == nil {
		return []diagreport.Capability{{Key: "clients", Access: "read", Coverage: diagreport.CoverageSkipped, Reason: "not polled yet"}}
	}
	count := func(key string, n int, cov diagreport.Coverage, why string) diagreport.Capability {
		c := diagreport.Capability{Key: key, Type: "count", Access: "read", Value: strconv.Itoa(n), Coverage: cov}
		if cov == diagreport.CoverageCurated {
			c.Mapping = why
		} else {
			c.Reason = why
		}
		return c
	}
	out := []diagreport.Capability{
		count("clients.total", cc.total, diagreport.CoverageCurated, "clients the console reports"),
		count("clients.published", cc.published, diagreport.CoverageCurated, "device_tracker and sensors per client"),
		count("clients.filtered", cc.total-cc.published, diagreport.CoverageSkipped, "left out by the CLIENTS filters or CLIENTS.MAX"),
		count("clients.guests", cc.guests, diagreport.CoverageCurated, "guest attribute, authorize button with CONTROLS.GUEST_AUTHORIZE"),
		count("clients.guests_authorized", cc.authorized, diagreport.CoverageCurated, "authorized attribute"),
	}
	for _, t := range slices.Sorted(maps.Keys(cc.byType)) {
		switch t {
		case model.ClientWired, model.ClientWireless, model.ClientVPN, model.ClientTeleport:
			out = append(out, count("clients.type."+string(t), cc.byType[t], diagreport.CoverageCurated, "client type"))
		default:
			out = append(out, count("clients.type."+string(t), cc.byType[t], diagreport.CoverageUnknown, "client type not known to the bridge"))
		}
	}
	for _, v := range slices.Sorted(maps.Keys(cc.byVLAN)) {
		key := "clients.vlan." + strconv.Itoa(v)
		if v < 0 {
			out = append(out, count("clients.vlan.unmapped", cc.byVLAN[v], diagreport.CoverageSkipped, "no network of the catalogue matches the address"))
			continue
		}
		out = append(out, count(key, cc.byVLAN[v], diagreport.CoverageCurated, "network/VLAN attributes"))
	}
	byKey := map[string]int{}
	for mac, n := range cc.byUplink {
		k, ok := keys[mac]
		switch {
		case mac.IsZero():
			k = "none"
		case !ok:
			k = "unknown-device"
		}
		byKey[k] += n
	}
	for _, k := range slices.Sorted(maps.Keys(byKey)) {
		out = append(out, count("clients.uplink."+k, byKey[k], diagreport.CoverageCurated, "uplink attribute"))
	}
	classicCov, why := diagreport.CoverageCurated, "classic layer: hostname, SSID, signal"
	if !o.c.caps.Has(unifi.CapClientDetails) {
		classicCov, why = diagreport.CoverageSkipped, "needs the classic layer (CLASSIC_ENABLE)"
	}
	out = append(out,
		count("clients.with_hostname", cc.withHostname, classicCov, why),
		count("clients.with_ssid", cc.withSSID, classicCov, why),
		count("clients.with_signal", cc.withSignal, classicCov, why),
	)
	return out
}

// values flattens what the polls noted into the recording's keys: the
// devices' state, firmware, ports and radios, the site health and SSID
// counts, and the client counts. Statistics (CPU, memory, rates, uptime)
// change at every poll and are left out.
func (o *Onboarding) values() map[string]string {
	n := o.snapshot()
	devices, wlans, wlansKnown, health, clients := n.devices, n.wlans, n.wlansKnown, n.health, n.clients
	keys := deviceKeys(devices)
	out := map[string]string{}
	for i := range devices {
		d := &devices[i]
		k := keys[d.MAC]
		out[k+".state"] = string(d.State)
		out[k+".firmware"] = d.Firmware
		out[k+".update_available"] = strconv.FormatBool(d.UpdateAvail)
		out[k+".locating"] = strconv.FormatBool(d.Locating)
		if up, ok := keys[d.UplinkMAC]; ok {
			out[k+".uplink"] = up
		}
		for _, p := range d.Ports {
			pk := k + ".port." + strconv.Itoa(p.Idx)
			out[pk+".state"] = string(p.State)
			out[pk+".speed"] = strconv.Itoa(p.SpeedMbps)
			if p.PoE != nil {
				out[pk+".poe"] = p.PoE.State
			}
		}
		for _, r := range d.Radios {
			rk := k + ".radio." + model.BandSegment(r.FrequencyGHz)
			out[rk+".channel"] = strconv.Itoa(r.Channel)
			out[rk+".width"] = strconv.Itoa(r.ChannelWidth)
		}
	}
	if health != nil {
		out["site.health.wan"] = health.WAN.Status
		out["site.health.lan"] = health.LAN.Status
		out["site.health.wlan"] = health.WLAN.Status
		out["site.health.vpn"] = health.VPN.Status
	}
	if wlansKnown {
		on := 0
		for _, w := range wlans {
			if w.Enabled {
				on++
			}
		}
		out["site.wlans.enabled"] = strconv.Itoa(on)
	}
	if clients != nil {
		out["clients.total"] = strconv.Itoa(clients.total)
		out["clients.published"] = strconv.Itoa(clients.published)
		out["clients.guests"] = strconv.Itoa(clients.guests)
		for t, n := range clients.byType {
			out["clients.type."+string(t)] = strconv.Itoa(n)
		}
	}
	return out
}

// Watch feeds the polls into a learn recording: every value that differs
// from the one before as a change, a value that disappeared as a change
// to "". It only listens: it polls nothing more, so its resolution is the
// device poll's interval, and it writes nothing.
func (o *Onboarding) Watch(_ context.Context, device string, rec *diagreport.Recorder) ([]diagreport.Attr, time.Duration, func(), error) {
	if err := o.check(device); err != nil {
		return nil, 0, nil, err
	}
	rec.SetModel(o.model())
	o.c.identify(rec)
	var mu sync.Mutex
	last := o.values()
	baseline := make([]diagreport.Attr, 0, len(last))
	for _, k := range slices.Sorted(maps.Keys(last)) {
		baseline = append(baseline, diagreport.Attr{Key: k, Value: last[k]})
	}
	stop := o.c.watch(func() {
		cur := o.values()
		mu.Lock()
		defer mu.Unlock()
		for _, k := range slices.Sorted(maps.Keys(cur)) {
			if prev, seen := last[k]; !seen || prev != cur[k] {
				rec.Change(k, prev, cur[k])
			}
		}
		for _, k := range slices.Sorted(maps.Keys(last)) {
			if _, ok := cur[k]; !ok {
				rec.Change(k, last[k], "")
			}
		}
		last = cur
	})
	return baseline, o.c.cfg.RefreshDevicesDuration(), stop, nil
}
