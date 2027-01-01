// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

// Package coordinator orchestrates the UniFi → MQTT data flow.
//
// One coordinator owns the console client and the MQTT publisher and
// runs a fan-out of long-lived goroutines — one per polling cadence —
// until its context is cancelled or a loop returns a fatal error.
//
// The split between loops follows how fast the underlying data actually
// changes, not how it is grouped in the API (CONCEPT.md §8.1):
//
//	devices  60 s   state, firmware, update available
//	stats    60 s   CPU, memory, uptime, uplink rates (one call per device)
//	clients  30 s   presence, IP, SSID, signal (with CLIENTS.ENABLE)
//	health   60 s   site health and WAN values (with the classic layer)
//	static    1 h   ports, radios, uplinks, network and WLAN catalogues
//
// The periods are the defaults of the REFRESH_* settings. Device details
// sit on the hourly loop because cabling and radio configuration change
// rarely, while the per-device statistics that do change constantly stay
// on the fast one. Polling everything on the fast cadence would cost
// 1+2N requests per minute against a box that also routes the
// household's traffic.
package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	"golang.org/x/sync/errgroup"

	"sukramj.dev/go-hamqtt/discovery"
	hapub "sukramj.dev/go-hamqtt/publisher"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
	"github.com/SukramJ/go-unifi2mqtt/internal/hass"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/state"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
	"github.com/SukramJ/go-unifi2mqtt/internal/version"
)

// Capabilities reports which optional features the console client can
// currently serve. The coordinator queries it before announcing an
// entity, so it never offers one it cannot back with values
// (CONCEPT.md §3.3).
type Capabilities interface {
	Has(c unifi.Capability) bool
}

// noCapabilities is the nil-safe default: without a classic layer there
// is nothing extra to offer.
type noCapabilities struct{}

func (noCapabilities) Has(unifi.Capability) bool { return false }

// Source is the console-side contract, narrowed to what the coordinator
// reads. Defined here rather than imported so tests can stub it without
// dragging in the HTTP machinery.
type Source interface {
	Info(ctx context.Context) (model.ControllerInfo, error)
	Devices(ctx context.Context, siteID string) ([]model.Device, error)
	DevicesWithDetails(ctx context.Context, siteID string) ([]model.Device, error)
	DeviceStats(ctx context.Context, siteID, deviceID string) (model.DeviceStats, error)
	Networks(ctx context.Context, siteID string) ([]model.Network, error)
	WLANs(ctx context.Context, siteID string) ([]model.WLAN, error)
	Clients(ctx context.Context, siteID string) ([]model.Client, error)
	// Health returns the site aggregate, or unifi.ErrCapabilityUnavailable
	// when the classic layer is off — which is a configuration choice,
	// not a failure.
	Health(ctx context.Context, siteID string) (model.Health, error)

	// Actuators. The classic-only ones return
	// unifi.ErrCapabilityUnavailable when that layer is off; the
	// coordinator asks Capabilities.Has before offering the entity, so
	// that should not happen in practice.
	RestartDevice(ctx context.Context, siteID, deviceID string) error
	PowerCyclePort(ctx context.Context, siteID, deviceID string, portIdx int) error
	AuthorizeGuest(ctx context.Context, siteID, clientID string, minutes int) error
	SetLocate(ctx context.Context, siteID string, mac model.MAC, on bool) error
	SetClientBlocked(ctx context.Context, siteID string, mac model.MAC, blocked bool) error
	SetWLANEnabled(ctx context.Context, siteID, wlanID string, enabled bool) error
}

// Deps bundles the wired-in collaborators. A struct rather than a long
// parameter list so test setup can swap one dependency at a time.
type Deps struct {
	Cfg    *config.Config
	Site   model.Site
	Source Source
	MQTT   Publisher
	// Info is what the console reported at startup; republished on the
	// bridge info topic.
	Info model.ControllerInfo
	// Subscriber receives the Home Assistant birth message. Nil disables
	// re-announcing on Home Assistant restarts.
	Subscriber Subscriber
	// Capabilities reports which classic-layer features are available.
	// Nil means none, which is the correct reading when the classic
	// layer is off.
	Capabilities Capabilities
	// Store, when non-nil, receives a copy of everything polled so the
	// diagnostic web UI can render it. Nil keeps the daemon a pure MQTT
	// bridge with no second copy of the data.
	Store *state.Store
	// Logger receives diagnostics; nil uses slog.Default().
	Logger *slog.Logger

	// SetLogLevel applies `<name>/maintenance/set/loglevel` to the
	// daemon's own handler. Nil refuses the command with a warning.
	SetLogLevel func(slog.Level)
	// Supervised answers whether something restarts the process after a
	// clean exit; `<name>/maintenance/set/restart` is refused unless it
	// answers true. Nil refuses.
	Supervised func() bool
	// Shutdown starts the daemon's graceful shutdown — the path a signal
	// takes, which writes `<name>/connected` 0 and exits 0. It is what a
	// maintenance restart calls.
	Shutdown func()
	// RestartLatch is how long after the process start a maintenance
	// `restart` is refused ([hapub.InstanceConfig.RestartLatch]): zero is
	// the library's default (30 s), a negative value none. Production
	// leaves it zero; tests that restart a freshly started daemon pass a
	// negative value.
	RestartLatch time.Duration
	// Clock stamps the status objects' `ts`; nil is [time.Now]. Tests
	// pin it so the published surface is reproducible.
	Clock func() time.Time
	// Reports receives the diagnostic reports of the poll loops and the
	// commands; nil records none.
	Reports *diagreport.Store
	// Identifiers are the configuration's identifying values (host,
	// broker, accounts) every report names for its public variant.
	Identifiers []string
	// Heads carries each kept report's head to `<name>/maintenance/report`;
	// nil publishes none.
	Heads *diagreport.Heads
	// SiteDevice is the dashboard's device ID of the site. The daemon
	// serves one site, so `<name>/maintenance/set/report` cuts its device
	// profile whatever the payload names. Needs Reports.
	SiteDevice string
}

// ProjectName is `<name>/info`'s `name`: the Go project, deliberately
// not `unifi2mqtt`, which is hobbyquaker's npm package — a tool reading
// `info` would offer that package's versions as an update for this
// daemon (openccu-loom ADR 0083).
const ProjectName = "go-unifi2mqtt"

