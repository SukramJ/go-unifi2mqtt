// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package unifi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// Facade combines the two API flavours behind one contract, so nothing
// above it needs to know which surface answered a call
// (CONCEPT.md §3.3).
//
// The classic client is optional and may fail at runtime. When it does,
// the affected capabilities are switched off and the official path
// keeps running — degrading is the whole reason the split exists. What
// was switched off is tried again after a pause that grows with every
// failure, so it comes back on its own once the console answers.

// Capability names one thing the daemon can do only with the classic
// layer.
type Capability string

// Capabilities.
const (
	// CapHealth is the site health aggregate (WAN status, latency,
	// throughput, client counts).
	CapHealth Capability = "health"
	// CapClientDetails is per-client SSID, signal strength, hostname and
	// the blocked flag.
	CapClientDetails Capability = "client_details"
	// CapPortPower is PoE draw in watts per port.
	CapPortPower Capability = "port_power"
	// CapClientBlock is blocking and unblocking clients.
	CapClientBlock Capability = "client_block"
	// CapDeviceLocate is the locate LED.
	CapDeviceLocate Capability = "device_locate"
	// CapWLANToggle is enabling and disabling an SSID.
	//
	//nolint:gosec // G101 flags this const group; these are capability
	// names, not credentials. The finding lands on the last line of the
	// group rather than on any particular entry.
	CapWLANToggle Capability = "wlan_toggle"
)

// integrationClient is the official API surface the facade delegates to.
type integrationClient interface {
	Info(ctx context.Context) (model.ControllerInfo, error)
	Devices(ctx context.Context, siteID string) ([]model.Device, error)
	DevicesWithDetails(ctx context.Context, siteID string) ([]model.Device, error)
	DeviceStats(ctx context.Context, siteID, deviceID string) (model.DeviceStats, error)
	Clients(ctx context.Context, siteID string) ([]model.Client, error)
	Networks(ctx context.Context, siteID string) ([]model.Network, error)
	WLANs(ctx context.Context, siteID string) ([]model.WLAN, error)
	RestartDevice(ctx context.Context, siteID, deviceID string) error
	PowerCyclePort(ctx context.Context, siteID, deviceID string, portIdx int) error
	AuthorizeGuest(ctx context.Context, siteID, clientID string, minutes int) error
}

// classicClient is the unofficial surface, present only when enabled.
type classicClient interface {
	Login(ctx context.Context) error
	Health(ctx context.Context, siteRef string) (model.Health, error)
	ClientDetails(ctx context.Context, siteRef string) (map[model.MAC]model.Client, error)
	DeviceDetails(ctx context.Context, siteRef string) (map[model.MAC]model.DeviceDetail, error)
	SetClientBlocked(ctx context.Context, siteRef string, mac model.MAC, blocked bool) error
	SetLocate(ctx context.Context, siteRef string, mac model.MAC, on bool) error
	SetWLANEnabled(ctx context.Context, siteRef, wlanID string, enabled bool) error
}

// Facade is the combined client.
type Facade struct {
	integration integrationClient
	classic     classicClient
	// siteRef is the classic API's site identifier ("default"), which
	// differs from the Integration API's UUID.
	siteRef string
	log     *slog.Logger

	// mu guards outages. The classic layer can fail at any time, and
	// several poll loops read the capability set concurrently.
	mu sync.RWMutex
	// outages records what is switched off after a failure, so a broken
	// classic layer is not asked again on every single poll. The key
	// [CapLogin] stands for all capabilities at once.
	outages map[Capability]*outage
	// observe hears every switch of a capability; nil hears nothing.
	observe func(Capability, error)
}

// outage is one switched-off capability, or the login.
type outage struct {
	// failures and refusals count the failed tries so far, those the
	// console refused apart from those it did not answer properly.
	failures, refusals int
	// cause is the last failure.
	cause error
	// until is when the next try is due.
	until time.Time
}

// The pause before a switched-off capability is tried again doubles from
// the first to the second value. A console restarting after an update is
// back within minutes. A login it refused needs a person, and every
// further one brings the account closer to being locked, so those tries
// are few.
const (
	firstRetryPause = time.Minute
	maxRetryPause   = 30 * time.Minute

	firstRefusalPause = 15 * time.Minute
	maxRefusalPause   = 6 * time.Hour
)

// fail records a failed try.
func (o *outage) fail(err error) {
	o.cause = err
	if errors.Is(err, ErrLoginRefused) {
		o.refusals++
	} else {
		o.failures++
	}
}

