// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// wireless is a client on no network in particular.
func wireless(mac string) model.Client {
	m := model.MustParseMAC(mac)
	return model.Client{MAC: m, ID: "id-" + m.String(), Name: "Client " + m.String(), Type: model.ClientWireless}
}

func (h *harness) pollClients(t *testing.T, clients ...model.Client) {
	t.Helper()
	h.src.mu.Lock()
	h.src.clients = clients
	h.src.mu.Unlock()
	if err := h.c.refreshClients(t.Context()); err != nil {
		t.Fatalf("refreshClients: %v", err)
	}
}

// retainedClients is the client segments with a non-empty retained message
// under prefix: what a subscriber connecting now would get.
func (b *fakeBroker) retainedClients(prefix string) map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	last := map[string]string{}
	for _, m := range b.msgs {
		if m.retain && strings.HasPrefix(m.topic, prefix) {
			last[m.topic] = m.payload
		}
	}
	out := map[string]bool{}
	for topic, payload := range last {
		if _, rest, ok := strings.Cut(topic, "client"); ok && payload != "" {
			out[strings.Split(rest[1:], "/")[0]] = true
		}
	}
	return out
}

// Who is published keeps its place when more clients join than CLIENTS.MAX
// allows, whatever their addresses sort like.
func TestPublishedClientKeepsItsPlace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, clientConfig(t, "  MAX: 3\n"))
		phone := wireless("00:00:5e:00:53:80")
		h.pollClients(t, phone)
		for range 30 {
			time.Sleep(time.Minute)
			h.pollClients(t, phone, wireless("00:00:5e:00:53:01"), wireless("00:00:5e:00:53:02"), wireless("00:00:5e:00:53:03"))
		}
		if got, _ := h.broker.latest("unifi/status/default/client/00005e005380/state"); got != "home" {
			t.Errorf("the phone is %q while the console lists it, want home", got)
		}
		// The place left out has nothing published, least of all "away".
		if got, ok := h.broker.latest("unifi/status/default/client/00005e005303/state"); ok {
			t.Errorf("the client beyond MAX is published as %q", got)
		}
	})
}

// A client that was away while others took the free places is still
// published: it is home again, not away.
func TestReturningClientIsHomeAboveTheCap(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, clientConfig(t, "  MAX: 2\n"))
		phone := wireless("00:00:5e:00:53:80")
		h.pollClients(t, phone, wireless("00:00:5e:00:53:01"))
		time.Sleep(10 * time.Minute)
		h.pollClients(t, wireless("00:00:5e:00:53:01"), wireless("00:00:5e:00:53:02"))
		if got, _ := h.broker.latest("unifi/status/default/client/00005e005380/state"); got != "not_home" {
			t.Fatalf("the phone is %q after it left", got)
		}
		h.pollClients(t, phone, wireless("00:00:5e:00:53:01"), wireless("00:00:5e:00:53:02"))
		if got, _ := h.broker.latest("unifi/status/default/client/00005e005380/state"); got != "home" {
			t.Errorf("the phone is %q after it came back, want home", got)
		}
	})
}

// Clients that change their address leave no more behind than the limit
// allows, in this process and on the broker. The one that is home and the
// one a command blocked stay.
func TestKnownClientsAreBounded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := controlHarness(t, "")
		h.c.cfg.Clients.Max = 10
		limit := 500
		phone, tablet := wireless("00:00:5e:00:53:80"), wireless("00:00:5e:00:53:81")
		h.pollClients(t, phone, tablet)
		if err := h.c.dispatch(t.Context(), command{kind: cmdKindBlock, mac: tablet.MAC, on: true}); err != nil {
			t.Fatal(err)
		}

		for i := range 150 {
			now := make([]model.Client, 0, 6)
			now = append(now, phone)
			for j := range 5 {
				now = append(now, wireless(fmt.Sprintf("02:00:00:00:%02x:%02x", i, j)))
			}
			time.Sleep(h.c.cfg.Clients.AwayTimeoutDuration())
			h.pollClients(t, now...)
		}

		if got := len(h.c.clients); got != limit {
			t.Errorf("%d clients are known, want %d", got, limit)
		}
		for name, prefix := range map[string]string{"state": "unifi/status/default/client/", "discovery": "homeassistant/"} {
			got := h.broker.retainedClients(prefix)
			if len(got) != limit {
				t.Errorf("%s: %d clients are retained, want %d", name, len(got), limit)
			}
			for _, cl := range []model.Client{phone, tablet} {
				if !got[cl.Key()] {
					t.Errorf("%s: %s is gone", name, cl.Name)
				}
			}
			if got["020000000000"] {
				t.Errorf("%s: the client away the longest is still there", name)
			}
		}
		if got := len(h.c.clientsDiscovered) + len(h.c.announcedClients); got != 2*limit {
			t.Errorf("%d announcement records, want %d", got, 2*limit)
		}
		for topic := range h.c.pub.claims().Published {
			if strings.Contains(topic, "020000000000") {
				t.Errorf("%s is still remembered", topic)
			}
		}
	})
}