// Coordinator is the UniFi → MQTT data-flow root.
type Coordinator struct {
	cfg    *config.Config
	site   model.Site
	src    Source
	sub    Subscriber
	caps   Capabilities
	info   model.ControllerInfo
	log    *slog.Logger
	topics topicBuilder
	pub    *publisher
	store  *state.Store

	// mu guards the cross-loop caches below. The static loop writes them
	// and the fast loops read them, so a plain map would race.
	mu sync.RWMutex
	// details holds the per-device data only the detail endpoint carries
	// (ports, radios, uplink), refreshed by the static loop and merged
	// into every device publish.
	details map[model.MAC]model.Device
	// networks is the catalogue the client VLAN mapping resolves against.
	networks []model.Network
	// seen tracks which devices have been published, so one that
	// disappears can have its topics cleared instead of lingering.
	seen map[model.MAC]bool
	// missing counts, per device in seen, the device polls in a row that
	// did not list it; see [Coordinator.sweepDevices].
	missing map[model.MAC]absence
	// left is the devices the broker holds as online and no poll of this run
	// has listed, with the polls since; offlineDue those to be said offline.
	left       map[model.MAC]absence
	offlineDue map[model.MAC]bool
	// listEmpty records that the last device poll listed no device.
	listEmpty bool
	// announced maps a device to the discovery config topics it created,
	// which is what makes removing its entities possible when it
	// disappears or loses a port.
	announced map[model.MAC][]string
	// announcedClients is the same for clients, keyed by client key.
	announcedClients map[string][]string
	// clients holds presence state between polls: a client is only
	// declared away after AWAY_TIMEOUT, not on the first missed poll.
	clients map[string]clientState
	// clientsPolled is when the client list was last read; clientsMissed is
	// that a later try failed. Only the clients loop uses them.
	clientsPolled time.Time
	clientsMissed bool
	// deviceIDToMAC resolves the uplink UUIDs clients report, refreshed
	// by the static loop alongside the device details.
	deviceIDToMAC map[string]model.MAC
	// wlanIDs is every SSID id the WLAN catalogue reported in this run,
	// for the migration sweep's ownership test.
	wlanIDs map[string]bool
	// wlanByID is the latest catalogue record per SSID id listed in this
	// run, which the one-time re-point of 1.x discovery configs renders an
	// SSID switch from (repoint.go) and a command's id is looked up in.
	wlanByID map[string]model.WLAN
	// wlanMissing counts, per SSID in wlanByID, the static polls in a row
	// that did not list it; see [Coordinator.goneWLANsLocked].
	wlanMissing map[string]absence
	// wlanConfigs is the discovery config announced per SSID id.
	wlanConfigs map[string]string
	// idAsked is the console's id of a device for which the details were
	// asked for early, see [Coordinator.refreshDevices].
	idAsked map[model.MAC]string
	// window serialises the snapshot windows over the discovery
	// prefix: who sends may open one. The orphan reconcile and the 1.x re-point both open one,
	// and two concurrent windows on the same filter would share one
	// broker-side subscription: the first UNSUBSCRIBE would end the
	// second window early.
	window chan struct{}

	// hass builds discovery payloads; nil when HASS_ENABLE is false.
	hass *hass.Discovery
	// rediscover carries Home Assistant birth messages from the MQTT
	// read loop to the goroutine that re-announces discovery. Buffered
	// with room for one: several births in a row need one re-announce.
	rediscover chan struct{}
	// owing wakes [Coordinator.keepConfigs]; infoOwed is that the broker did
	// not take `<name>/info`.
	owing    chan struct{}
	infoOwed atomic.Bool
	// connects wakes who waits for the broker; linkDown is that it is known
	// to be away.
	connects beat
	linkDown atomic.Bool
	// healthAnnounced records that the site-health entities have been
	// announced at least once in this process, which is the orphan
	// sweep's ClassSite readiness signal. It only ever moves forward —
	// the announce latch that a reconnect re-opens is
	// [Coordinator.healthDiscovered].
	healthAnnounced atomic.Bool
	// healthRead is when the site health was last read, or the first try;
	// healthCleared that its items were taken back. Only the health loop uses
	// them.
	healthRead    time.Time
	healthCleared bool

	// readyDevices, readyStatic and readyClients record that a loop has
	// completed one cycle that actually produced data. The orphan
	// reconcile gates on them: an empty announced set means "not polled
	// yet" until the corresponding source says otherwise, and sweeping
	// before that would delete every entity the daemon owns.
	readyDevices atomic.Bool
	readyStatic  atomic.Bool
	readyClients atomic.Bool
	// reconcileTimeout and reconcileWindow are the sweep's two waits.
	reconcileTimeout time.Duration
	reconcileWindow  time.Duration

	// commands carries parsed inbound commands from the MQTT read loop
	// to the goroutine that executes them, so the handler never blocks.
	commands chan command
	// nudgeDevices and nudgeClients let a completed command pull the
	// affected object's state forward, instead of waiting out the poll
	// interval.
	nudgeDevices chan struct{}
	nudgeClients chan struct{}
	// nudgeStatic pulls the *static* loop forward, for what it alone does:
	// the state of the locate LED and the SSID toggle after a command
	// (nudging the device loop for those republishes a snapshot it never
	// refreshed), the entities of a device that is new or back, those a
	// regained capability brings, and all of them after a broker reconnect.
	nudgeStatic chan struct{}

	// --- the go-hamqtt planes (plane.go) ---

	// direct is the publisher the bridge availability marker goes out
	// through, deliberately not the circuit breaker the rest of the
	// traffic rides. Nil means "the same one as everything else", which
	// is what every test wants and what a daemon without a breaker
	// would have. See [planePublisher.Publish].
	direct Publisher
	// newRuntime rebuilds the discovery runtime. It is a factory rather
	// than an instance because everything a [hapub.Runtime] remembers —
	// what it superseded, declared and announced — is a statement about
	// one *broker connection*, while the object would otherwise live for
	// the process. A QoS 0 retraction to a dying socket returns nil (that
	// only means Write+Flush returned), the memo records it done, and an
	// in-process retry after the reconnect would not send it again. A new
	// runtime per connection starts without that memory.
	//
	// The sweep's ownership evidence deliberately does NOT live in the
	// runtime — it is [publisher.published], which survives the swap —
	// so the rebuild cannot weaken the claim gate. See reconcile.go.
	newRuntime func() *hapub.Runtime
	// haRuntime is the current one. Never store the result of ha()
	// across a call that can block on the broker: a reconnect swaps it
	// underneath, and acting on the old one is the defect the swap
	// exists to remove.
	haRuntime atomic.Pointer[hapub.Runtime]
	// router subscribes the command tree and the maintenance commands.
	// Nil until Run wires it.
	router *hapub.CommandRouter
	// routed is that the router's subscriptions stand.
	routed bool
	// instance publishes `<name>/info` and serves the maintenance topics
	// (mqtt-smarthome 2.0 §6 and §7).
	instance *hapub.Instance
	// upstream is the `<name>/connected` level this daemon last decided:
	// 2 while the console answers the device poll, 1 while it does not.
	// It lives here rather than only in the runtime because the runtime
	// is rebuilt on every reconnect and starts at 1 again; see
	// [Coordinator.announceConnected].
	upstream atomic.Int32
	// healthDiscovered is the one-shot latch for the site-health configs,
	// and it is deliberately NOT healthAnnounced: that one is the sweep's
	// readiness signal and must only ever move forward, while this one is
	// cleared on every (re)connect so a broker that came back without its
	// retained store gets the health configs again.
	healthDiscovered atomic.Bool
	// clientsDiscovered records which clients' configs have been
	// announced, for the same reason and with the same reset.
	clientsDiscovered map[string]bool
	// clientsEpoch counts the resets of clientsDiscovered. An announcement
	// under way during a reset carries the older number and does not mark
	// its client as done.
	clientsEpoch int
	// liveCaps is each capability as [Coordinator.syncCapabilities] last
	// saw it.
	liveCaps map[unifi.Capability]bool
	// everLive holds the capabilities that were available at least once in
	// this process, see [Coordinator.offered].
	everLive sync.Map

	// diag is the coordinator's part of the diagnostic reports (diag.go).
	diag diagState
	// reporting counts the command reports still open.
	reporting sync.WaitGroup

	// deviceReports runs `maintenance/set/report`; nil without Reports.
	deviceReports *bridgeui.DeviceReports
	siteDevice    string
	heads         *diagreport.Heads
	// runCtx is Run's context, under which a requested device report runs:
	// the command handler's own ends when it returns.
	runCtx atomic.Value
}