// pause is the wait after the last failure: the console's own word when
// that is longer, which [parseRetryAfter] limits to maxRefusalPause.
func (o *outage) pause() time.Duration {
	if errors.Is(o.cause, ErrLoginRefused) {
		return max(doubled(firstRefusalPause, maxRefusalPause, o.refusals), retryAfter(o.cause))
	}
	return doubled(firstRetryPause, maxRetryPause, o.failures)
}

// doubled is first, twice as long for every try after the first one, and
// at most limit.
func doubled(first, limit time.Duration, tries int) time.Duration {
	pause := first
	for range tries - 1 {
		if pause *= 2; pause >= limit {
			return limit
		}
	}
	return pause
}

// CapLogin names the classic layer's login to [FacadeConfig.Observe]; it
// is no capability of its own, the login gates all of them.
const CapLogin Capability = "login"

// FacadeConfig configures a [Facade].
type FacadeConfig struct {
	// Integration is the official client. Required.
	Integration integrationClient
	// Classic is the optional classic client; nil disables every
	// capability that needs it.
	Classic classicClient
	// SiteRef is the classic API's site identifier.
	SiteRef string
	// Logger receives diagnostics; nil uses slog.Default().
	Logger *slog.Logger
	// Observe, when set, hears the classic layer's switches for the
	// diagnostic reports: a capability degrading with the error that
	// switched it off, one restored with nil, and the login as [CapLogin]
	// with its outcome at [Facade.StartClassic], with the error when the
	// console refuses it later on, and with nil when a try after that
	// succeeds. Any other failed retry is not reported.
	// It is called synchronously, outside the facade's lock.
	Observe func(c Capability, err error)
}

// NewFacade builds a Facade.
func NewFacade(cfg FacadeConfig) *Facade {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Facade{
		integration: cfg.Integration,
		classic:     cfg.Classic,
		siteRef:     cfg.SiteRef,
		log:         log,
		outages:     make(map[Capability]*outage),
		observe:     cfg.Observe,
	}
}

// Has reports whether a capability is currently available.
//
// The coordinator queries this before building discovery and never
// creates an entity it cannot serve — offering one and failing on click
// is worse than not offering it (CONCEPT.md §3.3).
func (f *Facade) Has(c Capability) bool {
	if f.classic == nil {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.outages[CapLogin] == nil && f.outages[c] == nil
}

// ready reports whether a read may go to the classic layer now: the
// capability is available, or a retry is due — of the login first, when
// that is what is missing.
func (f *Facade) ready(ctx context.Context, c Capability) bool {
	if f.classic == nil {
		return false
	}
	if down, due := f.claimRetry(CapLogin); down {
		if !due {
			return false
		}
		if err := f.classic.Login(ctx); err != nil {
			f.record(ctx, CapLogin, err, true)
			return false
		}
		f.restore(CapLogin)
	}
	down, due := f.claimRetry(c)
	return !down || due
}

// claimRetry reports whether something is switched off and whether its
// next try is due. A due try belongs to the caller that is told so: the
// time of the next one moves on right here, so poll loops arriving
// together make one request and not one each.
func (f *Facade) claimRetry(c Capability) (down, due bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.outages[c]
	if o == nil {
		return false, false
	}
	now := time.Now()
	if now.Before(o.until) {
		return true, false
	}
	o.until = now.Add(o.pause())
	return true, true
}

// failed records a failed classic call of capability c and reports
// whether c was on until now.
//
// A call that failed because its new login was refused says nothing about
// c: it is the login that is out, for all capabilities at once. Calls
// under way together all come back with that one refusal, so only the
// first of them counts.
func (f *Facade) failed(ctx context.Context, c Capability, err error) bool {
	if !errors.Is(err, ErrLoginRefused) {
		return f.record(ctx, c, err, true)
	}
	return f.record(ctx, CapLogin, err, false)
}

// unavailable is the error for a call to a capability that is off: with
// the reason, where one is known.
func (f *Facade) unavailable(c Capability) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	for _, key := range []Capability{CapLogin, c} {
		if o := f.outages[key]; o != nil {
			return fmt.Errorf("%w: %w", ErrCapabilityUnavailable, o.cause)
		}
	}
	return ErrCapabilityUnavailable
}

// command runs a write a person asked for. It never logs in on its own
// account while the login is out; when it is the first to meet the
// refusal, it says so for everybody.
func (f *Facade) command(ctx context.Context, c Capability, call func() error) error {
	if !f.Has(c) {
		return f.unavailable(c)
	}
	err := call()
	if errors.Is(err, ErrLoginRefused) {
		f.failed(ctx, c, err)
	}
	return err
}

