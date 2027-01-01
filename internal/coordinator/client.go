// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/hass"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// Client presence.
//
// device_tracker knows two states, and the mapping is deliberately not
// "in the poll → home, absent → not_home": wireless clients drop out of
// the client list for a cycle while roaming between access points, and
// power-saving phones disappear regularly. Flipping on the first missed
// poll makes every presence automation flap, so a client stays home
// until it has been absent for AWAY_TIMEOUT (CONCEPT.md §6.4).

// Presence tokens. These are the strings device_tracker expects by
// default, carried as the `val` of the client's `state` item.
const (
	payloadHome    = "home"
	payloadNotHome = "not_home"
)

// clientState is what the coordinator remembers between polls.
type clientState struct {
	// lastSeen is when the client last appeared in a poll.
	lastSeen time.Time
	// home is the presence currently published, so a change can be
	// detected without re-deriving it.
	home bool
	// client is the last full record, kept so an absent client's
	// attributes stay published rather than vanishing.
	client model.Client
	// blocked is set while the client is blocked by a command of this
	// run. The lists read are those of connected clients: a blocked one
	// may drop out of them, and its last record then still says unblocked
	// (not verified against a console). It keeps the client known, which
	// unblocking it needs.
	blocked bool
	// adopted is set while only the broker knows the client: the run before
	// left it at home, and no poll of this one has listed it yet
	// ([Coordinator.adoptClients]).
	adopted bool
	// unwatched is the part of the time since lastSeen in which the console
	// did not answer. It is no absence.
	unwatched time.Duration
	// unsent is set from the moment the client is away until the broker has
	// taken that.
	unsent bool
	// retiring is set while the removal of the client is not through: the
	// broker did not take all of it. Every poll tries again until the
	// client is gone or listed again.
	retiring bool
}

// refreshClients polls the client list, applies the filters and
// publishes presence plus metadata.
func (c *Coordinator) refreshClients(ctx context.Context) error {
	if !c.cfg.Clients.Enable {
		return nil
	}

	clients, err := c.src.Clients(ctx, c.site.ID)
	if err != nil {
		c.clientsMissed = true
		return err
	}
	now := time.Now()
	c.watchAgain(now)
	c.keepDetails(clients)

	c.mu.RLock()
	networks := c.networks
	byID := c.deviceIDToMAC
	known := make(map[string]bool, len(c.clients))
	for key := range c.clients {
		known[key] = !c.clients[key].adopted
	}
	c.mu.RUnlock()

	// Resolve each client's uplink device the same way devices resolve
	// theirs: the API reports a UUID, everything here is keyed on MACs.
	for i := range clients {
		if id := clients[i].UplinkID; id != "" {
			clients[i].UplinkMAC = byID[id]
		}
	}

	filter := newClientFilter(&c.cfg.Clients, networks, c.log)
	kept := c.makeRoom(ctx, filter, filter.Apply(clients, known))
	c.noteClients(clients, len(kept))

	present := make(map[string]bool, len(kept))
	for i := range kept {
		present[kept[i].Key()] = true
	}

	for i := range kept {
		if err := c.trackPresent(ctx, &kept[i], now); err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.client_publish_failed",
				slog.String("client", kept[i].Name), slog.String("err", err.Error()))
		}
	}
	c.expireAbsent(ctx, present, now)
	c.showClients(present)
	// Unlike devices, an empty result is a legitimate steady state here:
	// filters exist precisely to narrow the list, sometimes to nothing.
	// The poll succeeded, so the announced set is complete either way.
	c.readyClients.Store(true)
	return nil
}

// watchAgain keeps the time in which the client list could not be read out
// of the grace time: a phone whose access point is still starting after an
// update of the console has not left the house.
func (c *Coordinator) watchAgain(now time.Time) {
	last := c.clientsPolled
	c.clientsPolled = now
	if !c.clientsMissed {
		return
	}
	c.clientsMissed = false
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.clients {
		st := c.clients[key]
		from := last
		if st.lastSeen.After(from) {
			from = st.lastSeen
		}
		st.unwatched += now.Sub(from)
		c.clients[key] = st
	}
}