// New builds a Coordinator from deps.
func New(d Deps) *Coordinator {
	log := d.Logger
	if log == nil {
		log = slog.Default()
	}

	caps := d.Capabilities
	if caps == nil {
		caps = noCapabilities{}
	}

	topics := newTopicBuilder(d.Cfg.MQTTTopic, d.Site.Internal)
	c := &Coordinator{
		cfg:               d.Cfg,
		site:              d.Site,
		src:               d.Source,
		caps:              caps,
		store:             d.Store,
		info:              d.Info,
		sub:               d.Subscriber,
		log:               log,
		topics:            topics,
		pub:               newPublisher(d.MQTT, commandFilters(topics), d.Clock, log),
		details:           make(map[model.MAC]model.Device),
		seen:              make(map[model.MAC]bool),
		missing:           make(map[model.MAC]absence),
		left:              make(map[model.MAC]absence),
		offlineDue:        make(map[model.MAC]bool),
		announced:         make(map[model.MAC][]string),
		announcedClients:  make(map[string][]string),
		clients:           make(map[string]clientState),
		deviceIDToMAC:     make(map[string]model.MAC),
		wlanIDs:           make(map[string]bool),
		wlanByID:          make(map[string]model.WLAN),
		wlanMissing:       make(map[string]absence),
		wlanConfigs:       make(map[string]string),
		idAsked:           make(map[model.MAC]string),
		rediscover:        make(chan struct{}, 1),
		owing:             make(chan struct{}, 1),
		commands:          make(chan command, commandQueueSize),
		window:            make(chan struct{}, 1),
		nudgeDevices:      make(chan struct{}, 1),
		nudgeClients:      make(chan struct{}, 1),
		nudgeStatic:       make(chan struct{}, 1),
		reconcileTimeout:  defaultReconcileTimeout,
		reconcileWindow:   defaultReconcileWindow,
		clientsDiscovered: make(map[string]bool),
		liveCaps:          make(map[unifi.Capability]bool),
		diag:              newDiagState(d.Reports, append(slices.Clone(d.Identifiers), diag.SiteIdentifiers(d.Site.ID, d.Site.Name, d.Site.Internal)...)),
	}
	c.pub.owed = func() { c.nudge(c.owing) }
	if d.Cfg.HASSEnable {
		c.hass = hass.New(c.DiscoveryConfig(d.Cfg.HASSBaseTopic, d.Cfg.Language))
	}

	// The planes are built here, before any MQTT client exists, because
	// the Last Will is part of CONNECT and the will is the runtime's own
	// statement: main reads [Coordinator.Will] to build the client it
	// will later hand back through SetPublisher/SetSubscriber. The
	// transport resolves both of those per call, so nothing is captured
	// before it is wired.
	tr := c.planeTransport()
	c.newRuntime = func() *hapub.Runtime { return hapub.New(tr, c.RuntimeConfig(log)) }
	c.haRuntime.Store(c.newRuntime())
	// The runtime starts every connection at 1, and so does this: the
	// console was reachable a moment ago, at startup, but nothing claims
	// it is operational until the first device poll says so.
	c.upstream.Store(discovery.ConnectedBroker)

	var commands map[string]hapub.MaintenanceHandler
	if d.Reports != nil {
		c.siteDevice = d.SiteDevice
		c.deviceReports = &bridgeui.DeviceReports{Store: d.Reports, Onboarding: c.Onboarding(d.SiteDevice), Logger: log}
		commands = map[string]hapub.MaintenanceHandler{"report": c.reportMaintenance}
	}
	c.heads = d.Heads
	c.instance = hapub.NewInstance(tr, hapub.InstanceConfig{
		Layout:  hass.NewLayout(c),
		Name:    ProjectName,
		Version: version.Version,
		// What `bridge/info` carried before 2.0, as project fields. The
		// console's host is `console_host` because `host` is the spec's
		// own field, this daemon's host name.
		Extra: map[string]any{
			"site":                d.Site.Internal,
			"site_id":             d.Site.ID,
			"application_version": d.Info.ApplicationVersion,
			"console_host":        d.Cfg.Host,
		},
		MaintenanceDisabled: !d.Cfg.MQTTMaintenance,
		SetLogLevel:         d.SetLogLevel,
		Supervised:          d.Supervised,
		Shutdown:            d.Shutdown,
		RestartLatch:        d.RestartLatch,
		StatsInterval:       hapub.StatsInterval(d.Cfg.MQTTStatsInterval),
		Commands:            commands,
		Logger:              log,
	})
	return c
}