// record notes a failure. The first one switches the capability off and
// is logged and observed, as is the first refusal of a login; other than
// that, a failed retry only makes the pause longer, and a failure that was
// no retry changes nothing. It reports
// whether the capability was on until now.
//
// A call that ended because ctx did says nothing about the console and
// changes nothing.
func (f *Facade) record(ctx context.Context, c Capability, err error, retry bool) bool {
	if ctx.Err() != nil {
		return true
	}
	f.mu.Lock()
	o := f.outages[c]
	first := o == nil
	if !first && !retry {
		f.mu.Unlock()
		return false
	}
	if first {
		o = &outage{}
		f.outages[c] = o
	}
	o.fail(err)
	// Refused for the first time is news also when the login was out
	// before: from a console that did not answer to one that wants a
	// person.
	news := first || errors.Is(err, ErrLoginRefused) && o.refusals == 1
	pause := o.pause()
	o.until = time.Now().Add(pause)
	f.mu.Unlock()

	if !news {
		f.log.Debug("unifi.capability_retry_failed",
			slog.String("capability", string(c)),
			slog.String("err", err.Error()),
			slog.Duration("retry_in", pause))
		return false
	}
	if c == CapLogin {
		f.log.Warn("unifi.classic_login_failed",
			slog.String("err", err.Error()),
			slog.Duration("retry_in", pause),
			slog.String("note", "site health, per-client SSID/signal and PoE wattage stay unavailable until the login works"))
	} else {
		f.log.Warn("unifi.capability_degraded",
			slog.String("capability", string(c)),
			slog.String("err", err.Error()),
			slog.Duration("retry_in", pause),
			slog.String("note", "the official API path continues unaffected"))
	}
	if f.observe != nil {
		f.observe(c, err)
	}
	return first
}

// restore switches a capability back on after a success.
func (f *Facade) restore(c Capability) {
	f.mu.Lock()
	was := f.outages[c] != nil
	delete(f.outages, c)
	f.mu.Unlock()

	if was {
		f.log.Info("unifi.capability_restored", slog.String("capability", string(c)))
		if f.observe != nil {
			f.observe(c, nil)
		}
	}
}

// --- official surface, delegated straight through ---

// Info returns the console's application version.
func (f *Facade) Info(ctx context.Context) (model.ControllerInfo, error) {
	return f.integration.Info(ctx)
}

// Devices lists the adopted devices.
func (f *Facade) Devices(ctx context.Context, siteID string) ([]model.Device, error) {
	return f.integration.Devices(ctx, siteID)
}

// DeviceStats fetches one device's latest statistics.
func (f *Facade) DeviceStats(ctx context.Context, siteID, deviceID string) (model.DeviceStats, error) {
	return f.integration.DeviceStats(ctx, siteID, deviceID)
}

// Networks returns the network/VLAN catalogue.
func (f *Facade) Networks(ctx context.Context, siteID string) ([]model.Network, error) {
	return f.integration.Networks(ctx, siteID)
}

// WLANs returns the SSID catalogue.
func (f *Facade) WLANs(ctx context.Context, siteID string) ([]model.WLAN, error) {
	return f.integration.WLANs(ctx, siteID)
}

// RestartDevice reboots a device.
func (f *Facade) RestartDevice(ctx context.Context, siteID, deviceID string) error {
	return f.integration.RestartDevice(ctx, siteID, deviceID)
}

// PowerCyclePort cuts and restores power on a PoE port.
func (f *Facade) PowerCyclePort(ctx context.Context, siteID, deviceID string, portIdx int) error {
	return f.integration.PowerCyclePort(ctx, siteID, deviceID, portIdx)
}

// AuthorizeGuest grants a guest client access.
func (f *Facade) AuthorizeGuest(ctx context.Context, siteID, clientID string, minutes int) error {
	return f.integration.AuthorizeGuest(ctx, siteID, clientID, minutes)
}

// --- combined surface ---

