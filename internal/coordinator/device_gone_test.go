// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// cleared is the discovery configs emptied so far that belong to mac.
func (b *fakeBroker) cleared(mac model.MAC) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, m := range b.msgs {
		if strings.HasPrefix(m.topic, "homeassistant/") && strings.Contains(m.topic, mac.String()) && m.payload == "" {
			n++
		}
	}
	return n
}

func (s *fakeSource) setDevices(d []model.Device) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices = d
}

// announcedHarness has polled everything once, with discovery on.
func announcedHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, hassConfig(t))
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	h.pollDevices(t)
	return h
}

func (h *harness) pollDevices(t *testing.T) {
	t.Helper()
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
}

// pollDevicesUntilGone polls as often as it takes for a device the console
// does not list any more to count as gone.
func (h *harness) pollDevicesUntilGone(t *testing.T) {
	t.Helper()
	for range goneAfterPolls {
		time.Sleep(h.c.cfg.RefreshDevicesDuration())
		h.pollDevices(t)
	}
}

// A list without any device is far more often a permission problem than an
// empty site, however long it lasts.
func TestEmptyDeviceListRemovesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := announcedHarness(t)
		h.src.mu.Lock()
		h.src.devices, h.src.details = nil, nil
		h.src.mu.Unlock()
		for range 60 {
			time.Sleep(time.Minute)
			h.pollDevices(t)
			if err := h.c.refreshStatic(t.Context()); err != nil {
				t.Fatalf("refreshStatic: %v", err)
			}
		}
		for _, mac := range []model.MAC{gwMAC, swMAC, apMAC} {
			if n := h.broker.cleared(mac); n != 0 {
				t.Errorf("%s lost %d entities to empty lists", mac, n)
			}
			// It can still be commanded: the console may well know it.
			if _, ok := h.c.deviceFor(mac); !ok {
				t.Errorf("%s is no longer known", mac)
			}
		}
	})
}

// A device is gone after three polls in a row without it that cover two
// intervals, not before; commands pull polls forward.
func TestMissingDeviceIsRemovedByTheRule(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := announcedHarness(t)
		all := sampleDevices()

		// Missing twice, then back: counted from the start again.
		h.src.setDevices(all[:2])
		for range 2 {
			time.Sleep(time.Minute)
			h.pollDevices(t)
		}
		h.src.setDevices(all)
		time.Sleep(time.Minute)
		h.pollDevices(t)

		h.src.setDevices(all[:2])
		for range 5 { // five polls within seconds
			time.Sleep(time.Second)
			h.pollDevices(t)
		}
		if n := h.broker.cleared(apMAC); n != 0 {
			t.Fatalf("%d entities removed within seconds", n)
		}
		time.Sleep(2 * time.Minute)
		h.pollDevices(t)
		if n := h.broker.cleared(apMAC); n == 0 {
			t.Error("the device is still announced after three polls and two intervals without it")
		}
		if n := h.broker.cleared(swMAC); n != 0 {
			t.Errorf("a listed device lost %d entities", n)
		}
	})
}

// A device that comes back is announced with the next static poll, which
// is pulled forward instead of coming within the hour.
func TestReturningDeviceIsAnnouncedAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := announcedHarness(t)
		select {
		case <-h.c.nudgeStatic:
			t.Error("the first poll asked for details that are there")
		default:
		}
		h.src.setDevices(sampleDevices()[:2])
		h.pollDevicesUntilGone(t)
		h.src.setDevices(sampleDevices())
		h.pollDevices(t)
		select {
		case <-h.c.nudgeStatic:
		default:
			t.Fatal("no static poll was asked for")
		}
		h.pollDevices(t)
		select {
		case <-h.c.nudgeStatic:
			t.Error("the static poll is asked for with every poll")
		default:
		}
	})
}

// The detail response of one device can fail while the list is fine. Its
// ports and radios are unknown then, not gone.
func TestFailedDetailKeepsPortsAndRadios(t *testing.T) {
	t.Parallel()

	h := announcedHarness(t)
	overview := sampleDevices()
	for i := range overview {
		overview[i].DetailsMissing = true
	}
	h.src.mu.Lock()
	h.src.details = overview
	h.src.mu.Unlock()
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	for _, mac := range []model.MAC{swMAC, apMAC} {
		if n := h.broker.cleared(mac); n != 0 {
			t.Errorf("%s lost %d entities to a failed detail request", mac, n)
		}
	}
	if d, _ := h.c.deviceFor(swMAC); len(d.Ports) != 2 || d.UplinkMAC != gwMAC {
		t.Errorf("the switch lost its details: %+v", d)
	}
}