// reportMaintenance is `<name>/maintenance/set/report`: the site's device
// profile, cut in the background under Run's context, one at a time.
func (c *Coordinator) reportMaintenance(context.Context, hapub.SetValue) {
	if ctx, ok := c.runCtx.Load().(context.Context); ok {
		//nolint:contextcheck // Run's context on purpose: the handler's ends when it returns, the report runs on.
		c.deviceReports.Request(ctx, c.siteDevice)
	}
}

// ha is the current discovery runtime. See [Coordinator.newRuntime] for
// why it may not be stored across a broker call.
func (c *Coordinator) ha() *hapub.Runtime { return c.haRuntime.Load() }

// Will is the Last Will the MQTT client must be configured with for
// this daemon's availability policy to mean anything.
//
// Returned as the runtime's own value rather than composed here: the
// will topic, the birth, the death and the `availability` list of every
// discovery config are then one string by construction. A will on a
// topic no entity references would leave every entity available after a
// crash, showing the last value it ever saw.
func (c *Coordinator) Will() (hapub.Will, error) { return c.ha().Will() }

// SetDirectPublisher names the publisher the bridge availability marker
// goes out through, around whatever decoration the ordinary one
// carries. Call before Run; see [planePublisher.Publish] for why.
func (c *Coordinator) SetDirectPublisher(p Publisher) { c.direct = p }

// Close releases the current runtime's replay worker.
func (c *Coordinator) Close() {
	if rt := c.ha(); rt != nil {
		rt.Close()
	}
}

// SetPublisher swaps in the outbound publisher after construction.
//
// This exists because of a genuine ordering knot: the MQTT client needs
// the will topic, the will topic comes from the coordinator's topic
// builder, and the publisher we actually want is the circuit breaker
// wrapping that client. Constructing the coordinator first and handing
// it the breaker afterwards is the smallest way out. Call before Run.
func (c *Coordinator) SetPublisher(p Publisher) {
	c.pub.out = p
}

// SetSubscriber wires the inbound MQTT client. Like [SetPublisher] this
// happens after construction because the MQTT client needs the will
// topic the coordinator owns. Call before Run.
func (c *Coordinator) SetSubscriber(s Subscriber) { c.sub = s }

// AvailabilityTopic is the retained `<name>/connected` topic carrying
// 0, 1 or 2. main wires it as the MQTT will, whose payload is 0.
func (c *Coordinator) AvailabilityTopic() string { return c.topics.connected() }

// OnConnect is registered as the MQTT lifecycle's connect hook.
//
// It announces `<name>/connected` and `<name>/info` and replays every
// status item (mqtt-smarthome 2.0 §3.1, §3.2 and §6): a reconnect may
// have landed on a broker that lost its retained store, or on a
// different broker entirely, and a value that has not changed since
// would otherwise never reach it. What the broker does not take here is
// made up for: the level by the next device poll, the rest by
// [Coordinator.keepConfigs].
func (c *Coordinator) OnConnect(ctx context.Context) {
	c.linkDown.Store(false)
	c.resetPlanes()
	if c.store != nil {
		c.store.SetMQTTConnected(true)
	}
	if err := c.announceConnected(ctx); err != nil {
		c.log.Warn("coordinator.availability_publish_failed", slog.String("err", err.Error()))
	}
	if err := c.instance.AnnounceInfo(ctx); err != nil {
		c.log.Warn("coordinator.info_publish_failed", slog.String("err", err.Error()))
		c.infoOwed.Store(true)
	}
	if n, err := c.pub.republish(ctx); err != nil {
		c.log.Warn("coordinator.status_republish_failed",
			slog.Int("sent", n), slog.String("err", err.Error()))
	}
	c.rediscoverOnReconnect()
	c.nudge(c.owing)
	c.connects.strike()
}

// AnnounceWaiting is OnConnect for a coordinator that does not know its
// console yet: the broker is there, `<name>/connected` is 1, and nothing else
// can be said. After an error it may be called again.
func (c *Coordinator) AnnounceWaiting(ctx context.Context) error {
	c.linkDown.Store(false)
	c.resetPlanes()
	if c.store != nil {
		c.store.SetMQTTConnected(true)
	}
	err := c.announceConnected(ctx)
	if err != nil {
		c.log.Warn("coordinator.availability_publish_failed", slog.String("err", err.Error()))
	}
	return err
}

// announceConnected publishes the current `<name>/connected` level on a
// fresh connection.
//
// The runtime was just rebuilt and starts at 1, so a level of 2 is
// handed to it through [hapub.Runtime.SetConnected], which publishes it
// as the transition it is for that runtime; 1 is
// [hapub.Runtime.AnnounceOnline]'s to publish.
func (c *Coordinator) announceConnected(ctx context.Context) error {
	rt := c.ha()
	if int(c.upstream.Load()) == discovery.ConnectedOperational {
		_, err := rt.SetConnected(ctx, discovery.ConnectedOperational)
		return err
	}
	return rt.AnnounceOnline(ctx)
}

// setUpstream moves `<name>/connected` between 1 (broker reachable,
// console not) and 2 (operational) — spec §3.1, for a bridge of many
// devices: 2 while the bridge's own upstream answers, the reachability
// of a single device being that device's `online` item.
//
// The upstream is the console's device list, the one read this daemon
// cannot do without and makes every minute; [Coordinator.refreshDevices]
// reports each outcome. The runtime sends a repeat of the current level
// only when the broker did not take it before.
func (c *Coordinator) setUpstream(ctx context.Context, up bool) {
	level := discovery.ConnectedBroker
	if up {
		level = discovery.ConnectedOperational
	}
	if int(c.upstream.Swap(int32(level))) != level {
		if !up {
			c.log.Warn("coordinator.console_unreachable",
				slog.String("effect", "connected 1: entities unavailable until the console answers again"))
		} else {
			c.log.Info("coordinator.console_reachable")
		}
	}
	if _, err := c.ha().SetConnected(ctx, level); err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.availability_publish_failed", slog.String("err", err.Error()))
	}
}

// resetPlanes puts every per-connection memo back to what a fresh
// process would have.
//
// The discovery configs' dedup gate opens ([publisher.clear]) and the
// discovery runtime is rebuilt rather than reset, for the reason written
// on [Coordinator.newRuntime]. The state plane keeps its memory, which
// [publisher.republish] replays.
// What is deliberately *not* touched is the claim list the sweep reads:
// it is a statement about this process, not about this connection, and
// clearing it would turn a reconnect into "this daemon published
// nothing" — which is the one input that would make the sweep dangerous.
func (c *Coordinator) resetPlanes() {
	c.pub.clear()
	if c.newRuntime == nil {
		return
	}
	fresh := c.newRuntime()
	if fresh == nil {
		c.log.Error("coordinator.ha_runtime_reset_failed",
			slog.String("hint", "the runtime factory returned nil; "+
				"the discovery plane keeps the previous connection's memo"))
		return
	}
	if old := c.haRuntime.Swap(fresh); old != nil {
		old.Close()
	}
}

