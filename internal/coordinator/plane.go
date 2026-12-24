// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"log/slog"
	"time"

	"sukramj.dev/go-hamqtt/discovery"
	hapub "sukramj.dev/go-hamqtt/publisher"
	hagomqtt "sukramj.dev/go-hamqtt/publisher/gomqtt"
	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/hass"
)

// The go-hamqtt publishing planes.
//
// Three of this daemon's four planes go out through
// sukramj.dev/go-hamqtt's publisher package: entity state
// ([hapub.StatePublisher]), the bridge's own birth/death marker and the
// orphan sweep ([hapub.Runtime]), and the inbound command tree
// ([hapub.CommandRouter]). Discovery configs go out through this
// package's own [publisher.publishConfig], one retained config per
// entity; CONCEPT.md §6.6 says why they are not device bundles.
//
// # Every QoS is stated
//
// This daemon publishes at two levels: discovery configs and the
// availability marker at QoS 1, state at QoS 0. [hapub.QoS]'s zero value
// is [hapub.QoSUnset], and what it resolves to depends on the plane: QoS
// 1 in the runtime and the command router, QoS 0 for status objects and
// pulses. An omitted field is therefore a level nobody wrote down, and
// one that a change of encoding would move. Deliberate QoS 0 is the
// [hapub.QoSAtMostOnce] sentinel (0x80), outside the wire's 0-2 range so
// that "unset" and "deliberately at most once" cannot be written the
// same way.
//
// There is no operator setting for QoS: the values below are
// compile-time constants. The bridge level of availability is the one
// retained `<name>/connected` that [hapub.Runtime] owns; the device
// level is the object's `online` status item, which the state plane
// writes.
//
// TestEveryPlanePublishReachesTheWireAtTheStatedQoS reads the publish
// levels off recorded transport calls. CommandQoS is the QoS of a
// SUBSCRIBE, which those transports do not record, so no test holds it.
const (
	// StateQoS is every status item, attributes and `<name>/info`
	// publish: QoS 0, retained, as spec §4 has it. The next change or
	// the next reconnect publishes the item again; a lost config has no
	// such second chance, see discovery.go.
	StateQoS = hapub.QoSAtMostOnce
	// AvailabilityQoS is the bridge's retained `<name>/connected`,
	// the Last Will derived from it, and the sweep's snapshot
	// subscription — all of which [hapub.Config.QoS] governs together.
	// QoS 1: one lost marker greys out every entity.
	AvailabilityQoS = hapub.QoSAtLeastOnce
	// CommandQoS is every inbound command subscription. QoS 1: a
	// command dropped in transit is a button press that did nothing,
	// with nothing anywhere to explain it.
	CommandQoS = hapub.QoSAtLeastOnce
	// PulseQoS is [hapub.StateConfig.PulseQoS], the level of the one
	// event this daemon publishes, `<name>/status/bridge/error`. Stated
	// although QoS 0 is the field's default: a plane that states its
	// StateQoS and leaves this one alone gets the warning
	// `publisher.state.pulse_qos_unstated` at construction.
	PulseQoS = StateQoS
)

// RuntimeConfig is the one [hapub.Config] this daemon builds.
//
// A method rather than a literal at the composition root, because a
// second copy is how a daemon and its tests end up configured
// differently.
//
// [hapub.Config.Layout] is stated and [hapub.Config.StatusTopic] is
// not: with a layout in hand the runtime derives the status topic from
// [hatopic.Layout.Bridge] and refuses a StatusTopic that disagrees with
// it, so the will, the announcements and every config's availability
// list are one string by construction rather than by convention.
func (c *Coordinator) RuntimeConfig(log *slog.Logger) hapub.Config {
	return hapub.Config{
		Prefix: c.cfg.HASSBaseTopic,
		// Empty is go-hamqtt's default, homeassistant/status: Home
		// Assistant's default birth topic whatever the discovery prefix.
		// HASS_BIRTH_TOPIC only when the operator changed it in the MQTT
		// integration.
		BirthTopic:         c.cfg.HASSBirthTopic,
		Layout:             hass.NewLayout(c),
		QoS:                AvailabilityQoS,
		LegacyEntityTopics: hass.LegacyConfigTopicForms(),
		Logger:             log,
	}
}

// newStatePlane builds the state publisher over tr.
//
// [hapub.StateConfig.Encoding] is the mqtt-smarthome status object: every
// status item is `{"val","ts","lc"}`, deduplicated on `val`, with `lc`
// kept per topic. No [hapub.StateConfig.ExtensionKey]: this bridge has
// no project field to put beside `val`. Clock is nil in the daemon —
// [time.Now] — and pinned by tests, which is what keeps the published
// surface reproducible.
//
// CommandFilters is the guard that makes a self-echo impossible: a
// broker delivers this process's own publishes back to it, so a state
// topic matching one of its own command filters is a write it performs
// on itself. Under mqtt-smarthome the two trees cannot meet at all —
// every status item is under `<name>/status/` and every command filter
// under `<name>/set/` — and the guard stays as the statement of it.
func newStatePlane(tr hapub.Transport, filters []string, clock func() time.Time, log *slog.Logger) *hapub.StatePublisher {
	return hapub.NewStatePublisher(tr, hapub.StateConfig{
		QoS:            StateQoS,
		PulseQoS:       PulseQoS,
		Encoding:       discovery.StatusObjectEncoding,
		CommandFilters: filters,
		Clock:          clock,
		Logger:         log,
	})
}

