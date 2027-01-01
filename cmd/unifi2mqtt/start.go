// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SukramJ/go-bridgeui"
	"github.com/SukramJ/go-bridgeui/diagreport"

	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/coordinator"
)

// The page, the broker and the console start side by side: each of them may
// be missing after a power cut, and the page is what says which one.

// handover gives the broker's connection events to one coordinator at a time:
// first to one that only knows the instance's name, and once the console has
// answered to the one that runs.
type handover struct {
	mu        sync.Mutex
	connected bool
	waiting   *coordinator.Coordinator
	running   *coordinator.Coordinator
}

func (h *handover) onConnect(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connected = true
	if h.running != nil {
		h.running.OnConnect(ctx)
		return
	}
	h.announceWaiting(ctx)
}

// waitingRetry is the pause before a `<name>/connected` the broker did not
// take is sent again.
const waitingRetry = 30 * time.Second

// announceWaiting runs until the broker has taken it, the console has
// answered, or the connection is gone; the caller holds mu.
func (h *handover) announceWaiting(ctx context.Context) {
	if h.waiting.AnnounceWaiting(ctx) == nil {
		return
	}
	time.AfterFunc(waitingRetry, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if ctx.Err() == nil && h.connected && h.running == nil {
			h.announceWaiting(ctx)
		}
	})
}

func (h *handover) onDisconnect(context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connected = false
	h.current().OnDisconnect()
}

// take makes c the one that runs, in the state the connection is in.
func (h *handover) take(ctx context.Context, c *coordinator.Coordinator) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = c
	if h.connected {
		c.OnConnect(ctx)
	} else {
		c.OnDisconnect()
	}
}

// current is the coordinator that holds the connection; the caller holds mu.
func (h *handover) current() *coordinator.Coordinator {
	if h.running != nil {
		return h.running
	}
	return h.waiting
}

// last is the coordinator that ran, nil when the console never answered.
func (h *handover) last() *coordinator.Coordinator {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running
}

// announceOffline writes `<name>/connected` 0, when there is a connection to
// write it on.
func (h *handover) announceOffline(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connected {
		h.current().AnnounceOffline(ctx)
	}
}

// connectBroker connects the lifecycle, again and again until ctx ends; drops
// after that are the lifecycle's own matter. firstFailure hears the first
// error. Only settings no retry can help, such as an address that
// is none, end it.
func connectBroker(ctx context.Context, lc *mqtt.Lifecycle, logger *slog.Logger, firstFailure func(error)) error {
	backoff := time.Second
	for first := true; ; first = false {
		err := lc.Start(ctx)
		if err == nil || errors.Is(err, mqtt.ErrBadBrokerURL) || errors.Is(err, mqtt.ErrInvalidConfig) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if first {
			firstFailure(err)
		}
		logger.Warn("unifi2mqtt.mqtt_start_retry",
			slog.String("err", err.Error()), slog.Duration("retry_in", backoff))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// startReport finishes the start report once every part of the start is
// through, or with the first failure: a console that never answers leaves a
// report that says why.
type startReport struct {
	*diagreport.Recorder
	open atomic.Int32
}

func newStartReport(rec *diagreport.Recorder, parts int32) *startReport {
	r := &startReport{Recorder: rec}
	r.open.Store(parts)
	return r
}

func (r *startReport) partDone() {
	if r.open.Add(-1) == 0 {
		r.Finish(nil)
	}
}

// lateOnboarding is the page's device actions, which the coordinator serves
// once there is one.
type lateOnboarding struct {
	p atomic.Pointer[coordinator.Onboarding]
}

func (l *lateOnboarding) get(device string) (*coordinator.Onboarding, error) {
	o := l.p.Load()
	if o == nil {
		return nil, fmt.Errorf("%w: %s: the console has not answered yet", bridgeui.ErrUnknownDevice, device)
	}
	return o, nil
}

// DeviceProfile is [coordinator.Onboarding.DeviceProfile].
func (l *lateOnboarding) DeviceProfile(ctx context.Context, device string) (string, diagreport.DeviceProfile, error) {
	o, err := l.get(device)
	if err != nil {
		return "", diagreport.DeviceProfile{}, err
	}
	return o.DeviceProfile(ctx, device)
}

// Watch is [coordinator.Onboarding.Watch].
func (l *lateOnboarding) Watch(ctx context.Context, device string, rec *diagreport.Recorder) ([]diagreport.Attr, time.Duration, func(), error) {
	o, err := l.get(device)
	if err != nil {
		return nil, 0, nil, err
	}
	return o.Watch(ctx, device, rec)
}
