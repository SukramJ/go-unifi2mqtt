// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	hapub "sukramj.dev/go-hamqtt/publisher"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/diag"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// Inbound commands.
//
// Three rules shape this file, and each one exists because breaking it
// produces a specific, unpleasant failure:
//
//  1. The command handler never blocks. The router delivers on a worker
//     goroutine whose queue is bounded; a handler that waited on an HTTP
//     round-trip to the console would let that queue fill up, and the
//     router refuses further commands then. So the handler parses and
//     enqueues, and [Coordinator.commandLoop] talks to the console.
//
//  2. Retained messages are dropped, and so are empty ones. On every
//     (re)connect the broker re-delivers the last retained message per
//     filter. Without this check a stale `mosquitto_pub -r` from a test
//     months ago power-cycles a real port on every daemon start; an
//     empty payload is what clearing such a topic looks like.
//
//  3. No optimistic state updates. After a command the affected object
//     is re-polled and the published state comes from the console. A
//     failed command therefore snaps the Home Assistant entity back
//     instead of leaving it lying about what happened (CONCEPT.md §9).

// Command items, under `<name>/set/<site>/…` (mqtt-smarthome 2.0 §3.3).
//
// The switches share their item path with the status item they
// control — `blocked`, `enabled`, and `cmd/locate` beside its read-back
// `locate` — and the three `cmd/…` items are actions with no status of
// their own: any non-empty payload fires them.
const (
	cmdRestart     = "cmd/restart"
	cmdLocate      = "cmd/locate"
	cmdPowerCycle  = "cmd/power_cycle"
	cmdBlocked     = keyClientBlocked
	cmdAuthorize   = "cmd/authorize"
	cmdWLANEnabled = keyWLANEnabled
)

// commandQueueSize bounds the pending-command buffer.
//
// Small on purpose: these are human-initiated actions, and a backlog of
// hundreds would mean something is publishing in a loop. Dropping with
// a warning beats growing without limit.
const commandQueueSize = 32

// command is one queued action.
type command struct {
	kind    commandKind
	mac     model.MAC
	id      string
	portIdx int
	on      bool
	minutes int
	// topic and payload are the request as it arrived, for the warning
	// a failed command is logged with (spec §3.3).
	topic   string
	payload string
	// at is when the request arrived.
	at time.Time
}

// commandKeeps is how long a request waits for its turn. One that waited
// longer, behind a console that did not answer, is dropped: nobody expects
// the restart of a switch minutes after the button was pressed.
const commandKeeps = 2 * time.Minute

type commandKind int

const (
	cmdKindRestart commandKind = iota
	cmdKindLocate
	cmdKindPowerCycle
	cmdKindBlock
	cmdKindAuthorize
	cmdKindWLAN
)

func (k commandKind) String() string {
	switch k {
	case cmdKindRestart:
		return "restart"
	case cmdKindLocate:
		return "locate"
	case cmdKindPowerCycle:
		return "power_cycle"
	case cmdKindBlock:
		return "block"
	case cmdKindAuthorize:
		return "authorize"
	case cmdKindWLAN:
		return "wlan_enabled"
	default:
		return "unknown"
	}
}

// ErrNoSubscriber is returned by the planes' transport when no inbound
// MQTT client has been wired in.
//
// Reported rather than ignored: the sweep's snapshot window and the
// command router both need a subscription, and a silent no-op there is
// a daemon that accepts no commands and clears no orphans while looking
// perfectly healthy.
var ErrNoSubscriber = errors.New("coordinator: no MQTT subscriber configured")