// rediscoverOnReconnect re-opens the one-shot discovery latches and
// pulls the static loop forward.
//
// Opening the dedup gate is only half of a reconnect, and the half that
// does nothing on its own. A broker that came back without its retained
// store — a restart without persistence, a failover to a fresh node —
// holds no discovery configs. [Coordinator.keepConfigs] sends the ones this
// process knows; the latches and the static loop bring those that changed
// or came up meanwhile.
func (c *Coordinator) rediscoverOnReconnect() {
	c.healthDiscovered.Store(false)
	c.mu.Lock()
	c.resetClientsDiscoveredLocked()
	c.mu.Unlock()
	c.nudge(c.nudgeStatic)
}

// resetClientsDiscoveredLocked makes every client be announced again with
// its next poll. The caller holds mu.
func (c *Coordinator) resetClientsDiscoveredLocked() {
	clear(c.clientsDiscovered)
	c.clientsEpoch++
}

// AnnounceOffline publishes the retained `<name>/connected` 0 during a
// graceful shutdown. A clean MQTT DISCONNECT suppresses the broker-side
// will, so without this the topic would keep saying 2 after an orderly
// stop.
func (c *Coordinator) AnnounceOffline(ctx context.Context) {
	if err := c.ha().AnnounceOffline(ctx); err != nil {
		c.log.Warn("coordinator.availability_publish_failed", slog.String("err", err.Error()))
	}
}

// Run starts the poll loops and blocks until ctx is cancelled.
//
// The loops are deliberately independent: a console that stops
// answering the statistics endpoint must not stop device state from
// being published, and none of them ends the daemon, not even when the
// console refuses the API key — see [Coordinator.loopWithNudge]. Only
// the very first read is different: a refusal there is a setting that is
// wrong from the start, and Run returns it.
func (c *Coordinator) Run(ctx context.Context) error {
	c.primeStore()
	c.syncCapabilities()

	// Prime the caches before the fast loops start, so the first device
	// publish already carries ports, radios and uplinks rather than
	// briefly announcing a flat topology.
	if err := c.refreshStatic(ctx); err != nil {
		if refused(err) {
			return err
		}
		c.log.Warn("coordinator.initial_static_failed", slog.String("err", err.Error()))
	}

	// Subscribing before the loops start means a Home Assistant that
	// restarts during the first poll is still caught. The maintenance
	// commands ride the same router as the controls, so it is subscribed
	// whether or not CONTROLS.ENABLE is on.
	birth := c.watchHomeAssistant(ctx, c.sub)
	if birth != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.hass_status_subscribe_failed",
			slog.String("err", birth.Error()), slog.String("note", "tried again"))
	}
	commands := c.subscribeCommands(ctx)
	if commands != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.command_subscribe_failed",
			slog.String("err", commands.Error()), slog.String("note", "tried again"))
	}
	defer c.finishReports()
	defer c.stopCommands() //nolint:contextcheck // ctx has ended by then

	g, gctx := errgroup.WithContext(ctx)
	c.runCtx.Store(gctx)

	g.Go(func() error { return c.rediscoverLoop(gctx) })
	g.Go(func() error { return c.reconcileOrphans(gctx) })
	g.Go(func() error { return c.migrateOldLayout(gctx) })
	g.Go(func() error { return c.keepConfigs(gctx) })
	g.Go(func() error { return c.takeOver(gctx) })
	if birth != nil || commands != nil {
		g.Go(func() error {
			return c.until(gctx, repairMax, func() bool {
				if birth != nil {
					birth = c.watchHomeAssistant(gctx, c.sub)
				}
				if commands != nil {
					// On Run's own context, which is the router's life.
					commands = c.subscribeCommands(ctx)
				}
				return birth == nil && commands == nil
			})
		})
	}
	if c.cfg.Controls.Enable {
		g.Go(func() error { return c.commandLoop(gctx) })
	}
	g.Go(func() error {
		// Never fatal: ErrStatsOff when the stats are switched off, the
		// context's error on shutdown.
		_ = c.instance.RunStats(gctx)
		return nil
	})
	if c.heads != nil && c.instance.Maintenance() {
		g.Go(func() error {
			_ = c.heads.Run(gctx, func(pctx context.Context, body []byte) error {
				return c.instance.PublishMaintenance(pctx, body, "report")
			})
			return nil
		})
	}
	g.Go(func() error {
		return c.loopWithNudge(gctx, "devices", c.cfg.RefreshDevicesDuration(),
			c.nudgeDevices, c.refreshDevices)
	})
	g.Go(func() error {
		return c.loop(gctx, "device_stats", c.cfg.RefreshDeviceStatsDuration(), c.refreshDeviceStats)
	})
	g.Go(func() error {
		return c.loopWithNudge(gctx, "static", c.cfg.RefreshStaticDuration(),
			c.nudgeStatic, c.refreshStatic)
	})
	if c.cfg.Clients.Enable {
		g.Go(func() error {
			return c.loopWithNudge(gctx, "clients", c.cfg.RefreshClientsDuration(),
				c.nudgeClients, c.refreshClients)
		})
	}
	if c.cfg.ClassicEnable {
		g.Go(func() error {
			return c.loop(gctx, "health", c.cfg.RefreshHealthDuration(), c.refreshHealth)
		})
	}

	err := g.Wait()
	// A finished context is an orderly stop however it finished —
	// cancellation from a signal, or a deadline a caller set. Reporting
	// either as a failure would make systemd record a clean stop as a
	// unit failure.
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return nil
	}
	return err
}

// primeStore fills in the metadata the UI shows before the first poll
// completes, so an operator opening the page during startup sees the
// site and capabilities rather than an empty shell.
func (c *Coordinator) primeStore() {
	if c.store == nil {
		return
	}
	c.store.SetSite(c.site, c.info)
}

