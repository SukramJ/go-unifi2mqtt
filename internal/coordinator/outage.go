// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// What an outage of the broker, or a stop of the bridge, left open.
//
// A publish or a subscription that the broker did not take is made again,
// with a growing pause while the connection stands and at once with the next
// one. Status values need nothing of their own: the state plane remembers
// the value last offered, and [Coordinator.OnConnect] replays all of them.

const (
	// repairFirst and repairMax are the pauses between two tries of
	// something the broker did not take.
	repairFirst = 2 * time.Second
	repairMax   = 30 * time.Second
	// tidyMax is the longest pause between two looks for what earlier runs
	// left: nothing depends on them, and a broker's rules may forbid them.
	tidyMax = 15 * time.Minute
)

// beat wakes everybody who waits for the next broker connection.
type beat struct {
	mu sync.Mutex
	ch chan struct{}
}

// next is closed by the next [beat.strike].
func (b *beat) next() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *beat) strike() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}

// until runs fn until it reports that it is through: after a growing pause,
// and at once after a new connection to the broker.
func (c *Coordinator) until(ctx context.Context, most time.Duration, fn func() bool) error {
	for pause := repairFirst; ; pause = min(2*pause, most) {
		connected := c.connects.next()
		if fn() {
			return nil
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-connected:
			timer.Stop()
			pause = repairFirst
		case <-timer.C:
		}
	}
}

// OnDisconnect records that the broker is away. Main calls it when the
// connection is lost, and before Run when there is none yet.
func (c *Coordinator) OnDisconnect() {
	c.linkDown.Store(true)
	if c.store != nil {
		c.store.SetMQTTConnected(false)
	}
}

// publishLevel is the level of a failed publish: while the broker is known
// to be away that is not worth a warning for every topic.
func (c *Coordinator) publishLevel() slog.Level {
	if c.linkDown.Load() {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

// keepConfigs sends every discovery config, every removal and the
// `<name>/info` that the broker did not take.
func (c *Coordinator) keepConfigs(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.owing:
		}
		if err := c.until(ctx, repairMax, func() bool {
			if c.infoOwed.Swap(false) {
				if err := c.instance.AnnounceInfo(ctx); err != nil {
					c.infoOwed.Store(true)
					return false
				}
			}
			sent, err := c.pub.settleConfigs(ctx)
			if sent > 0 {
				c.log.Info("coordinator.discovery_announced", slog.Int("entities", sent))
			}
			if err != nil && ctx.Err() == nil {
				c.log.Log(ctx, c.publishLevel(), "coordinator.discovery_publish_failed",
					slog.String("err", err.Error()), slog.String("note", "sent again"))
			}
			return err == nil
		}); err != nil {
			return err
		}
	}
}

// readRetained collects what the broker holds under filters during one
// window, and unsubscribes. It judges nothing. A connection that was lost
// meanwhile is an error: what arrived may be a part.
func (c *Coordinator) readRetained(ctx context.Context, filters []string) (map[string][]byte, error) {
	var (
		mu     sync.Mutex
		found  = map[string][]byte{}
		closed atomic.Bool
	)
	collect := func(msg *mqtt.Message) {
		// Runs inline in the MQTT read loop: a check, a copy and a map
		// write, nothing that publishes. An empty payload is a topic already
		// cleared, and a live message is not something left behind.
		if closed.Load() || !msg.Retain || len(msg.Payload) == 0 {
			return
		}
		payload := append([]byte(nil), msg.Payload...)
		mu.Lock()
		found[msg.Topic] = payload
		mu.Unlock()
	}

	connects := c.connects.next()
	subscribed := make([]string, 0, len(filters))
	defer func() {
		// Its own context: the caller's may be cancelled, which is
		// exactly when leaving a wildcard subscription installed for the
		// process lifetime would do the most harm.
		u, ok := c.sub.(unsubscriber)
		if !ok {
			return
		}
		teardown, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownTime)
		defer cancel()
		for _, f := range subscribed {
			if err := u.Unsubscribe(teardown, f); err != nil {
				c.log.Log(ctx, c.publishLevel(), "coordinator.snapshot_unsubscribe_failed",
					slog.String("filter", f), slog.String("err", err.Error()))
			}
		}
	}()
	for _, f := range filters {
		if _, err := c.sub.Subscribe(ctx, f, mqtt.QoS0, collect); err != nil {
			return nil, err
		}
		subscribed = append(subscribed, f)
	}

	timer := time.NewTimer(c.reconcileWindow)
	select {
	case <-timer.C:
	case <-ctx.Done():
		timer.Stop()
	}
	closed.Store(true)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-connects:
		return nil, errWindowCut
	default:
		if c.linkDown.Load() {
			return nil, errWindowCut
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return found, nil
}

var errWindowCut = errors.New("the broker connection was lost while its retained messages were read")

// teardownTime bounds the end of a snapshot window.
const teardownTime = 2 * time.Second