// commandFilters is the inbound topic tree, as topic filters.
//
// One wildcard subscription per shape rather than one per object: a
// site with 120 clients would otherwise need 120 subscriptions, and
// each new client would need another at runtime.
//
// The six are pairwise disjoint, and that is a property this daemon
// depends on rather than a coincidence. A broker sends one PUBLISH copy
// per matching subscription (MQTT 3.1.1 §4.7.3 / 5.0 §3.3.4 permit it
// and both Mosquitto and EMQX do it), and a client that decides
// delivery by re-matching each arriving copy against its whole filter
// list then runs every matching handler for every copy — so two
// overlapping filters power-cycle a port twice per press, with nothing
// in any log. Disjointness is not asserted in prose here: every filter
// is registered on a [hapub.CommandRouter], whose Handle refuses an
// ambiguous pair outright, and TestSubscriptionFiltersCannotOverlap
// drives that refusal against a deliberately overlapping seventh so the
// pass cannot be vacuous.
//
// Disjointness is a property of these six and the maintenance filter
// `<name>/maintenance/set/#`, which lives under another function and
// cannot meet them. This daemon holds two other subscriptions — Home
// Assistant's status topic and the sweep's transient window on
// `<prefix>/+/+/config` and `<prefix>/+/+/+/config` — which do not
// overlap each other either; see watchHomeAssistant.
//
// It is also used as [hapub.StateConfig.CommandFilters], which refuses
// a state publish that would land inside this process's own
// subscription. Every filter is under `<name>/set/` and every status
// item under `<name>/status/`, so the guard is inert by construction,
// and the inertness is asserted, not assumed — see
// TestNothingThisDaemonPublishesIsAlsoSubscribed.
func (c *Coordinator) commandFilters() []string { return commandFilters(c.topics) }

// commandFilters is [Coordinator.commandFilters] over a bare topic
// builder, so the state plane can be given the list at construction —
// before there is a Coordinator to ask.
//
// The wildcard levels are joined on by hand: [hatopic.SmartHome.Set]
// makes every segment topic-safe, `+` included, which is right for a
// topic and wrong for a filter.
func commandFilters(b topicBuilder) []string {
	device, client, wlan := b.set(b.site, "device"), b.set(b.site, "client"), b.set(b.site, "wlan")
	return []string{
		device + "/+/" + cmdRestart,
		device + "/+/" + cmdLocate,
		device + "/+/port/+/" + cmdPowerCycle,
		client + "/+/" + cmdBlocked,
		client + "/+/" + cmdAuthorize,
		wlan + "/+/" + cmdWLANEnabled,
	}
}

// subscribeCommands wires the inbound topics through the shared router.
//
// The router owns the per-filter Subscribe loop, the retained drop
// ([hapub.CommandConfig.DeliverRetained]), the overlap refusal and MQTT
// 5.0 No Local; [hapub.CommandRouter.HandleSet] adds spec §5.3 on top:
// `{"val": …}` is unwrapped, other JSON arrives as parameters, an empty
// payload never reaches the handler and malformed JSON is logged at
// warn with its topic and payload.
//
// It is built whenever an inbound client exists, because the
// maintenance commands ride it too ([hapub.Instance.Register]); the six
// command routes are registered only with CONTROLS.ENABLE on.
//
// After an error it may be called again. The router stays the same then, so
// its routes are registered once; Start subscribes all of them again.
func (c *Coordinator) subscribeCommands(ctx context.Context) error {
	if c.sub == nil {
		return nil
	}
	if c.router == nil || c.routed {
		router, err := c.buildRouter(ctx)
		if err != nil {
			return err
		}
		c.router, c.routed = router, false
	}
	if len(c.router.Filters()) > 0 {
		if err := c.router.Start(ctx); err != nil {
			return err
		}
		c.log.Info("coordinator.commands_subscribed",
			slog.Int("filters", len(c.router.Filters())),
			slog.Bool("attributed", c.router.Attributed()))
	}
	c.routed = true
	return nil
}

// buildRouter registers every inbound route, without subscribing one.
func (c *Coordinator) buildRouter(ctx context.Context) (*hapub.CommandRouter, error) {
	router := newCommandRouter(ctx, c.planeTransport(), c.log)
	if c.cfg.Controls.Enable {
		for _, f := range c.commandFilters() {
			if err := router.HandleSet(f, c.onRoutedCommand); err != nil {
				return nil, err
			}
		}
	}
	if err := c.instance.Register(router); err != nil {
		return nil, err
	}
	// Checked here rather than trusted: the state plane refuses a
	// colliding publish one message at a time, while this refuses the
	// boot. Under mqtt-smarthome no status item can fall inside a `set`
	// filter at all; this is the cheap second opinion over whatever
	// happens to be published at boot, and
	// TestNothingThisDaemonPublishesIsAlsoSubscribed is the one that
	// runs over the whole rendered surface.
	if err := router.CheckDisjoint(c.knownStateTopics()...); err != nil {
		return nil, err
	}
	return router, nil
}

