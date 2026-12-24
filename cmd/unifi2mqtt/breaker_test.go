// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"sukramj.dev/go-mqtt"
)

// droppedPublisher fails every publish with ErrConnectionLost, which the
// breaker counts: what a connection drop does to the publishes in flight.
type droppedPublisher struct{ calls atomic.Int32 }

func (p *droppedPublisher) Publish(context.Context, string, []byte, mqtt.QoS, bool, ...mqtt.PublishOption) error {
	p.calls.Add(1)
	return mqtt.ErrConnectionLost
}

// upConnector connects at once, as a broker that is back does.
type upConnector struct{}

func (upConnector) Connect(context.Context) error    { return nil }
func (upConnector) Disconnect(context.Context) error { return nil }

// TestAReconnectClosesTheCircuit drives the composition root's lifecycle
// through a real connect: a circuit a connection drop opened is closed by
// the OnConnect hook (Breaker.Reset, go-mqtt v1.9.0), so the first
// publishes on the new connection reach the client instead of being
// refused with ErrCircuitOpen.
func TestAReconnectClosesTheCircuit(t *testing.T) {
	pub := &droppedPublisher{}
	breaker := mqtt.NewBreaker(pub, mqtt.BreakerConfig{FailureThreshold: 1})
	_ = breaker.Publish(t.Context(), "t", nil, mqtt.QoS1, false)
	if err := breaker.Publish(t.Context(), "t", nil, mqtt.QoS1, false); !errors.Is(err, mqtt.ErrCircuitOpen) {
		t.Fatalf("test setup: the circuit did not open: %v", err)
	}

	lc := newMQTTLifecycle(upConnector{}, breaker)
	if err := lc.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = lc.Stop(context.Background()) })

	before := pub.calls.Load()
	if err := breaker.Publish(t.Context(), "t", nil, mqtt.QoS1, false); errors.Is(err, mqtt.ErrCircuitOpen) {
		t.Fatal("the first publish after the reconnect was refused by the open circuit")
	}
	if pub.calls.Load() != before+1 {
		t.Error("the first publish after the reconnect did not reach the client")
	}
}