// newCommandRouter builds the inbound router over tr.
//
// Workers is 1: this daemon's handler parses and enqueues onto its own
// bounded channel and nothing else, and the execution behind that
// channel has always been serial. A wider router would buy nothing and
// would reorder two commands for one device.
//
// DeliverRetained stays false, which is the policy the hand-written
// `if msg.Retain` check in onCommand enforced: a retained command is a
// replay, not a request, and the broker re-delivers it on every
// (re)subscribe.
func newCommandRouter(ctx context.Context, tr hapub.Transport, log *slog.Logger) *hapub.CommandRouter {
	return hapub.NewCommandRouter(tr, hapub.CommandConfig{
		QoS:             CommandQoS,
		Workers:         1,
		DeliverRetained: false,
		Lifecycle:       ctx,
		Logger:          log,
	})
}

// --- the transport -----------------------------------------------------

// planePublisher is the publish half of the planes' [hapub.Transport],
// resolved at call time rather than captured.
//
// It has to be late-bound: [Coordinator.SetPublisher] and
// [Coordinator.SetSubscriber] exist because the MQTT client needs the
// Last Will before it is built and the will is the runtime's own
// statement, so the runtime — and therefore its transport — has to
// exist before the client does.
type planePublisher struct{ c *Coordinator }

// Publish routes the bridge's availability marker around the circuit
// breaker and everything else through it.
//
// The asymmetry is deliberate and it closes a self-locking circle.
// [mqtt.Breaker] does not count [mqtt.ErrNotConnected], but it counts
// [mqtt.ErrConnectionLost] and [mqtt.ErrAckTimeout] (the publishes a connection drop cuts off, and a
// degraded broker before it), so a drop can still leave the circuit
// open — and the first thing a reconnected daemon does is announce its
// `connected` level. Behind the breaker that announcement fails fast with ErrCircuitOpen,
// nothing retries it, and the retained marker stays at the 0 the
// broker's Last Will just wrote: every entity of the fleet sits
// unavailable under `availability_mode: "all"` until the next
// reconnect, with a daemon that is demonstrably connected and
// publishing state nobody displays. The same applies at shutdown, where
// the 0 is the only marker that goes out at all — a graceful
// DISCONNECT suppresses the will, so a marker the breaker refused
// leaves a retained 2 standing forever.
//
// The breaker exists for volume: several hundred retained topics per
// poll cycle, each otherwise stalling a full AckTimeout while a broker
// is degraded. Birth and death are one publish each, and they are the
// two an operator cannot afford to lose.
func (p planePublisher) Publish(
	ctx context.Context,
	topic string,
	payload []byte,
	qos mqtt.QoS,
	retain bool,
	opts ...mqtt.PublishOption,
) error {
	out := p.c.publisherFor(topic)
	if out == nil {
		return ErrNoPublisher
	}
	return out.Publish(ctx, topic, payload, qos, retain, opts...)
}

// planeSubscriber is the subscribe half.
//
// Subscriptions go to the client directly, never through the breaker —
// the reasoning main.go already carried for the command and birth
// subscriptions: they are startup-path calls with their own
// SUBACK-bounded wait and must not be refused during a publish-side
// brownout.
type planeSubscriber struct{ c *Coordinator }

func (s planeSubscriber) Subscribe(
	ctx context.Context,
	filter string,
	qos mqtt.QoS,
	handler mqtt.MessageHandler,
	opts ...mqtt.SubscribeOption,
) (mqtt.SubscribeResult, error) {
	if s.c.sub == nil {
		return mqtt.SubscribeResult{}, ErrNoSubscriber
	}
	return s.c.sub.Subscribe(ctx, filter, qos, handler, opts...)
}

// Unsubscribe completes [mqtt.Subscriber] over this package's narrower
// [Subscriber], which does not require it — the birth watcher never
// unsubscribes. A subscriber without it reports rather than silently
// leaving a wildcard window installed for the process lifetime, which
// is what the sweep's snapshot would otherwise do.
func (s planeSubscriber) Unsubscribe(ctx context.Context, filter string) error {
	u, ok := s.c.sub.(unsubscriber)
	if !ok {
		return ErrNoSubscriber
	}
	return u.Unsubscribe(ctx, filter)
}

// planeTransport is the [hapub.Transport] all three planes ride.
//
// Built through the shipped adapter rather than by hand, so the
// byte-wise QoS translation and the message shim are go-hamqtt's.
func (c *Coordinator) planeTransport() hapub.Transport {
	return hagomqtt.Split(planePublisher{c}, planeSubscriber{c})
}

// publisherFor picks the outbound publisher for one topic. See
// [planePublisher.Publish] for why the availability marker is special.
func (c *Coordinator) publisherFor(topic string) Publisher {
	if topic == c.AvailabilityTopic() && c.direct != nil {
		return c.direct
	}
	return c.pub.out
}