// commandDrain bounds the end of the command router: its handler only queues.
const commandDrain = time.Second

// stopCommands ends the inbound commands, before the daemon says that it is
// gone.
func (c *Coordinator) stopCommands() {
	if c.router == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandDrain)
	defer cancel()
	if err := c.router.Stop(ctx); err != nil {
		c.log.Debug("coordinator.command_stop", slog.String("err", err.Error()))
	}
	for {
		select {
		case cmd := <-c.commands:
			c.log.Warn("coordinator.command_dropped",
				slog.String("topic", cmd.topic),
				slog.String("payload", cmd.payload),
				slog.String("reason", "the bridge stops"))
		default:
			return
		}
	}
}

// knownStateTopics is every topic this daemon has published a state to,
// for the disjointness check. It is the published set rather than a
// re-derived catalogue on purpose: what matters is what actually went
// on the wire, and a second derivation could disagree with it.
func (c *Coordinator) knownStateTopics() []string {
	return append(c.pub.knownTopics(), c.AvailabilityTopic())
}

// onRoutedCommand is the router's handler. It parses and enqueues, and
// does nothing else — see rule 1 above. It runs on a router worker
// rather than the transport's read loop, which is what makes rule 1
// structural instead of a convention.
func (c *Coordinator) onRoutedCommand(_ context.Context, cmd hapub.Command, v hapub.SetValue) {
	c.onCommand(cmd.Topic, string(cmd.Payload), cmd.Retained, v)
}

// onCommand parses and enqueues one normalised request, and does
// nothing else — see rule 1 above.
func (c *Coordinator) onCommand(topic, payload string, retained bool, v hapub.SetValue) {
	if retained {
		// Rule 2: a retained command is a replay, not a request. The
		// router already drops it; this is the second line.
		c.log.Debug("coordinator.retained_command_dropped", slog.String("topic", topic))
		return
	}

	cmd, ok := c.parseCommand(topic, payload, v)
	if !ok {
		return
	}
	cmd.topic, cmd.payload, cmd.at = topic, payload, time.Now()

	select {
	case c.commands <- cmd:
	default:
		c.log.Warn(diag.EventCommandQueueFull,
			slog.String("subject", cmd.subject()),
			slog.String("topic", topic),
			slog.String("payload", payload),
			slog.String("note", "something is publishing commands in a loop"))
		c.reportRefusal(topic, payload, diag.EventCommandQueueFull, "queue full")
	}
}

// rejectCommand logs a request that cannot be carried out at warn, with
// its topic and payload, as spec §3.3 requires of a rejected `set`.
func (c *Coordinator) rejectCommand(topic, payload, reason string) {
	c.log.Warn(diag.EventCommandRejected,
		slog.String("topic", topic),
		slog.String("payload", payload),
		slog.String("reason", reason))
	c.reportRefusal(topic, payload, diag.EventCommandRejected, reason)
}

// parseCommand turns a topic and its normalised payload into a queued
// command.
func (c *Coordinator) parseCommand(topic, payload string, v hapub.SetValue) (command, bool) {
	// <name>/set/<site>/<kind>/<id>/<rest...>
	rest, ok := strings.CutPrefix(topic, c.topics.set(c.topics.site)+"/")
	if !ok {
		c.log.Debug("coordinator.unhandled_command", slog.String("topic", topic))
		return command{}, false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return command{}, false
	}
	objectKind, id, item := parts[0], parts[1], strings.Join(parts[2:], "/")

	switch objectKind {
	case "device":
		return c.parseDeviceCommand(topic, payload, id, item, v)
	case "client":
		return c.parseClientCommand(topic, payload, id, item, v)
	case "wlan":
		if item == cmdWLANEnabled && c.cfg.Controls.WLANEnable {
			on, ok := c.boolCommand(topic, payload, v)
			return command{kind: cmdKindWLAN, id: id, on: on}, ok
		}
	}
	c.log.Debug("coordinator.unhandled_command", slog.String("topic", topic))
	return command{}, false
}

