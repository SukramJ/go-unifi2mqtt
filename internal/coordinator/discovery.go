// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"errors"
	"log/slog"
	"time"

	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/hass"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// Home Assistant discovery.
//
// Discovery configs are retained and published at QoS 1: they create
// entities, and a lost one leaves a device silently missing from Home
// Assistant with its state topics still arriving. State values, by
// contrast, are QoS 0: the next change publishes the item again, and so
// does the full republish after a reconnect.

// Subscriber is the inbound MQTT contract, narrowed to what the
// coordinator needs for the Home Assistant birth message.
type Subscriber interface {
	Subscribe(ctx context.Context, filter string, qos mqtt.QoS, handler mqtt.MessageHandler, opts ...mqtt.SubscribeOption) (mqtt.SubscribeResult, error)
}

// publishDiscovery announces one device's entities.
func (c *Coordinator) publishDiscovery(ctx context.Context, dev *model.Device) error {
	if c.hass == nil {
		return nil
	}
	entries, err := c.hass.Device(dev)
	if err != nil {
		return err
	}
	controls, err := c.hass.DeviceControls(dev, c.controlOptions())
	if err != nil {
		return err
	}
	entries = append(entries, controls...)

	announced := c.pub.announce(ctx, entries)
	topics := make([]string, 0, len(entries))
	for _, e := range entries {
		topics = append(topics, e.ConfigTopic)
	}

	// Remember what this device announced, so entities that stop being
	// generated — a port that disappeared, a radio that was disabled —
	// can be removed rather than lingering with nothing to update them.
	c.mu.Lock()
	previous := c.announced[dev.MAC]
	c.announced[dev.MAC] = topics
	c.mu.Unlock()

	return errors.Join(announced, c.removeStale(ctx, previous, topics))
}

// removeStale clears discovery configs that were announced before but
// are not part of the current set.
func (c *Coordinator) removeStale(ctx context.Context, previous, current []string) error {
	if len(previous) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(current))
	for _, t := range current {
		keep[t] = true
	}
	var stale []string
	for _, t := range previous {
		if keep[t] {
			continue
		}
		c.log.Info("coordinator.discovery_removed", slog.String("topic", t))
		stale = append(stale, t)
	}
	return c.pub.withdraw(ctx, stale)
}

// clearConfig removes an entity from Home Assistant by publishing an
// empty retained payload to its config topic. An empty payload is how
// MQTT deletes a retained message, and how Home Assistant is told the
// entity is gone. What the broker does not take stays owed.
func (c *Coordinator) clearConfig(ctx context.Context, topic string) error {
	return c.pub.publishConfig(ctx, topic, nil)
}

// forgetDiscovery removes every entity a device announced. Called when
// the device disappears from the site.
func (c *Coordinator) forgetDiscovery(ctx context.Context, mac model.MAC) {
	c.mu.Lock()
	topics := c.announced[mac]
	delete(c.announced, mac)
	c.mu.Unlock()

	if err := c.pub.withdraw(ctx, topics); err != nil {
		c.log.Log(ctx, c.publishLevel(), "coordinator.discovery_clear_failed",
			slog.String("mac", mac.Colon()), slog.String("err", err.Error()), slog.String("note", "made up for"))
		return
	}
	if len(topics) > 0 {
		c.log.Info("coordinator.discovery_cleared",
			slog.String("mac", mac.Colon()), slog.Int("entities", len(topics)))
	}
}

// watchHomeAssistant subscribes to Home Assistant's status topic and
// republishes discovery when it comes back.
//
// The configs are retained, so a restarted Home Assistant normally gets
// them from the broker. Re-announcing covers the case where the broker
// no longer holds them — a store without persistence that restarted
// together with Home Assistant, a config someone cleared.
//
// The grace period gives Home Assistant's own start time to settle
// before the configs arrive (CONCEPT.md §6.5).
//
// The topic is the runtime's [hapub.Runtime.BirthTopic]: HASS_BIRTH_TOPIC
// when set, otherwise `homeassistant/status` whatever HASS_BASE_TOPIC is,
// because Home Assistant derives its default birth topic from the
// constant default prefix, not from the configured discovery prefix.
//
// The sweep's snapshot window subscribes `<prefix>/+/+/config` and
// `<prefix>/+/+/+/config`, which cannot match `<prefix>/status`, so the
// birth message arrives once. A second delivery would be harmless:
// c.rediscover is buffered-1 with drop-on-full, so it costs at most one
// extra re-announce.
func (c *Coordinator) watchHomeAssistant(ctx context.Context, sub Subscriber) error {
	if c.hass == nil || sub == nil {
		return nil
	}

	topic := c.ha().BirthTopic()
	_, err := sub.Subscribe(ctx, topic, mqtt.QoS1, func(msg *mqtt.Message) {
		// The handler runs inline in the client's read loop, so it must
		// not block: anything slower than a channel send stalls
		// acknowledgement processing and the keep-alive watchdog.
		if string(msg.Payload) != "online" {
			return
		}
		select {
		case c.rediscover <- struct{}{}:
		default: // one pending re-announce is enough
		}
	})
	if err != nil {
		return err
	}
	c.log.Info("coordinator.hass_status_subscribed", slog.String("topic", topic))
	return nil
}