// keepDetails gives known clients the SSID and the network last seen while
// the classic layer, which reports them, does not answer: without them a
// filter would show everybody it lets through as away.
func (c *Coordinator) keepDetails(clients []model.Client) {
	if !c.cfg.ClassicEnable || c.caps.Has(unifi.CapClientDetails) {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := range clients {
		cl := &clients[i]
		st, known := c.clients[cl.Key()]
		if !known {
			continue
		}
		if cl.SSID == "" {
			cl.SSID = st.client.SSID
		}
		if cl.Network == "" && cl.VLAN == 0 {
			cl.Network, cl.VLAN = st.client.Network, st.client.VLAN
		}
	}
}

// showClients gives the page who is away, with the time it was last seen,
// and takes those from it that the bridge no longer knows.
func (c *Coordinator) showClients(present map[string]bool) {
	if c.store == nil {
		return
	}
	c.mu.RLock()
	shown := make(map[string]bool, len(c.clients))
	for key := range c.clients {
		st := c.clients[key]
		if st.adopted {
			continue
		}
		shown[key] = true
		if !present[key] {
			c.store.SetClient(st.client, st.home, st.lastSeen)
		}
	}
	c.mu.RUnlock()
	c.store.DropClients(shown)
}

// makeRoom holds the number of known clients at
// [config.ClientsConfig.KnownLimit]. Clients are kept when they leave, and
// one that changes its address would otherwise leave topics and entities
// behind with every change. For a new client beyond the limit the one that
// is away the longest goes; without one the new client is left out.
//
// Clients named in INCLUDE_MACS are exempt on both sides: their number is
// the operator's choice.
func (c *Coordinator) makeRoom(ctx context.Context, filter *clientFilter, kept []model.Client) []model.Client {
	c.finishRetiring(ctx, kept)

	limit := c.cfg.Clients.KnownLimit()
	c.mu.RLock()
	total := 0
	for key := range c.clients {
		if !c.clients[key].adopted {
			total++
		}
	}
	isNew := make(map[string]bool)
	for i := range kept {
		if st, known := c.clients[kept[i].Key()]; !known || st.adopted {
			isNew[kept[i].Key()] = true
		}
	}
	c.mu.RUnlock()

	leftOut := 0
	kept = slices.DeleteFunc(kept, func(cl model.Client) bool {
		if !isNew[cl.Key()] {
			return false
		}
		if total >= limit && !filter.configured(&cl) {
			if !c.retireOldest(ctx, filter) {
				leftOut++
				return true
			}
			total--
		}
		total++
		return false
	})
	if leftOut > 0 {
		c.log.Warn("coordinator.clients_full",
			slog.Int("known", total),
			slog.Int("left_out", leftOut),
			slog.String("note", "raise CLIENTS.MAX, narrow the filters or name the clients in CLIENTS.INCLUDE_MACS"))
	}
	return kept
}

// finishRetiring completes the removals the broker did not take before. A
// client that is listed again is not removed, [Coordinator.trackPresent]
// announces it anew.
func (c *Coordinator) finishRetiring(ctx context.Context, listed []model.Client) {
	c.mu.RLock()
	var open []string
	for key := range c.clients {
		if st := c.clients[key]; st.retiring && !st.blocked {
			open = append(open, key)
		}
	}
	c.mu.RUnlock()
	slices.Sort(open)
	for _, key := range open {
		if slices.ContainsFunc(listed, func(cl model.Client) bool { return cl.Key() == key }) {
			continue
		}
		if !c.retire(ctx, key) {
			return
		}
	}
}

// retireOldest removes the client that is away the longest and reports
// whether it did. A client that is blocked stays, or nothing could unblock
// it.
func (c *Coordinator) retireOldest(ctx context.Context, filter *clientFilter) bool {
	oldest := ""
	c.mu.RLock()
	for key := range c.clients {
		st := c.clients[key]
		if st.home || st.adopted || st.blocked || st.client.Blocked || filter.configured(&st.client) {
			continue
		}
		if oldest == "" || st.lastSeen.Before(c.clients[oldest].lastSeen) ||
			st.lastSeen.Equal(c.clients[oldest].lastSeen) && key < oldest {
			oldest = key
		}
	}
	c.mu.RUnlock()
	return oldest != "" && c.retire(ctx, oldest)
}

// retire removes a known client with its entities and topics, and reports
// whether the broker took all of it. If not, the client stays known and
// marked as retiring.
func (c *Coordinator) retire(ctx context.Context, key string) bool {
	c.mu.Lock()
	st := c.clients[key]
	st.retiring = true
	c.clients[key] = st
	delete(c.clientsDiscovered, key)
	configs := c.announcedClients[key]
	c.mu.Unlock()

	// The entities first: their state must not disappear under them.
	err := c.pub.retractConfigs(ctx, configs)
	if err == nil {
		err = c.pub.retract(ctx, c.topics.clientPrefix(key))
	}
	if err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.client_retire_failed",
			slog.String("client", key), slog.String("err", err.Error()))
		return false
	}
	c.mu.Lock()
	delete(c.clients, key)
	delete(c.announcedClients, key)
	c.mu.Unlock()
	c.log.Info("coordinator.client_retired",
		slog.String("client", key),
		slog.String("reason", "away the longest of too many known clients"))
	return true
}