// boolCommand reads a switch request with spec §5.3's boolean
// conversions — true/false, 1/0, on/off, yes/no, in any case — and
// rejects anything else rather than reading it as "off".
func (c *Coordinator) boolCommand(topic, payload string, v hapub.SetValue) (on, ok bool) {
	on, err := v.Bool()
	if err != nil {
		c.rejectCommand(topic, payload, err.Error())
		return false, false
	}
	return on, true
}

func (c *Coordinator) parseDeviceCommand(topic, payload, id, item string, v hapub.SetValue) (command, bool) {
	mac, err := model.ParseMAC(id)
	if err != nil || mac.IsZero() {
		c.rejectCommand(topic, payload, "not a device MAC")
		return command{}, false
	}

	switch {
	case item == cmdRestart && c.cfg.Controls.DeviceRestart:
		// An action: any non-empty payload fires it.
		return command{kind: cmdKindRestart, mac: mac}, true
	case item == cmdLocate && c.cfg.Controls.DeviceLocate:
		on, ok := c.boolCommand(topic, payload, v)
		return command{kind: cmdKindLocate, mac: mac, on: on}, ok
	case strings.HasPrefix(item, "port/") && strings.HasSuffix(item, "/"+cmdPowerCycle):
		if !c.cfg.Controls.PortPowerCycle {
			return command{}, false
		}
		idxStr := strings.TrimSuffix(strings.TrimPrefix(item, "port/"), "/"+cmdPowerCycle)
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			c.rejectCommand(topic, payload, "not a port number")
			return command{}, false
		}
		return command{kind: cmdKindPowerCycle, mac: mac, portIdx: idx}, true
	}
	return command{}, false
}

func (c *Coordinator) parseClientCommand(topic, payload, id, item string, v hapub.SetValue) (command, bool) {
	switch {
	case item == cmdBlocked && c.cfg.Controls.ClientBlock:
		mac, err := model.ParseMAC(id)
		if err != nil || mac.IsZero() {
			c.rejectCommand(topic, payload, "not a client MAC")
			return command{}, false
		}
		on, ok := c.boolCommand(topic, payload, v)
		return command{kind: cmdKindBlock, mac: mac, on: on}, ok

	case item == cmdAuthorize && c.cfg.Controls.GuestAuthorize:
		// Guests are keyed by whatever Key() returned, which is the MAC
		// for a wireless client and the UUID for VPN/Teleport.
		cmd := command{kind: cmdKindAuthorize, id: id}
		if mac, err := model.ParseMAC(id); err == nil && !mac.IsZero() {
			cmd.mac = mac
		}
		cmd.minutes = parseMinutes(v)
		return cmd, true
	}
	return command{}, false
}

// parseMinutes reads an optional guest time limit from an authorize
// request: `{"minutes": n}`, or a bare number. Anything else — `{}`,
// Home Assistant's PRESS — means "use the site default". The request
// itself is never empty: an empty payload is dropped before it gets
// here.
func parseMinutes(v hapub.SetValue) int {
	if v.Structured() {
		var body struct {
			Minutes int `json:"minutes"`
		}
		if err := json.Unmarshal(v.Params, &body); err == nil {
			return body.Minutes
		}
		return 0
	}
	if n, err := strconv.Atoi(v.Text); err == nil {
		return n
	}
	return 0
}

// commandLoop drains the queue, one command at a time.
//
// Serial on purpose: these are state-changing calls against a box that
// also routes traffic, and two concurrent restarts are never what
// anyone wanted.
func (c *Coordinator) commandLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case cmd := <-c.commands:
			if waited := time.Since(cmd.at); waited > commandKeeps {
				c.log.Warn(diag.EventCommandExpired,
					slog.String("subject", cmd.subject()),
					slog.String("topic", cmd.topic),
					slog.String("payload", cmd.payload),
					slog.Duration("waited", waited))
				c.reportRefusal(cmd.topic, cmd.payload, diag.EventCommandExpired, "waited too long for the console")
				continue
			}
			c.execute(ctx, cmd)
		}
	}
}

