// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package integration is the client for the official UniFi Network
// Integration API v1.
//
// It is the daemon's primary data source: API-key authenticated, served
// by the console itself, and backed by a published OpenAPI schema. What
// it cannot do — site health, per-client SSID and signal, PoE power
// draw, client blocking, WLAN toggles — is listed in CONCEPT.md §2.2
// and filled in by the optional classic client.
//
// All methods return domain types from internal/model; the wire structs
// in dto.go never escape this package.
package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"golang.org/x/sync/errgroup"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// API path prefixes, in probe order.
//
// A UniFi OS console (UDM, UCG, UniFi OS Server, …) proxies the Network
// application under /proxy/network; a standalone software controller
// serves it at the root. Probing beats making the operator configure
// it, since the answer is a property of the console, not a preference.
var pathPrefixes = []string{
	"/proxy/network/integration",
	"/integration",
}

// apiKeyHeader is the authentication header. The key travels here and
// never in a URL, which is what keeps it out of error strings and logs.
const apiKeyHeader = "X-API-KEY" //nolint:gosec // header name, not a credential

// pageLimit is the page size for list endpoints. The API caps it at
// 200; asking for the maximum keeps the request count down on sites
// with many clients.
const pageLimit = 200

// maxPages bounds pagination so a console that keeps reporting a
// totalCount it never delivers cannot spin forever.
const maxPages = 100

// detailConcurrency bounds the per-object follow-up calls that several
// endpoints need (network subnets, device ports and uplinks). A site
// with 12 devices and 10 networks would otherwise open 22 connections
// at once against a box that also routes the household's traffic.
const detailConcurrency = 4

// Client talks to one console's Integration API.
type Client struct {
	tr     *unifi.Transport
	apiKey string
	log    *slog.Logger

	// prefix is resolved by Probe and read by every request afterwards.
	// Probe runs once during startup, before the poll goroutines exist,
	// so this needs no synchronisation.
	prefix string
}

// Config configures a [Client].
type Config struct {
	// Transport is the shared HTTP layer. Required.
	Transport *unifi.Transport
	// APIKey authenticates every request.
	APIKey string
	// Logger receives diagnostics; nil uses slog.Default().
	Logger *slog.Logger
}

// New builds a Client. Call [Client.Probe] before the first data call
// to resolve the console's path prefix.
func New(cfg Config) *Client {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Client{
		tr:     cfg.Transport,
		apiKey: cfg.APIKey,
		log:    log,
		// Start on the UniFi OS layout: it covers every current console,
		// so an unprobed client still works against the common case.
		prefix: pathPrefixes[0],
	}
}

// Probe determines the console's API path prefix and returns the
// application version.
//
// It tries each known prefix against `/v1/info` and keeps the first that
// answers. A 401 stops the probe immediately: the key is wrong, and
// trying the other prefix would only produce a second, more confusing
// error.
func (c *Client) Probe(ctx context.Context) (model.ControllerInfo, error) {
	var lastErr error

	for _, prefix := range pathPrefixes {
		var info applicationInfo
		err := c.get(ctx, prefix+"/v1/info", nil, &info)
		if err == nil {
			c.prefix = prefix
			c.log.Debug("integration.probe_ok",
				slog.String("prefix", prefix),
				slog.String("application_version", info.ApplicationVersion))
			return model.ControllerInfo{ApplicationVersion: info.ApplicationVersion}, nil
		}
		if errors.Is(err, unifi.ErrUnauthorized) || errors.Is(err, unifi.ErrForbidden) {
			return model.ControllerInfo{}, err
		}
		lastErr = err
	}

	return model.ControllerInfo{}, fmt.Errorf("%w: %w", unifi.ErrNoIntegrationAPI, lastErr)
}

// Info returns the console's application version.
func (c *Client) Info(ctx context.Context) (model.ControllerInfo, error) {
	var info applicationInfo
	if err := c.get(ctx, c.path("/v1/info"), nil, &info); err != nil {
		return model.ControllerInfo{}, err
	}
	return model.ControllerInfo{ApplicationVersion: info.ApplicationVersion}, nil
}

// Sites lists the sites on this console.
func (c *Client) Sites(ctx context.Context) ([]model.Site, error) {
	raw, err := c.paginate[site](ctx, c.path("/v1/sites"))
	if err != nil {
		return nil, err
	}
	out := make([]model.Site, 0, len(raw))
	for _, s := range raw {
		out = append(out, toSite(s))
	}
	return out, nil
}