// Clients named in INCLUDE_MACS are the operator's choice; they never
// make room for one another.
func TestIncludedClientsAreNeverRetired(t *testing.T) {
	t.Parallel()

	macs, all := make([]string, 0, 600), make([]model.Client, 0, 600)
	for i := range 600 {
		mac := fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)
		macs = append(macs, `"`+mac+`"`)
		all = append(all, wireless(mac))
	}
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, clientConfig(t, "  MAX: 300\n  INCLUDE_MACS: ["+strings.Join(macs, ", ")+"]\n"))
		h.pollClients(t, all[:300]...)
		time.Sleep(time.Hour)
		h.pollClients(t, all[300:]...)
		time.Sleep(time.Hour)
		h.pollClients(t, all[300:]...)
		if got := len(h.broker.retainedClients("homeassistant/")); got != 600 {
			t.Errorf("%d of 600 included clients are announced", got)
		}
	})
}

// While the broker takes nothing, no client is given up; a client that
// returns before its removal is through has its entities again.
func TestFailedRemovalLeavesTheClientKnown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, clientConfig(t, "  MAX: 300\n"))
		all := make([]model.Client, 0, 601)
		for i := range 601 {
			all = append(all, wireless(fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)))
		}
		h.pollClients(t, all[:300]...)
		time.Sleep(time.Hour)
		h.pollClients(t, all[300:600]...)

		h.broker.mu.Lock()
		h.broker.fail = errors.New("the broker is away")
		h.broker.mu.Unlock()
		h.pollClients(t, all[301:]...)
		if _, known := h.c.clients[all[600].Key()]; known || len(h.c.clients) != 600 {
			t.Errorf("%d clients are known, the new one among them: %v", len(h.c.clients), known)
		}

		h.broker.mu.Lock()
		h.broker.fail = nil
		h.broker.mu.Unlock()
		h.pollClients(t, append(all[301:600:600], all[0])...)
		if got := h.broker.retainedClients("homeassistant/"); len(got) != 600 || !got[all[0].Key()] {
			t.Errorf("%d clients are announced, the returned one among them: %v", len(got), got[all[0].Key()])
		}
		h.pollClients(t, all[301:]...)
		if got := h.broker.retainedClients("homeassistant/"); len(got) != 600 || !got[all[600].Key()] || got[all[1].Key()] {
			t.Errorf("the new client did not replace the one away the longest: %d announced", len(got))
		}
	})
}

// A removal the broker did not take is completed by the next poll that
// reaches it, also when no further client needs the place.
func TestFailedRemovalIsCompletedByTheNextPoll(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, clientConfig(t, "  MAX: 300\n"))
		all := make([]model.Client, 0, 601)
		for i := range 601 {
			all = append(all, wireless(fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)))
		}
		h.pollClients(t, all[:300]...)
		time.Sleep(time.Hour)
		h.pollClients(t, all[300:600]...)

		h.broker.mu.Lock()
		h.broker.fail = errors.New("the broker is away")
		h.broker.mu.Unlock()
		h.pollClients(t, all[301:]...)
		h.broker.mu.Lock()
		h.broker.fail = nil
		h.broker.mu.Unlock()

		// The new client has left again: nobody asks for the place.
		h.pollClients(t, all[300:600]...)
		if _, known := h.c.clients[all[0].Key()]; known || len(h.c.clients) != 599 {
			t.Errorf("%d clients are known, the one being removed among them: %v", len(h.c.clients), known)
		}
		for _, prefix := range []string{"unifi/status/default/client/", "homeassistant/"} {
			if got := h.broker.retainedClients(prefix); len(got) != 599 || got[all[0].Key()] {
				t.Errorf("%s: %d clients are retained, the one being removed among them: %v", prefix, len(got), got[all[0].Key()])
			}
		}
	})
}