// maxCommandTime bounds [commandTimeout] whatever the settings say; it is
// the longest wait the transport takes from a Retry-After.
const maxCommandTime = 15 * time.Minute

// commandTimeout is how long one command may take before the next one gets
// its turn: every attempt HTTP_RETRIES allows with its full HTTP_TIMEOUT,
// and a minute more for each. The ordinary backoff (CONCEPT.md §8.4) fits:
// it starts at a second and doubles, so only the seventh wait reaches its
// cap of a minute, which up to a quarter of jitter can exceed.
// What it cuts short is a console that asks for a longer wait.
func commandTimeout(cfg *config.Config) time.Duration {
	attempts, each := cfg.HTTPRetries+1, cfg.HTTPTimeoutDuration()+time.Minute
	if each <= 0 || attempts > int(maxCommandTime/each) {
		return maxCommandTime
	}
	return time.Duration(attempts) * each
}

// execute performs one command and triggers the follow-up poll.
func (c *Coordinator) execute(ctx context.Context, cmd command) {
	// The subject is the target, so the command's report finds these
	// records in the log capture.
	log := c.log.With(
		slog.String("subject", cmd.subject()),
		slog.String("command", cmd.kind.String()),
		slog.String("target", cmd.targetLabel()),
	)

	runCtx, cancel := context.WithTimeout(ctx, commandTimeout(c.cfg))
	defer cancel()
	if err := c.dispatch(runCtx, cmd); err != nil {
		// Warn, with the request as it arrived (spec §3.3 and §11: a
		// failed `set` is logged with topic, payload and the reason).
		log.Warn("coordinator.command_failed",
			slog.String("topic", cmd.topic),
			slog.String("payload", cmd.payload),
			slog.String("err", err.Error()))
		c.reportCommand(cmd, err) //nolint:contextcheck // runs on under Run's context, as its doc says
		// No state is published here on purpose. The follow-up poll
		// below re-reads the console, so a Home Assistant switch that
		// optimistically flipped snaps back to the truth.
	} else {
		log.Info("coordinator.command_executed")
	}

	// Rule 3: the console decides what the state is now, not us.
	c.scheduleRefresh(cmd)
}

// dispatch sends the command to the console. Every command names an
// object this bridge publishes, which is looked up here: a topic can carry
// any id, and the filters are the operator's word on which clients the
// bridge has to do with. The one exception is unblocking a client named in
// INCLUDE_MACS, see [Coordinator.includesClient].
func (c *Coordinator) dispatch(ctx context.Context, cmd command) error {
	switch cmd.kind {
	case cmdKindRestart, cmdKindPowerCycle, cmdKindLocate:
		dev, ok := c.deviceFor(cmd.mac)
		if !ok {
			return errUnknownDevice
		}
		switch cmd.kind {
		case cmdKindRestart:
			return c.src.RestartDevice(ctx, c.site.ID, dev.ID)
		case cmdKindPowerCycle:
			if !hasPoEPort(&dev, cmd.portIdx) {
				return errUnknownPort
			}
			return c.src.PowerCyclePort(ctx, c.site.ID, dev.ID, cmd.portIdx)
		default:
			return c.src.SetLocate(ctx, c.site.ID, cmd.mac, cmd.on)
		}

	case cmdKindBlock:
		if !c.publishesClient(cmd.mac.String()) && (cmd.on || !c.includesClient(cmd.mac)) {
			return errUnknownClient
		}
		if err := c.src.SetClientBlocked(ctx, c.site.ID, cmd.mac, cmd.on); err != nil {
			return err
		}
		c.noteBlocked(cmd.mac.String(), cmd.on)
		return nil

	case cmdKindAuthorize:
		id, ok := c.clientIDFor(cmd)
		if !ok {
			return errUnknownClient
		}
		return c.src.AuthorizeGuest(ctx, c.site.ID, id, cmd.minutes)

	case cmdKindWLAN:
		id, ok := c.wlanIDFor(cmd.id)
		if !ok {
			return errUnknownWLAN
		}
		return c.src.SetWLANEnabled(ctx, c.site.ID, id, cmd.on)

	default:
		return errUnknownCommand
	}
}