// syncCapabilities compares the classic layer's capabilities with what
// the coordinator last saw and acts on a difference. The facade switches
// them off and on by itself, while the entities that need one are
// announced once: a capability that comes up only after the start would
// otherwise get its entities with the next restart.
//
// A capability that went away takes no entity with it. It is expected
// back, and an entity that comes and goes with it would lose its place in
// automations.
func (c *Coordinator) syncCapabilities() {
	c.mu.Lock()
	defer c.mu.Unlock()

	gained := make(map[unifi.Capability]bool)
	for _, capability := range []unifi.Capability{
		unifi.CapHealth, unifi.CapClientDetails, unifi.CapPortPower,
		unifi.CapClientBlock, unifi.CapDeviceLocate, unifi.CapWLANToggle,
	} {
		live := c.caps.Has(capability)
		before, known := c.liveCaps[capability]
		c.liveCaps[capability] = live
		gained[capability] = known && live && !before
		if c.store != nil && (!known || live != before) {
			c.store.SetCapability(string(capability), live)
		}
	}

	if gained[unifi.CapClientDetails] || gained[unifi.CapClientBlock] {
		c.resetClientsDiscoveredLocked()
	}
	if gained[unifi.CapDeviceLocate] || gained[unifi.CapWLANToggle] {
		c.nudge(c.nudgeStatic)
	}
}

// loop runs fn immediately and then on every tick, see
// [Coordinator.loopWithNudge].
func (c *Coordinator) loop(ctx context.Context, name string, every time.Duration, fn func(context.Context) error) error {
	return c.loopWithNudge(ctx, name, every, nil, fn)
}

// loopWithNudge is loop plus an out-of-band trigger.
//
// The nudge is what makes a command's effect visible immediately
// instead of up to a poll interval later: after restarting a device or
// blocking a client, waiting 60 seconds for the state to catch up makes
// the Home Assistant entity look broken (CONCEPT.md §9).
//
// An error is logged and the loop continues — a console rebooting after
// a firmware update must not take the daemon with it. A refused key or
// permission continues too, because ending would end every other loop
// and the web UI that explains the refusal with it, but it is asked again
// less and less often: see [refusalTicks]. Any other failure is tried again
// sooner than a long interval has it, see [retryPause]. A nudge does not wait
// for either; somebody just did something.
func (c *Coordinator) loopWithNudge(
	ctx context.Context,
	name string,
	every time.Duration,
	nudge <-chan struct{},
	fn func(context.Context) error,
) error {
	refusals, failures := 0, 0
	wait := every
	run := func() error {
		wait = every
		done := c.pollAttempt(name)
		err := fn(ctx)
		c.syncCapabilities()
		if done != nil && ctx.Err() == nil {
			done(err, diagreport.Attr{Key: "loop", Value: name}, diagreport.Attr{Key: "interval", Value: every.String()})
		}
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if !refused(err) {
			refusals = 0
		}
		if err == nil {
			failures = 0
			if c.store != nil {
				c.store.PollSucceeded(name, time.Now())
			}
			return nil
		}
		if refused(err) {
			refusals++
			ticks := refusalTicks(refusals, every)
			wait = time.Duration(ticks) * every
			c.log.Error("coordinator.loop_refused",
				slog.String("loop", name), slog.String("err", err.Error()),
				slog.Duration("retry_in", wait))
		} else {
			failures++
			wait = retryPause(failures, every)
			c.log.Warn("coordinator.loop_error",
				slog.String("loop", name), slog.String("err", err.Error()))
		}
		if c.store != nil {
			c.store.PollFailed(name, err, time.Now())
		}
		c.publishError(ctx, name, err)
		return nil
	}

	if err := run(); err != nil {
		return err
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		case <-nudge:
			// A command just changed something; re-read it now rather
			// than at the next tick.
		}
		if err := run(); err != nil {
			return err
		}
		timer.Reset(wait)
	}
}

// firstRetry is the pause after the first failed run of a loop.
const firstRetry = time.Minute

// retryPause is how long a loop waits after the given number of failures in
// a row: a minute, two, four, up to its interval. A shorter interval stays.
func retryPause(failures int, every time.Duration) time.Duration {
	pause := firstRetry
	for range failures - 1 {
		if pause >= every {
			break
		}
		pause *= 2
	}
	return min(pause, every)
}

// refused reports whether the console rejected the credentials, or the
// account behind them lacks a permission. Somebody has to change that on
// the console, so asking again right away is pointless.
func refused(err error) bool {
	return errors.Is(err, unifi.ErrUnauthorized) || errors.Is(err, unifi.ErrForbidden)
}

// maxRefusalPause bounds the pause between two tries of a loop the
// console refuses. A loop with a longer interval keeps its interval.
const maxRefusalPause = 15 * time.Minute

// refusalTicks is how many of its intervals a loop waits after the given
// number of refusals in a row: one, two, four, up to [maxRefusalPause].
func refusalTicks(refusals int, every time.Duration) int {
	most := max(1, int(maxRefusalPause/every))
	ticks := 1
	for range refusals - 1 {
		if ticks *= 2; ticks >= most {
			return most
		}
	}
	return min(ticks, most)
}

// nudge pulls a loop's next run forward. One pending run is enough.
func (c *Coordinator) nudge(loop chan<- struct{}) {
	select {
	case loop <- struct{}{}:
	default:
	}
}