// takeOver reads once what the run before left under this instance's own
// status topics: the clients it left at home and the devices it left online,
// which only this run can declare gone, and the items of options that are switched off now.
//
// Discovery configs are not touched: their topics do not say whose they are.
func (c *Coordinator) takeOver(ctx context.Context) error {
	if c.sub == nil {
		return nil
	}
	clients := c.topics.status(c.topics.site, "client")
	health := c.topics.status(c.topics.site, "health") + "/"
	devices := c.topics.status(c.topics.site, "device")
	controls := c.configuredControls()
	signal := c.cfg.Clients.SignalSensor && c.cfg.ClassicEnable

	filters := []string{clients + "/#", devices + "/+/" + keyOnline}
	if !c.cfg.ClassicEnable {
		filters = append(filters, health+"#")
	}
	if !controls.DeviceLocate {
		filters = append(filters, devices+"/+/"+keyLocate)
	}
	// switchedOff says that this configuration publishes nothing there.
	switchedOff := func(topic string) bool {
		rest, client := strings.CutPrefix(topic, clients+"/")
		if !client {
			return !strings.HasSuffix(topic, "/"+keyOnline)
		}
		_, item, _ := strings.Cut(rest, "/")
		return !c.cfg.Clients.Enable ||
			item == keyClientSignal && !signal ||
			item == keyClientBlocked && !controls.ClientBlock
	}

	level := slog.LevelWarn
	return c.until(ctx, tidyMax, func() bool {
		found, err := c.readRetained(ctx, filters)
		if err == nil {
			var off []string
			for topic := range found {
				if switchedOff(topic) {
					off = append(off, topic)
				}
			}
			if c.cfg.Clients.Enable {
				c.adoptClients(found, clients+"/", time.Now())
			}
			c.adoptDevices(found, devices+"/")
			if len(off) > 0 {
				if err = c.pub.state.Evict(ctx, off...); err == nil {
					c.log.Info("coordinator.switched_off_cleared", slog.Int("topics", len(off)))
				}
			}
		}
		if err != nil && ctx.Err() == nil {
			c.log.Log(ctx, min(level, c.publishLevel()), "coordinator.leftovers_failed",
				slog.String("err", err.Error()), slog.String("note", "looked for again"))
			if !c.linkDown.Load() {
				level = slog.LevelDebug // a broker that does not let us look says so once
			}
		}
		return err == nil
	})
}

// adoptDevices notes every device the broker holds as online and no poll has
// listed yet, for [Coordinator.sweepDevices].
func (c *Coordinator) adoptDevices(found map[string][]byte, prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic, payload := range found {
		rest, ok := strings.CutPrefix(topic, prefix)
		id, item, _ := strings.Cut(rest, "/")
		if !ok || item != keyOnline || !isBareMAC(id) {
			continue
		}
		var status struct {
			Val bool `json:"val"`
		}
		if json.Unmarshal(payload, &status) != nil || !status.Val || c.seen[model.MAC(id)] {
			continue
		}
		if _, noted := c.left[model.MAC(id)]; !noted {
			c.left[model.MAC(id)] = absence{}
		}
	}
}

// adoptClients takes every client the broker holds as home into the
// presence tracking. It stays home for the grace time, like one that the
// last poll did not list, and is this run's own as soon as it is listed.
func (c *Coordinator) adoptClients(found map[string][]byte, prefix string, now time.Time) {
	item := func(key, name string, v any) bool {
		var status struct {
			Val json.RawMessage `json:"val"`
		}
		return json.Unmarshal(found[prefix+key+"/"+name], &status) == nil &&
			json.Unmarshal(status.Val, v) == nil
	}
	n := 0
	c.mu.Lock()
	for topic := range found {
		key, name, _ := strings.Cut(strings.TrimPrefix(topic, prefix), "/")
		if name != keyState && name != keyOnline {
			continue
		}
		if _, known := c.clients[key]; known {
			continue
		}
		var (
			presence string
			online   bool
			attrs    clientAttrs
		)
		_, _ = item(key, keyState, &presence), item(key, keyOnline, &online)
		if presence != payloadHome && !online {
			continue
		}
		cl := model.Client{ID: key}
		if mac, err := model.ParseMAC(key); err == nil && isBareMAC(key) {
			cl = model.Client{MAC: mac}
		}
		if item(key, keyAttributes, &attrs) {
			cl.Name, cl.Type, cl.IsGuest = attrs.Name, model.ClientType(attrs.Type), attrs.Guest
			cl.Network, cl.VLAN, cl.SSID = attrs.Network, attrs.VLAN, attrs.SSID
		}
		c.clients[key] = clientState{lastSeen: now, home: true, adopted: true, client: cl}
		n++
	}
	c.mu.Unlock()
	if n > 0 {
		c.log.Debug("coordinator.clients_taken_over", slog.Int("count", n))
	}
}