// ResolveSite maps a site identifier — either the UUID or the
// `internalReference` an operator would recognise ("default") — onto
// the site record.
//
// Configuration names the site the way the UniFi UI does, but every
// other endpoint takes the UUID, so this translation has to happen once
// at startup.
func (c *Client) ResolveSite(ctx context.Context, name string) (model.Site, error) {
	sites, err := c.Sites(ctx)
	if err != nil {
		return model.Site{}, err
	}
	if len(sites) == 0 {
		return model.Site{}, fmt.Errorf("integration: %w", unifi.ErrNoSites)
	}
	for _, s := range sites {
		if s.ID == name || s.Internal == name || s.Name == name {
			return s, nil
		}
	}

	known := make([]string, 0, len(sites))
	for _, s := range sites {
		known = append(known, s.Internal)
	}
	return model.Site{}, fmt.Errorf("integration: %w: %q (this console has: %v)", unifi.ErrSiteNotFound, name, known)
}

// Devices lists the adopted devices of a site.
//
// The overview response already carries state, model, firmware and the
// update flag, so this alone feeds most device sensors; ports, radios
// and the uplink need [Client.Device] per device.
func (c *Client) Devices(ctx context.Context, siteID string) ([]model.Device, error) {
	raw, err := c.paginate[deviceOverview](ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/devices"))
	if err != nil {
		return nil, err
	}
	out := make([]model.Device, 0, len(raw))
	for i := range raw {
		out = append(out, toDeviceOverview(&raw[i], c.log))
	}
	return out, nil
}

// DevicesWithDetails lists the devices and fills in each one's ports,
// radios and uplink.
//
// Like [Client.Networks] this pays one call per device, because the
// list endpoint carries neither `uplink` nor `interfaces`. Without the
// follow-up every device would report an empty uplink, and Home
// Assistant's via_device topology (CONCEPT.md §6.1) would collapse into
// a flat list.
//
// A device whose detail call fails keeps its overview data — state,
// firmware and the update flag all come from the list, so the useful
// sensors survive a transient failure on one device.
func (c *Client) DevicesWithDetails(ctx context.Context, siteID string) ([]model.Device, error) {
	devices, err := c.Devices(ctx, siteID)
	if err != nil {
		return nil, err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(detailConcurrency)

	for i := range devices {
		g.Go(func() error {
			d, err := c.Device(gctx, siteID, devices[i].ID)
			if err != nil {
				c.log.Warn("integration.device_detail_failed",
					slog.String("device", devices[i].Name),
					slog.String("err", err.Error()))
				devices[i].DetailsMissing = true
				return nil
			}
			// Everything comes from the richer payload except what the
			// detail response has no field for: the ClassicID and the
			// gateway feature.
			d.ClassicID = devices[i].ClassicID
			for _, f := range devices[i].Features {
				if !slices.Contains(d.Features, f) {
					d.Features = append(d.Features, f)
				}
			}
			d.Type = model.DeviceTypeFrom(d.Features, d.Model)
			devices[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	model.ResolveUplinks(devices)
	return devices, nil
}

// Device fetches one device including its ports, radios and uplink.
func (c *Client) Device(ctx context.Context, siteID, deviceID string) (model.Device, error) {
	var d deviceDetails
	if err := c.get(ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/devices/"+url.PathEscape(deviceID)), nil, &d); err != nil {
		return model.Device{}, err
	}
	return toDeviceDetails(&d, c.log), nil
}

// DeviceStats fetches the latest statistics sample for one device.
//
// Callers should skip devices that are not [model.DeviceState.IsOnline]:
// the schema requires no value but `interfaces`, and a sample of a device
// that is offline says nothing about it (CONCEPT.md §8.2).
func (c *Client) DeviceStats(ctx context.Context, siteID, deviceID string) (model.DeviceStats, error) {
	var s deviceStatistics
	path := c.path("/v1/sites/" + url.PathEscape(siteID) + "/devices/" + url.PathEscape(deviceID) + "/statistics/latest")
	if err := c.get(ctx, path, nil, &s); err != nil {
		return model.DeviceStats{}, err
	}
	return toDeviceStats(&s, deviceID, c.log), nil
}

// Clients lists the site's connected clients.
func (c *Client) Clients(ctx context.Context, siteID string) ([]model.Client, error) {
	raw, err := c.paginate[clientOverview](ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/clients"))
	if err != nil {
		return nil, err
	}
	out := make([]model.Client, 0, len(raw))
	for i := range raw {
		out = append(out, toClient(&raw[i], c.log))
	}
	return out, nil
}

// Networks lists the site's network/VLAN catalogue including each
// network's subnets, which are what map a client's IP onto a VLAN
// (CONCEPT.md §2.2).
//
// This costs one call per network on top of the list, because the list
// endpoint omits `ipv4Configuration` entirely — without the follow-up
// every network would come back with no subnets and client→VLAN
// mapping would silently resolve to nothing. Networks live in the
// hourly `static` poll, so the extra requests are cheap.
//
// A network whose detail call fails keeps its overview data and loses
// only its subnets: a transient failure on one VLAN must not take down
// the whole catalogue.
func (c *Client) Networks(ctx context.Context, siteID string) ([]model.Network, error) {
	raw, err := c.paginate[networkOverview](ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/networks"))
	if err != nil {
		return nil, err
	}

	out := make([]model.Network, len(raw))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(detailConcurrency)

	for i := range raw {
		out[i] = toNetworkOverview(&raw[i])

		g.Go(func() error {
			d, err := c.network(gctx, siteID, raw[i].ID)
			if err != nil {
				c.log.Warn("integration.network_detail_failed",
					slog.String("network", raw[i].Name),
					slog.String("err", err.Error()))
				out[i].DetailsMissing = true
				return nil
			}
			out[i] = d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// network fetches one network including its IPv4 configuration.
func (c *Client) network(ctx context.Context, siteID, networkID string) (model.Network, error) {
	var n networkDetails
	if err := c.get(ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/networks/"+url.PathEscape(networkID)), nil, &n); err != nil {
		return model.Network{}, err
	}
	return toNetwork(&n, c.log), nil
}

// WLANs lists the site's SSID catalogue.
func (c *Client) WLANs(ctx context.Context, siteID string) ([]model.WLAN, error) {
	raw, err := c.paginate[wifiBroadcastOverview](ctx, c.path("/v1/sites/"+url.PathEscape(siteID)+"/wifi/broadcasts"))
	if err != nil {
		return nil, err
	}
	out := make([]model.WLAN, 0, len(raw))
	for _, w := range raw {
		out = append(out, toWLAN(w))
	}
	return out, nil
}

// --- actuators ---

// RestartDevice reboots an adopted device.
func (c *Client) RestartDevice(ctx context.Context, siteID, deviceID string) error {
	path := c.path("/v1/sites/" + url.PathEscape(siteID) + "/devices/" + url.PathEscape(deviceID) + "/actions")
	return c.act(ctx, path, deviceActionRequest{Action: "RESTART"})
}

// PowerCyclePort cuts and restores power on a PoE port.
func (c *Client) PowerCyclePort(ctx context.Context, siteID, deviceID string, portIdx int) error {
	path := c.path("/v1/sites/" + url.PathEscape(siteID) + "/devices/" + url.PathEscape(deviceID) +
		"/interfaces/ports/" + strconv.Itoa(portIdx) + "/actions")
	return c.act(ctx, path, portActionRequest{Action: "POWER_CYCLE"})
}

// AuthorizeGuest grants a guest client network access. A minutes value
// of zero uses the site's configured default.
func (c *Client) AuthorizeGuest(ctx context.Context, siteID, clientID string, minutes int) error {
	body := clientActionRequest{Action: "AUTHORIZE_GUEST_ACCESS"}
	if minutes > 0 {
		body.TimeLimitMinutes = &minutes
	}
	path := c.path("/v1/sites/" + url.PathEscape(siteID) + "/clients/" + url.PathEscape(clientID) + "/actions")
	return c.act(ctx, path, body)
}

// --- plumbing ---

func (c *Client) path(suffix string) string { return c.prefix + suffix }

// get reads path into out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.tr.Do(ctx, unifi.Request{
		Method: http.MethodGet,
		Path:   path,
		Query:  q,
		Header: http.Header{apiKeyHeader: []string{c.apiKey}},
		Out:    out,
	})
}

// act has the console carry out an action, at most once.
func (c *Client) act(ctx context.Context, path string, body any) error {
	return c.tr.Do(ctx, unifi.Request{
		Method: http.MethodPost,
		Path:   path,
		Body:   body,
		Header: http.Header{apiKeyHeader: []string{c.apiKey}},
		Once:   true,
	})
}

// paginate walks a list endpoint to completion.
//
// The API returns `totalCount` alongside each page, so the loop knows
// when it is done without relying on a short page — which matters
// because a page can legitimately come back short of `limit` while more
// results remain.
func (c *Client) paginate[T any](ctx context.Context, path string) ([]T, error) {
	var out []T

	for offset, pages := 0, 0; ; pages++ {
		if pages >= maxPages {
			c.log.Warn("integration.pagination_capped",
				slog.String("path", path),
				slog.Int("pages", pages),
				slog.Int("collected", len(out)))
			return out, nil
		}

		q := url.Values{
			"offset": []string{strconv.Itoa(offset)},
			"limit":  []string{strconv.Itoa(pageLimit)},
		}
		var p page[T]
		if err := c.get(ctx, path, q, &p); err != nil {
			return nil, err
		}

		out = append(out, p.Data...)

		// Stop on an empty page even if totalCount claims more: without
		// this an inconsistent count would loop until the page cap.
		if len(p.Data) == 0 {
			return out, nil
		}
		offset += len(p.Data)
		if int64(offset) >= p.TotalCount {
			return out, nil
		}
	}
}