// noteBlocked records what a block command of this run did. A client that is
// not known has nothing to record: only unblocking reaches one.
func (c *Coordinator) noteBlocked(key string, blocked bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.clients[key]; ok {
		st.blocked = blocked
		c.clients[key] = st
	}
}

// trackPresent records a client as seen and publishes it.
func (c *Coordinator) trackPresent(ctx context.Context, cl *model.Client, now time.Time) error {
	key := cl.Key()

	c.mu.Lock()
	st := c.clients[key]
	st.lastSeen = now
	st.home = true
	st.retiring, st.adopted, st.unsent = false, false, false
	st.unwatched = 0
	st.client = *cl
	c.clients[key] = st
	if seg := sanitiseSegment(key); seg != key && c.clients[seg].adopted {
		delete(c.clients, seg) // taken over under the spelling of its topic
	}
	// Keyed on its own latch rather than on "have we seen this client
	// before", because the two answer different questions: presence
	// state survives a broker reconnect, an announcement to a broker
	// that lost its retained store does not. See
	// [Coordinator.rediscoverOnReconnect].
	announced := c.clientsDiscovered[key]
	c.mu.Unlock()

	if c.store != nil {
		c.store.SetClient(*cl, true, now)
	}
	if !announced {
		if err := c.publishClientDiscovery(ctx, cl); err != nil {
			return err
		}
	}
	return c.publishClient(ctx, cl, true)
}

// expireAbsent flips clients to not_home once they have been missing
// for longer than the grace period.
//
// Absent clients keep their entities: a device_tracker that disappears
// is worse than one reporting not_home, because an automation
// referencing it starts erroring instead of simply seeing "away".
func (c *Coordinator) expireAbsent(ctx context.Context, present map[string]bool, now time.Time) {
	timeout := c.cfg.Clients.AwayTimeoutDuration()

	c.mu.Lock()
	type expiry struct {
		key     string
		client  model.Client
		adopted bool
	}
	var expired []expiry
	for key := range c.clients {
		st := c.clients[key]
		if present[key] {
			continue
		}
		if st.home && now.Sub(st.lastSeen)-st.unwatched >= timeout {
			st.home, st.unsent = false, true
			c.clients[key] = st
			c.log.Debug("coordinator.client_away",
				slog.String("client", st.client.Name),
				slog.Duration("absent_for", timeout))
		}
		if st.unsent {
			expired = append(expired, expiry{key: key, client: st.client, adopted: st.adopted})
		}
	}
	c.mu.Unlock()

	for i := range expired {
		e := &expired[i]
		err := c.publishPresence(ctx, &e.client, false)
		if err == nil && !e.adopted {
			err = c.publishDetails(ctx, &e.client, false)
		}
		if err != nil {
			c.log.Log(ctx, c.publishLevel(), "coordinator.client_publish_failed",
				slog.String("client", e.client.Name), slog.String("err", err.Error()),
				slog.String("note", "sent again"))
			continue
		}
		c.mu.Lock()
		if e.adopted {
			// Said what only this run could say. Its attributes stay as they
			// were, and it is a new client when it comes back.
			delete(c.clients, e.key)
		} else {
			st := c.clients[e.key]
			st.unsent = false
			c.clients[e.key] = st
		}
		c.mu.Unlock()
	}
}

// publishClient writes one client's presence and metadata.
func (c *Coordinator) publishClient(ctx context.Context, cl *model.Client, home bool) error {
	if err := c.publishPresence(ctx, cl, home); err != nil {
		return err
	}
	return c.publishDetails(ctx, cl, home)
}