// refreshStatic reloads the slowly-changing data: device details, the
// network catalogue and the WLAN catalogue.
func (c *Coordinator) refreshStatic(ctx context.Context) error {
	devices, err := c.src.DevicesWithDetails(ctx, c.site.ID)
	if err != nil {
		return fmt.Errorf("device details: %w", err)
	}
	networks, err := c.src.Networks(ctx, c.site.ID)
	if err != nil {
		return fmt.Errorf("networks: %w", err)
	}
	wlans, err := c.src.WLANs(ctx, c.site.ID)
	if err != nil {
		return fmt.Errorf("wlans: %w", err)
	}

	c.mu.Lock()
	incomplete := keepSubnets(networks, c.networks)
	details := make(map[model.MAC]model.Device, len(devices))
	for i := range devices {
		d := &devices[i]
		if d.MAC.IsZero() {
			continue
		}
		// Unknown is not gone: without this one failed request would take
		// the entities of every port and radio away.
		if last, ok := c.details[d.MAC]; ok && d.DetailsMissing {
			d.Ports, d.Radios = last.Ports, last.Radios
			d.UplinkID, d.UplinkMAC = last.UplinkID, last.UplinkMAC
		}
		details[d.MAC] = *d
	}
	// Whether a device is gone is decided in one place, by the device
	// polls; until then its details stay, as its entities do.
	for mac := range c.seen {
		if _, listed := details[mac]; listed {
			continue
		}
		if last, ok := c.details[mac]; ok {
			details[mac] = last
		}
	}
	byID := make(map[string]model.MAC, len(details))
	for mac := range details {
		if id := details[mac].ID; id != "" {
			byID[id] = mac
		}
	}
	c.details = details
	c.networks = networks
	c.deviceIDToMAC = byID
	for i := range wlans {
		c.wlanIDs[wlans[i].ID] = true
		c.wlanByID[wlans[i].ID] = wlans[i]
	}
	goneWLANs := c.goneWLANsLocked(wlans)
	c.mu.Unlock()
	c.removeWLANs(ctx, goneWLANs)

	// Discovery is announced from here rather than the fast loop because
	// ports and radios decide how many entities a device has, and those
	// only arrive with the details.
	for i := range devices {
		if devices[i].MAC.IsZero() {
			continue
		}
		if err := c.publishDiscovery(ctx, &devices[i]); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.discovery_publish_failed",
				slog.String("device", devices[i].Name), slog.String("err", err.Error()))
		}
		// The locate LED reads back from the same response, and this is
		// the only loop that has it.
		if err := c.publishLocate(ctx, &devices[i]); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.locate_publish_failed",
				slog.String("device", devices[i].Name), slog.String("err", err.Error()))
		}
	}

	c.noteWLANs(wlans)
	if c.store != nil {
		c.store.SetWLANs(wlans)
	}
	if err := c.publishWLANs(ctx, wlans); err != nil {
		if !linkDown(err) {
			return err
		}
		// The next connection brings all of it, and another static poll.
		c.log.Debug("coordinator.wlan_publish_failed", slog.String("err", err.Error()))
	}
	// The WLAN catalogue is authoritative once this returns, so the
	// reconcile may sweep SSID switches from here on.
	c.readyStatic.Store(true)
	if incomplete != "" {
		// Its clients have no VLAN until it is read, so not in an hour.
		return fmt.Errorf("network %s: %w", incomplete, errNetworkDetails)
	}
	return nil
}

var errNetworkDetails = errors.New("its details could not be read")

// keepSubnets gives each network whose details could not be read the subnets
// it had before: unknown is not gone, and clients are told apart by them. It
// returns the name of one that never had any.
func keepSubnets(networks, before []model.Network) (incomplete string) {
	for i := range networks {
		n := &networks[i]
		if !n.DetailsMissing {
			continue
		}
		last := slices.IndexFunc(before, func(b model.Network) bool { return b.ID == n.ID && !b.DetailsMissing })
		if last < 0 {
			incomplete = n.Name
			continue
		}
		*n = before[last]
	}
	return incomplete
}

// goneWLANsLocked returns the SSIDs that are gone, by the rule for devices
// at [goneAfterPolls] with REFRESH_STATIC, and takes them out of the
// catalogue a command looks in. An empty list never counts. The caller holds
// mu.
func (c *Coordinator) goneWLANsLocked(listed []model.WLAN) []string {
	if len(listed) == 0 {
		return nil
	}
	now := time.Now()
	var gone []string
	for id := range c.wlanByID {
		if slices.ContainsFunc(listed, func(w model.WLAN) bool { return w.ID == id }) {
			delete(c.wlanMissing, id)
			continue
		}
		m := c.wlanMissing[id]
		if m.polls == 0 {
			m.since = now
		}
		m.polls++
		c.wlanMissing[id] = m
		if m.polls >= goneAfterPolls && now.Sub(m.since) >= goneAfterIntervals*c.cfg.RefreshStaticDuration() {
			gone = append(gone, id)
		}
	}
	for _, id := range gone {
		delete(c.wlanByID, id)
		delete(c.wlanMissing, id)
	}
	slices.Sort(gone)
	return gone
}

// removeWLANs takes the switch and the items of SSIDs that are gone.
func (c *Coordinator) removeWLANs(ctx context.Context, gone []string) {
	for _, id := range gone {
		c.log.Info("coordinator.wlan_gone", slog.String("id", id))
		c.mu.Lock()
		topic := c.wlanConfigs[id]
		delete(c.wlanConfigs, id)
		c.mu.Unlock()
		var err error
		if topic != "" {
			err = c.clearConfig(ctx, topic)
		}
		if err = errors.Join(err, c.pub.retract(ctx, c.topics.wlanPrefix(id))); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.wlan_clear_failed",
				slog.String("id", id), slog.String("err", err.Error()), slog.String("note", "made up for"))
		}
	}
}

// refreshDevices polls the device list and publishes the values it
// carries, merged with the cached details.
func (c *Coordinator) refreshDevices(ctx context.Context) error {
	devices, err := c.src.Devices(ctx, c.site.ID)
	if err != nil {
		// A shutdown cancelling the call says nothing about the console,
		// and the 0 written on the way out must not be preceded by a 1.
		if ctx.Err() == nil {
			c.setUpstream(ctx, false)
		}
		return err
	}
	c.setUpstream(ctx, true)

	c.mu.RLock()
	details := c.details
	c.mu.RUnlock()

	present := make(map[model.MAC]bool, len(devices))
	for i := range devices {
		d := &devices[i]
		if d.MAC.IsZero() {
			// Without a MAC there is no stable topic to publish under.
			c.log.Debug("coordinator.device_without_mac", slog.String("name", d.Name))
			continue
		}
		present[d.MAC] = true

		// The list has no uplink, ports or radios; the static loop's
		// snapshot does.
		if det, ok := details[d.MAC]; ok {
			if det.ID != d.ID && c.idAsked[d.MAC] != d.ID {
				// Adopted again: commands need the id it has now.
				c.idAsked[d.MAC] = d.ID
				c.nudge(c.nudgeStatic)
			}
			d.UplinkMAC = det.UplinkMAC
			d.UplinkID = det.UplinkID
			d.Ports = det.Ports
			d.Radios = det.Radios
			if d.AdoptedAt.IsZero() {
				d.AdoptedAt = det.AdoptedAt
			}
		}

		if err := c.publishDevice(ctx, d); err != nil {
			// One unpublishable device must not stop the rest.
			c.log.Log(ctx, c.publishLevel(), "coordinator.device_publish_failed",
				slog.String("device", d.Name), slog.String("err", err.Error()))
		}
	}

	c.sweepDevices(ctx, present)
	c.noteDevices(devices)
	if c.store != nil {
		c.store.SetDevices(devices)
	}
	// Only a cycle that saw devices counts as ready. A site really can
	// be empty, but a console answering with an empty list is far more
	// often a permission or filter problem — and treating that as "we
	// announce nothing" would let the reconcile clear every device
	// entity on the broker.
	if len(present) > 0 {
		c.readyDevices.Store(true)
	}
	return nil
}