// DevicesWithDetails lists devices with ports, radios and uplinks,
// enriched with the two fields only the classic API has: PoE power draw
// and the locate LED's state.
//
// Both ride one `/stat/device` response, so both are gated on
// CapPortPower — the capability that names that endpoint and the one
// that degrades when it fails.
func (f *Facade) DevicesWithDetails(ctx context.Context, siteID string) ([]model.Device, error) {
	devices, err := f.integration.DevicesWithDetails(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if !f.ready(ctx, CapPortPower) {
		return devices, nil
	}

	details, err := f.classic.DeviceDetails(ctx, f.siteRef)
	if err != nil {
		// A failing enrichment must not fail the poll: the devices are
		// fine, they just have no wattage and no locate read-back.
		f.failed(ctx, CapPortPower, err)
		return devices, nil
	}
	f.restore(CapPortPower)

	for i := range devices {
		detail, ok := details[devices[i].MAC]
		if !ok {
			continue
		}
		devices[i].Locating = detail.Locating
		for j := range devices[i].Ports {
			p := &devices[i].Ports[j]
			if p.PoE == nil {
				continue
			}
			if w, ok := detail.PortPowerW[p.Idx]; ok {
				p.PoE.PowerW = w
			}
		}
	}
	return devices, nil
}

// Clients lists the site's clients, enriched with SSID, signal
// strength, hostname and the blocked flag when the classic layer can
// supply them.
//
// The Integration API decides which clients exist; the classic layer
// only adds fields. That ordering matters: the official surface is the
// one with a schema, and a client missing from the classic response
// must not disappear.
func (f *Facade) Clients(ctx context.Context, siteID string) ([]model.Client, error) {
	clients, err := f.integration.Clients(ctx, siteID)
	if err != nil {
		return nil, err
	}
	if !f.ready(ctx, CapClientDetails) {
		return clients, nil
	}

	details, err := f.classic.ClientDetails(ctx, f.siteRef)
	if err != nil {
		f.failed(ctx, CapClientDetails, err)
		return clients, nil
	}
	f.restore(CapClientDetails)

	for i := range clients {
		d, ok := details[clients[i].MAC]
		if !ok {
			continue
		}
		c := &clients[i]
		c.SSID = d.SSID
		c.SignalDBm = d.SignalDBm
		c.Hostname = d.Hostname
		c.Blocked = d.Blocked
		c.LastSeen = d.LastSeen
		c.ClassicID = d.ClassicID
		// The classic VLAN is authoritative where present: it is what
		// the controller assigned, rather than what we inferred from the
		// client's IP.
		if d.VLAN != 0 {
			c.VLAN = d.VLAN
		}
		if d.Network != "" {
			c.Network = d.Network
		}
	}
	return clients, nil
}

// Health returns the site health aggregate, or
// [ErrCapabilityUnavailable] without the classic layer and while it is
// switched off. The failure that switches it off is returned as it is.
func (f *Facade) Health(ctx context.Context, _ string) (model.Health, error) {
	if !f.ready(ctx, CapHealth) {
		return model.Health{}, ErrCapabilityUnavailable
	}
	h, err := f.classic.Health(ctx, f.siteRef)
	if err != nil {
		if !f.failed(ctx, CapHealth, err) {
			// Reported when it went off; a failed retry is no news.
			return model.Health{}, fmt.Errorf("%w: %w", ErrCapabilityUnavailable, err)
		}
		return model.Health{}, err
	}
	f.restore(CapHealth)
	return h, nil
}

// SetClientBlocked blocks or unblocks a client.
func (f *Facade) SetClientBlocked(ctx context.Context, _ string, mac model.MAC, blocked bool) error {
	return f.command(ctx, CapClientBlock, func() error {
		return f.classic.SetClientBlocked(ctx, f.siteRef, mac, blocked)
	})
}

// SetLocate turns a device's locate LED on or off.
func (f *Facade) SetLocate(ctx context.Context, _ string, mac model.MAC, on bool) error {
	return f.command(ctx, CapDeviceLocate, func() error {
		return f.classic.SetLocate(ctx, f.siteRef, mac, on)
	})
}

// SetWLANEnabled enables or disables an SSID.
func (f *Facade) SetWLANEnabled(ctx context.Context, _, wlanID string, enabled bool) error {
	return f.command(ctx, CapWLANToggle, func() error {
		return f.classic.SetWLANEnabled(ctx, f.siteRef, wlanID, enabled)
	})
}

// StartClassic logs the classic client in and reports whether the layer
// came up.
//
// A failure here is not fatal: it takes every classic capability away
// and lets the daemon run on the official surface alone, until one of
// the reads tries the login again and succeeds. That is the difference
// between "site health is missing" and "the bridge is down".
func (f *Facade) StartClassic(ctx context.Context) bool {
	if f.classic == nil {
		return false
	}
	if err := f.classic.Login(ctx); err != nil {
		// One outage, not six: the login is the one cause of all of them.
		f.record(ctx, CapLogin, err, true)
		return false
	}
	f.log.Info("unifi.classic_enabled")
	if f.observe != nil {
		f.observe(CapLogin, nil)
	}
	return true
}