// Command dispatch errors.
var (
	errUnknownDevice  = diag.TargetUnknown(errors.New("coordinator: no device with that MAC in the current poll"))
	errUnknownPort    = diag.TargetUnknown(errors.New("coordinator: the device has no PoE port with that number"))
	errUnknownClient  = diag.TargetUnknown(errors.New("coordinator: this run has published no client with that key"))
	errUnknownWLAN    = diag.TargetUnknown(errors.New("coordinator: no SSID, or more than one, with that id listed since the start"))
	errUnknownCommand = errors.New("coordinator: unknown command")
)

// deviceFor resolves a MAC to the device, whose API UUID actuator calls
// need. Topics are keyed by MAC because UUIDs change on re-adopt
// (CONCEPT.md §3.4), so this lookup is the price of that choice.
func (c *Coordinator) deviceFor(mac model.MAC) (model.Device, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.details[mac]
	return d, ok && d.ID != ""
}

// hasPoEPort reports whether the device has a PoE port with that number,
// the ports a power-cycle button is announced for.
func hasPoEPort(d *model.Device, idx int) bool {
	return slices.ContainsFunc(d.Ports, func(p model.Port) bool { return p.Idx == idx && p.PoE != nil })
}

// publishesClient reports whether this run has published the client, which
// then passed the filters at least once, or has taken it over as home from the
// run before. One that is away still counts, a
// blocked client is.
func (c *Coordinator) publishesClient(key string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.clients[key]
	return ok
}

// includesClient reports whether the operator named the client in
// INCLUDE_MACS and the bridge would publish it if the console listed it. A
// client that was blocked before this run may be missing from the list
// (not verified against a console), and could not be unblocked otherwise.
func (c *Coordinator) includesClient(mac model.MAC) bool {
	if !c.cfg.Clients.Enable {
		return false
	}
	cl := model.Client{MAC: mac}
	f := newClientFilter(&c.cfg.Clients, nil, c.log)
	keep, _ := f.keep(&cl) // EXCLUDE_MACS wins here too
	return keep && f.configured(&cl)
}

// wlanIDFor resolves the id level of an SSID's topic to the console's own
// id, which may have characters the topic replaces. Ids that share one
// topic name no SSID.
func (c *Coordinator) wlanIDFor(segment string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	found, n := "", 0
	for id := range c.wlanByID {
		if sanitiseSegment(id) == segment {
			found = id
			n++
		}
	}
	return found, n == 1
}

// clientIDFor resolves a client command to the API's client UUID.
func (c *Coordinator) clientIDFor(cmd command) (string, bool) {
	key := cmd.id
	if !cmd.mac.IsZero() {
		key = cmd.mac.String()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	st, ok := c.clients[key]
	if !ok || st.client.ID == "" {
		return "", false
	}
	return st.client.ID, true
}

// scheduleRefresh nudges the loop that owns the affected object, so the
// new state is published from the console rather than assumed.
func (c *Coordinator) scheduleRefresh(cmd command) {
	var ch chan struct{}
	switch cmd.kind {
	case cmdKindBlock, cmdKindAuthorize:
		ch = c.nudgeClients
	case cmdKindRestart, cmdKindPowerCycle:
		ch = c.nudgeDevices
	// The locate LED and the SSID enable flag are both published by the
	// static loop — the device list and the WLAN catalogue the fast
	// loop sees carry neither — so nudging the device loop for them
	// republishes an unchanged snapshot and the entity stays on the old
	// value until the next hourly poll.
	case cmdKindLocate, cmdKindWLAN:
		ch = c.nudgeStatic
	default:
		return
	}

	select {
	case ch <- struct{}{}:
	default: // a refresh is already pending; one is enough
	}
}

func (cmd command) targetLabel() string {
	if !cmd.mac.IsZero() {
		if cmd.kind == cmdKindPowerCycle {
			return cmd.mac.Colon() + " port " + strconv.Itoa(cmd.portIdx)
		}
		return cmd.mac.Colon()
	}
	return cmd.id
}