// A device counts as gone when goneAfterPolls device polls in a row did not
// list it and goneAfterIntervals times REFRESH_DEVICES have passed since
// the first of them. The time is there because a command pulls a poll
// forward: three polls can come within seconds.
const (
	goneAfterPolls     = 3
	goneAfterIntervals = 2
)

// absence is how long the device list has been without a device.
type absence struct {
	polls int
	since time.Time
}

// sweepDevices takes the devices away that are gone: their entities, and
// the change-detection memory, so one that returns republishes its full
// state instead of being suppressed against a stale memory.
//
// One list without a device proves nothing; the rule is at
// [goneAfterPolls]. A list without any device never counts: it is far more
// often a permission problem than an empty site, and reading it as truth
// would delete every device entity with its history.
//
// The retained state topics are left in place, with `online` false;
// [Coordinator.forgetDiscovery] clears the config topics that created the
// entities. A device that went while the bridge was stopped gets the same
// `online` and keeps its entities: nobody knows whose their configs are.
func (c *Coordinator) sweepDevices(ctx context.Context, present map[model.MAC]bool) {
	c.mu.Lock()
	wasEmpty := c.listEmpty
	c.listEmpty = len(present) == 0
	if c.listEmpty {
		known := len(c.seen)
		c.mu.Unlock()
		if known > 0 && !wasEmpty {
			c.log.Warn("coordinator.device_list_empty",
				slog.Int("known", known),
				slog.String("effect", "the console lists no device; the known ones keep their entities"),
				slog.String("hint", "check the permissions of the API key's admin"))
		}
		return
	}

	now := time.Now()
	var gone []model.MAC
	for mac := range c.seen {
		if present[mac] {
			delete(c.missing, mac)
			continue
		}
		m := c.missing[mac]
		if m.polls == 0 {
			m.since = now
		}
		m.polls++
		c.missing[mac] = m
		if m.polls >= goneAfterPolls && now.Sub(m.since) >= goneAfterIntervals*c.cfg.RefreshDevicesDuration() {
			gone = append(gone, mac)
		}
	}
	for mac := range c.left {
		m := c.left[mac]
		if m.polls == 0 {
			m.since = now
		}
		m.polls++
		c.left[mac] = m
		if m.polls >= goneAfterPolls && now.Sub(m.since) >= goneAfterIntervals*c.cfg.RefreshDevicesDuration() {
			delete(c.left, mac)
			c.offlineDue[mac] = true
		}
	}
	for _, mac := range gone {
		delete(c.seen, mac)
		delete(c.missing, mac)
		c.offlineDue[mac] = true
	}
	unannounced := false
	for mac := range present {
		if _, detailed := c.details[mac]; !detailed && !c.seen[mac] {
			unannounced = true
		}
		c.seen[mac] = true
		delete(c.left, mac)
		delete(c.offlineDue, mac)
	}
	c.mu.Unlock()

	if unannounced {
		// A device that is new or back gets its entities from the static
		// loop, whose own turn may be an hour away.
		c.nudge(c.nudgeStatic)
	}

	for _, mac := range gone {
		dropped := c.pub.forget(c.topics.devicePrefix(mac))
		c.log.Info("coordinator.device_gone",
			slog.String("mac", mac.Colon()), slog.Int("topics", len(dropped)))
		// Removing the entities matters more than dropping the memory: a
		// device that was decommissioned would otherwise leave a set of
		// entities in Home Assistant that nothing updates any more.
		c.forgetDiscovery(ctx, mac)
		c.mu.Lock()
		delete(c.details, mac)
		c.mu.Unlock()
	}
	c.sayOffline(ctx)
}

// sayOffline publishes `online` false for the devices that are gone, until
// the broker has taken it.
func (c *Coordinator) sayOffline(ctx context.Context) {
	c.mu.RLock()
	due := slices.Sorted(maps.Keys(c.offlineDue))
	c.mu.RUnlock()
	for _, mac := range due {
		if err := c.pub.publish(ctx, c.topics.device(mac, keyOnline), false); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.device_publish_failed",
				slog.String("device", mac.Colon()), slog.String("err", err.Error()), slog.String("note", "sent again"))
			return
		}
		// One that returns publishes everything again.
		c.pub.forget(c.topics.devicePrefix(mac))
		c.mu.Lock()
		delete(c.offlineDue, mac)
		c.mu.Unlock()
	}
}

// refreshDeviceStats fetches per-device statistics with bounded
// concurrency, skipping devices that are not online.
func (c *Coordinator) refreshDeviceStats(ctx context.Context) error {
	devices, err := c.src.Devices(ctx, c.site.ID)
	if err != nil {
		return err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(statsConcurrency)

	for i := range devices {
		d := devices[i]
		// Statistics mean nothing for a device that is offline, and
		// publishing zeros would make Home Assistant draw a CPU drop to 0
		// rather than a gap.
		if d.MAC.IsZero() || !d.State.IsOnline() {
			continue
		}

		g.Go(func() error {
			stats, err := c.src.DeviceStats(gctx, c.site.ID, d.ID)
			if err != nil {
				if refused(err) {
					return err
				}
				c.log.Warn("coordinator.device_stats_failed",
					slog.String("device", d.Name), slog.String("err", err.Error()))
				return nil
			}
			c.noteStats(d.MAC, stats)
			if c.store != nil {
				c.store.SetDeviceStats(d.MAC, stats, time.Now())
			}
			if err := c.publishDeviceStats(gctx, d.MAC, &stats); err != nil {
				c.log.Log(gctx, c.publishLevel(), "coordinator.device_stats_publish_failed",
					slog.String("device", d.Name), slog.String("err", err.Error()))
			}
			return nil
		})
	}
	return g.Wait()
}

// statsConcurrency bounds the per-device statistics fan-out, matching
// the console client's own limit.
const statsConcurrency = 4

// publishError surfaces a loop failure as the status item
// `<name>/status/bridge/error`: a status object whose `val` is the loop
// and the error, not retained — a stale error message outliving the
// condition it described is worse than no message, and spec §3.2 says
// an event must not be retained. No change detection either: repeated
// identical errors should still be visible.
func (c *Coordinator) publishError(ctx context.Context, loop string, cause error) {
	value := struct {
		Loop string `json:"loop"`
		Err  string `json:"error"`
	}{Loop: loop, Err: cause.Error()}
	if err := c.pub.pulse(ctx, c.topics.bridgeError(), value); err != nil {
		c.log.Debug("coordinator.error_publish_failed", slog.String("err", err.Error()))
	}
}

// Networks returns the cached network catalogue, which the client
// filter resolves VLANs against.
func (c *Coordinator) Networks() []model.Network {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.networks
}