// publishPresence writes what depends on the client being there.
func (c *Coordinator) publishPresence(ctx context.Context, cl *model.Client, home bool) error {
	key := cl.Key()

	state := payloadNotHome
	if home {
		state = payloadHome
	}
	if err := c.pub.publish(ctx, c.topics.client(key, keyState), state); err != nil {
		return err
	}
	// The client's reachability as a boolean item, read by its sensors
	// as their second availability entry. It is the presence above as a
	// boolean, so it exists from the client's first publish on and an
	// entity reading it cannot be left waiting for a topic that never
	// comes.
	if err := c.pub.publish(ctx, c.topics.client(key, keyOnline), home); err != nil {
		return err
	}

	// An absent client's IP is stale by definition; publishing the last
	// known one would suggest it is still reachable there.
	var ip any
	if home && cl.IP.IsValid() {
		ip = cl.IP.String()
	}
	if err := c.pub.publish(ctx, c.topics.client(key, keyClientIP), ip); err != nil {
		return err
	}

	// Asked for rather than available: a signal nobody measures any more
	// is cleared.
	if c.cfg.Clients.SignalSensor && c.cfg.ClassicEnable && cl.Type == model.ClientWireless {
		var signal any
		if home && cl.SignalDBm != 0 {
			signal = cl.SignalDBm
		}
		return c.pub.publish(ctx, c.topics.client(key, keyClientSignal), signal)
	}
	return nil
}

// publishDetails writes what the console says about the client itself.
func (c *Coordinator) publishDetails(ctx context.Context, cl *model.Client, home bool) error {
	key := cl.Key()
	// The flag comes with the classic client list. While that read fails
	// the last known state stays: `false` would be made up.
	if c.controlOptions().ClientBlock && c.caps.Has(unifi.CapClientDetails) {
		if err := c.pub.publish(ctx, c.topics.client(key, keyClientBlocked), cl.Blocked); err != nil {
			return err
		}
	}
	return c.pub.publish(ctx, c.topics.client(key, keyAttributes), clientAttributes(cl, home))
}

// clientAttrs is the JSON object bound as json_attributes_topic.
type clientAttrs struct {
	Name        string `json:"name"`
	MAC         string `json:"mac,omitempty"`
	Type        string `json:"type"`
	IP          string `json:"ip,omitempty"`
	Network     string `json:"network,omitempty"`
	VLAN        int    `json:"vlan,omitempty"`
	SSID        string `json:"ssid,omitempty"`
	UplinkMAC   string `json:"uplink_mac,omitempty"`
	Guest       bool   `json:"guest"`
	ConnectedAt string `json:"connected_at,omitempty"`
}

func clientAttributes(cl *model.Client, home bool) clientAttrs {
	a := clientAttrs{
		Name:    cl.Name,
		Type:    string(cl.Type),
		Network: cl.Network,
		VLAN:    cl.VLAN,
		SSID:    cl.SSID,
		Guest:   cl.IsGuest,
	}
	if !cl.MAC.IsZero() {
		a.MAC = cl.MAC.Colon()
	}
	if !cl.UplinkMAC.IsZero() {
		a.UplinkMAC = cl.UplinkMAC.Colon()
	}
	if home {
		if cl.IP.IsValid() {
			a.IP = cl.IP.String()
		}
		if !cl.ConnectedAt.IsZero() {
			a.ConnectedAt = cl.ConnectedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	return a
}

// publishClientDiscovery announces a newly seen client to Home
// Assistant.
func (c *Coordinator) publishClientDiscovery(ctx context.Context, cl *model.Client) error {
	if c.hass == nil {
		return nil
	}
	c.mu.RLock()
	epoch := c.clientsEpoch
	c.mu.RUnlock()
	entries, err := c.hass.Client(cl, hass.ClientOptions{Signal: c.clientSignalEnabled()})
	if err != nil {
		return err
	}
	controls, err := c.hass.ClientControls(cl, c.controlOptions())
	if err != nil {
		return err
	}
	entries = append(entries, controls...)
	failed := c.pub.announce(ctx, entries)

	c.mu.Lock()
	topics := make([]string, 0, len(entries))
	for _, e := range entries {
		topics = append(topics, e.ConfigTopic)
	}
	c.announcedClients[cl.Key()] = topics
	if failed == nil && epoch == c.clientsEpoch {
		c.clientsDiscovered[cl.Key()] = true
	}
	c.mu.Unlock()
	return failed
}

// clientSignalEnabled reports whether the signal sensor should be
// announced: the operator asked for it and the classic layer can
// actually supply the values.
func (c *Coordinator) clientSignalEnabled() bool {
	return c.cfg.Clients.SignalSensor && c.offered(unifi.CapClientDetails)
}

// ClientTopic returns the state topic for one client value. Part of the
// hass.Topics contract, so discovery points at the topics this package
// actually publishes to.
func (c *Coordinator) ClientTopic(key, valueKey string) string {
	return c.topics.client(key, valueKey)
}