// rediscoverLoop waits for Home Assistant birth messages and
// re-announces every known entity after the grace period.
func (c *Coordinator) rediscoverLoop(ctx context.Context) error {
	grace := c.cfg.HASSBirthGracetimeDuration()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.rediscover:
			c.log.Info("coordinator.hass_birth",
				slog.Duration("republish_in", grace))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(grace):
			}

			c.reannounce(ctx)
		}
	}
}

// reannounce sends every announced discovery config again, whoever
// announced it: devices, clients, SSID switches and site health. What the
// broker does not take stays owed.
func (c *Coordinator) reannounce(ctx context.Context) {
	c.pub.clear()
	sent, err := c.pub.settleConfigs(ctx)
	if err != nil {
		c.nudge(c.owing) // an unsent config the pass did not reach
		c.log.Log(ctx, c.publishLevel(), "coordinator.rediscover_failed",
			slog.Int("sent", sent), slog.String("err", err.Error()))
		return
	}
	c.log.Info("coordinator.discovery_announced", slog.Int("entities", sent))
}

// controlOptions reports which control entities to announce.
//
// Gated twice on purpose: on the operator having enabled the control,
// and on the capability actually being available. A switch the daemon
// cannot serve produces an entity that errors on click, which is worse
// than not offering it (CONCEPT.md §3.3). One that worked stays through
// an outage, see [Coordinator.offered].
func (c *Coordinator) controlOptions() hass.ControlOptions {
	if !c.cfg.Controls.Enable {
		return hass.ControlOptions{}
	}
	ctl := c.cfg.Controls
	return hass.ControlOptions{
		// Available on the official API, so config alone decides.
		DeviceRestart:  ctl.DeviceRestart,
		PortPowerCycle: ctl.PortPowerCycle,
		GuestAuthorize: ctl.GuestAuthorize,
		// Classic-only: the capability has to be there too.
		DeviceLocate: ctl.DeviceLocate && c.offered(unifi.CapDeviceLocate),
		ClientBlock:  ctl.ClientBlock && c.offered(unifi.CapClientBlock),
		WLANEnable:   ctl.WLANEnable && c.offered(unifi.CapWLANToggle),
	}
}

// offered reports whether entities that need a capability belong in Home
// Assistant: once it is or was available. An outage takes values and
// commands away for a while; removing the entities with it would tear
// them out of every automation that names them.
func (c *Coordinator) offered(capability unifi.Capability) bool {
	if c.caps.Has(capability) {
		c.everLive.Store(capability, true)
		return true
	}
	_, was := c.everLive.Load(capability)
	return was
}

// DiscoveryConfig builds the hass configuration for this coordinator's
// topic layout. Exposed so main can construct the builder without
// duplicating the topic rules.
func (c *Coordinator) DiscoveryConfig(baseTopic, language string) hass.Config {
	return hass.Config{
		BaseTopic: baseTopic,
		Topics:    c,
		Site:      c.site.Internal,
		SiteName:  c.site.Name,
		Language:  language,
	}
}

// publishHealthDiscovery announces the site health entities.
//
// Called only once the classic layer has actually answered: announcing
// them without it would create entities whose topics never receive a
// value, leaving them at "unknown" forever (CONCEPT.md §3.3).
func (c *Coordinator) publishHealthDiscovery(ctx context.Context) error {
	if c.hass == nil || c.healthDiscovered.Load() {
		return nil
	}
	entries, err := c.hass.Health()
	if err != nil {
		return err
	}
	if err := c.pub.announce(ctx, entries); err != nil {
		return err
	}
	c.healthDiscovered.Store(true)
	// Only ever moves forward: this is the sweep's ClassSite readiness
	// signal, not the announce latch above.
	c.healthAnnounced.Store(true)
	c.log.Info("coordinator.health_discovery_announced", slog.Int("entities", len(entries)))
	return nil
}
