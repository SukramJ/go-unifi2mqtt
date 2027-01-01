// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"bytes"
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	hapub "sukramj.dev/go-hamqtt/publisher"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/state"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// outage is a bridge on a broker that keeps what is retained, and can be
// taken away.
type outage struct {
	*harness
	b     *retainedBroker
	store *state.Store
}

func newOutage(t *testing.T, cfg *config.Config, caps Capabilities, retained map[string][]byte) *outage {
	t.Helper()
	h := newHarnessWith(t, cfg, caps)
	b := newRetainedBroker(retained)
	store := state.New(time.Now())
	h.c = New(Deps{
		Cfg: cfg, Site: testSite(), Source: h.src, MQTT: b, Subscriber: b, Capabilities: caps,
		Store: store, Logger: slog.New(slog.DiscardHandler),
	})
	return &outage{harness: h, b: b, store: store}
}

// away takes the broker away, or brings it back as it was.
func (o *outage) away(down bool) {
	o.b.mu.Lock()
	defer o.b.mu.Unlock()
	o.b.fail, o.b.failSub = nil, nil
	if down {
		o.b.fail = func(string) error { return errBroker }
		o.b.failSub = o.b.fail
	}
}

// val is what the broker holds on topic, without the status object around it.
func (o *outage) val(topic string) string {
	return plainVal(string(o.b.snapshot()[topic]))
}

func (o *outage) want(t *testing.T, when string, want map[string]string) {
	t.Helper()
	for topic, v := range want {
		if got := o.val(topic); got != v {
			t.Errorf("%s: %s = %q, want %q", when, topic, got, v)
		}
	}
}

// pass lets the running daemon go on for d.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func status(val string) []byte { return []byte(`{"val":` + val + `,"ts":1,"lc":1}`) }

const (
	phoneTopic = "unifi/status/default/client/00005e005310/"
	tvTopic    = "unifi/status/default/client/00005e005319/"
)

// Somebody leaves while the bridge is stopped. Nobody but the next run can
// say so. Bite: do not take over what the broker holds.
func TestClientThatLeftWhileTheBridgeWasStopped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		attrs := []byte(`{"val":{"name":"TV","type":"WIRELESS","guest":false},"ts":1,"lc":1}`)
		o := newOutage(t, clientConfig(t, ""), nil, map[string][]byte{
			phoneTopic + "state":   status(`"home"`), // listed after the restart
			phoneTopic + "online":  status(`true`),
			tvTopic + "state":      status(`"home"`), // gone meanwhile
			tvTopic + "online":     status(`true`),
			tvTopic + "ip":         status(`"192.0.2.77"`),
			tvTopic + "attributes": attrs,
			// Of another site, and one that was away already.
			"unifi/status/garage/client/00005e005320/state":  status(`"home"`),
			"unifi/status/default/client/00005e005321/state": status(`"not_home"`),
		})
		withClients(t, o.harness)
		startRun(t, o.harness)
		pass(4 * time.Minute)
		o.want(t, "within the grace time", map[string]string{
			phoneTopic + "state": "home", tvTopic + "state": "home", tvTopic + "online": "true",
		})
		pass(3 * time.Minute)
		o.want(t, "after the grace time", map[string]string{
			phoneTopic + "state": "home", phoneTopic + "online": "true",
			tvTopic + "state": "not_home", tvTopic + "online": "false", tvTopic + "ip": "",
			"unifi/status/garage/client/00005e005320/state":  "home",
			"unifi/status/default/client/00005e005321/state": "not_home",
		})
		if got := o.b.snapshot()[tvTopic+"attributes"]; !bytes.Equal(got, attrs) {
			t.Errorf("attributes = %s, want them as they were", got)
		}
	})
}

// A device is taken out while the bridge is stopped, another one while it runs.
// Both read offline; only the second loses its entities, because this run
// published them. Bite: look at the devices of this run alone.
func TestGoneDeviceReadsOffline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			old    = "unifi/status/default/device/00005e005330/"
			oldCfg = "homeassistant/sensor/unifi_00005e005330/state/config"
			ap     = "unifi/status/default/device/00005e005303/"
		)
		o := newOutage(t, hassConfig(t), nil, map[string][]byte{
			old + "online": status(`true`), old + "firmware": status(`"7.0.1"`), oldCfg: []byte(`{"unique_id":"unifi_00005e005330_state"}`),
			"unifi/status/garage/device/00005e005331/online": status(`true`),
		})
		o.src.set(func(s *fakeSource) { s.devices[2].State = model.DeviceOnline })
		startRun(t, o.harness)
		pass(time.Minute)
		o.want(t, "after one minute", map[string]string{old + "online": "true", ap + "online": "true"})
		o.away(true)
		o.src.set(func(s *fakeSource) { s.devices, s.details = s.devices[:2], s.details[:2] })
		pass(10 * time.Minute)
		o.away(false)
		o.c.OnConnect(t.Context())
		pass(2 * time.Minute)
		o.want(t, "after ten", map[string]string{
			old + "online": "false", old + "firmware": "7.0.1", ap + "online": "false",
			"unifi/status/garage/device/00005e005331/online": "true",
		})
		if len(o.configs("00005e005330")) != 1 || len(o.configs("00005e005303")) != 0 {
			t.Errorf("configs = %v and %v, want the first kept and the second removed", o.configs("00005e005330"), o.configs("00005e005303"))
		}
	})
}

// The connection is lost while the retained messages come in, so some are
// missing: the run looks again. Bite: take what has arrived.
func TestLeftoversAreReadAgainAfterALostConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const gone = "unifi/status/default/device/00005e005330/online"
		o := newOutage(t, hassConfig(t), nil, nil)
		startRun(t, o.harness)
		pass(time.Second)
		o.c.OnDisconnect()
		if err := o.b.Publish(t.Context(), gone, status(`true`), 0, true); err != nil {
			t.Fatal(err)
		}
		pass(time.Second)
		o.c.OnConnect(t.Context())
		pass(15 * time.Minute)
		o.want(t, "after a quarter of an hour", map[string]string{gone: "false"})
	})
}

// A client leaves while the broker is away. Bite: offer not_home once.
func TestClientThatLeftWhileTheBrokerWasAway(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, ""), nil, nil)
		withClients(t, o.harness)
		startRun(t, o.harness)
		o.src.set(func(s *fakeSource) { s.clients = s.clients[1:] })
		o.away(true)
		pass(10 * time.Minute)
		o.away(false)
		o.c.OnConnect(t.Context())
		pass(time.Minute)
		o.want(t, "after the reconnect", map[string]string{
			phoneTopic + "state": "not_home", phoneTopic + "online": "false", phoneTopic + "ip": "",
		})
	})
}

// The time in which nobody looked is no absence. Bite: leave lastSeen alone
// after failed polls.
func TestGraceTimeDoesNotRunWhileTheConsoleIsAway(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, ""), nil, nil)
		withClients(t, o.harness)
		startRun(t, o.harness)
		o.src.set(func(s *fakeSource) { s.clientsErr = errBroker })
		pass(20 * time.Minute)
		// The phone's access point is still starting.
		o.src.set(func(s *fakeSource) { s.clientsErr, s.clients = nil, s.clients[1:] })
		pass(4 * time.Minute)
		o.want(t, "4 min after the console is back", map[string]string{phoneTopic + "state": "home"})
		pass(2 * time.Minute)
		o.want(t, "after the grace time", map[string]string{phoneTopic + "state": "not_home"})
	})
}

const classicSSID = `  SSIDS: [HomeNet]
CLASSIC_ENABLE: true
CLASSIC_USERNAME: admin
CLASSIC_PASSWORD: pw
`

// Without the classic layer no client has an SSID. Who was let through by it
// stays; who is new waits. Bite: filter by the empty SSID.
func TestSSIDFilterOutlivesTheClassicLayer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		caps := &gainedCaps{}
		caps.set(true, unifi.CapClientDetails)
		o := newOutage(t, clientConfig(t, classicSSID), caps, nil)
		withClients(t, o.harness)
		o.src.set(func(s *fakeSource) { s.clients[0].SSID = "HomeNet" })
		startRun(t, o.harness)
		o.want(t, "with the classic layer", map[string]string{phoneTopic + "state": "home"})

		caps.set(false, unifi.CapClientDetails)
		o.src.set(func(s *fakeSource) {
			s.clients[0].SSID = ""
			s.clients = append(s.clients, model.Client{MAC: model.MustParseMAC("00:00:5e:00:53:19"), Name: "TV", Type: model.ClientWireless})
		})
		pass(20 * time.Minute)
		o.want(t, "without it", map[string]string{phoneTopic + "state": "home", tvTopic + "state": ""})
		if !strings.Contains(o.val(phoneTopic+"attributes"), `"ssid":"HomeNet"`) {
			t.Errorf("attributes = %s, want the last known SSID", o.val(phoneTopic+"attributes"))
		}
	})
}

// A network whose details could not be read keeps its subnets. Bite: replace
// the catalogue as it comes.
func TestNetworkWithoutDetailsKeepsItsSubnets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, "  VLANS: [1]\n"), nil, nil)
		withClients(t, o.harness)
		startRun(t, o.harness)
		o.src.set(func(s *fakeSource) {
			s.networks = []model.Network{{ID: "net-1", Name: "LAN", VLAN: 1, Enabled: true, DetailsMissing: true}}
		})
		pass(3 * time.Hour)
		o.want(t, "after a failed detail request", map[string]string{phoneTopic + "state": "home"})
	})
}

// A network that was never read completely leaves its clients unmapped until
// the next static poll, which must not be an hour away.
func TestNetworkNeverReadIsAskedForAgainSoon(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, "  VLANS: [1]\n"), nil, nil)
		withClients(t, o.harness)
		var whole []model.Network
		o.src.set(func(s *fakeSource) {
			whole = s.networks
			s.networks = []model.Network{{ID: "net-1", Name: "LAN", VLAN: 1, Enabled: true, DetailsMissing: true}}
		})
		startRun(t, o.harness)
		o.src.set(func(s *fakeSource) { s.networks = whole })
		pass(5 * time.Minute)
		o.want(t, "after 5 min", map[string]string{phoneTopic + "state": "home"})
	})
}

// The static poll fails just when a broker without its store is back. Bite:
// wait for the next tick, an hour away.
func TestFailedStaticPollIsRepeatedSoon(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := hassConfig(t)
		o := newOutage(t, cfg, nil, nil)
		startRun(t, o.harness)
		pass(time.Minute)
		o.src.set(func(s *fakeSource) { s.detailsErr = errBroker })
		o.c.nudge(o.c.nudgeStatic)
		pass(time.Second)
		before := o.src.callCount("DevicesWithDetails")
		o.src.set(func(s *fakeSource) { s.detailsErr = nil })
		pass(2 * time.Minute)
		if got := o.src.callCount("DevicesWithDetails") - before; got != 1 {
			t.Errorf("%d static polls in the 2 min after a failed one, want 1", got)
		}
		// A console that stays away is asked less and less often.
		o.src.set(func(s *fakeSource) { s.detailsErr = errBroker })
		o.c.nudge(o.c.nudgeStatic)
		pass(time.Second)
		before = o.src.callCount("DevicesWithDetails")
		pass(6 * time.Hour)
		if got := o.src.callCount("DevicesWithDetails") - before; got < 9 || got > 12 {
			t.Errorf("%d static polls in 6 h without the console, want 6 quick ones and then one an hour", got)
		}
	})
}

// gone returns what the broker still holds of discovery configs for an id.
func (o *outage) configs(id string) []string {
	var out []string
	for topic := range o.b.snapshot() {
		if strings.HasPrefix(topic, "homeassistant/") && strings.Contains(topic, id) {
			out = append(out, topic)
		}
	}
	return out
}

// A device and a port go while the broker is away. Bite: try each retraction
// once.
func TestRetractionIsMadeUpForAfterAnOutage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, hassConfig(t), nil, nil)
		startRun(t, o.harness)
		pass(time.Minute)
		if len(o.configs(apMAC.String())) == 0 || len(o.configs(swMAC.String()+"/port_25")) == 0 {
			t.Fatalf("no configs to begin with: %v", o.b.snapshot())
		}
		o.away(true)
		o.src.set(func(s *fakeSource) {
			s.devices = s.devices[:2]
			s.details = s.details[:2]
			s.details[1].Ports = s.details[1].Ports[:1]
		})
		o.c.nudge(o.c.nudgeStatic)
		pass(10 * time.Minute)
		o.away(false)
		o.c.OnConnect(t.Context())
		pass(time.Minute)
		if left := o.configs(apMAC.String()); len(left) != 0 {
			t.Errorf("configs of the removed device are still there: %v", left)
		}
		if left := o.configs(swMAC.String() + "/port_25"); len(left) != 0 {
			t.Errorf("configs of the removed port are still there: %v", left)
		}
		if len(o.configs(swMAC.String()+"/port_1_")) == 0 {
			t.Error("the configs of the other port are gone as well")
		}
	})
}

// A device that comes back before its retraction got through keeps its
// entities.
func TestOpenRetractionEndsWhenTheDeviceIsBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, hassConfig(t), nil, nil)
		startRun(t, o.harness)
		pass(time.Minute)
		before := len(o.configs(apMAC.String()))
		o.away(true)
		o.src.set(func(s *fakeSource) { s.devices, s.details = s.devices[:2], s.details[:2] })
		pass(10 * time.Minute)
		o.src.set(func(s *fakeSource) { s.devices, s.details = sampleDevices(), sampleDetails() })
		pass(5 * time.Minute)
		o.away(false)
		o.c.OnConnect(t.Context())
		pass(5 * time.Minute)
		if got := len(o.configs(apMAC.String())); got != before || got == 0 {
			t.Errorf("%d configs of the device, want the %d from before", got, before)
		}
	})
}

// A broker that lost its store gets the entities of everybody, also of who is
// away. Bite: announce a client only when it is listed.
func TestBrokerWithoutItsStoreGetsAbsentClientsToo(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, ""), nil, nil)
		withClients(t, o.harness)
		startRun(t, o.harness)
		pass(time.Minute)
		before := len(o.configs("00005e005310"))
		if before == 0 {
			t.Fatal("the phone has no config to begin with")
		}
		o.src.set(func(s *fakeSource) { s.clients = s.clients[1:] })
		pass(10 * time.Minute)
		o.b.mu.Lock()
		clear(o.b.store)
		o.b.mu.Unlock()
		o.c.OnConnect(t.Context())
		pass(time.Minute)
		if got := len(o.configs("00005e005310")); got != before {
			t.Errorf("%d configs of the absent phone, want %d", got, before)
		}
		o.want(t, "on the empty broker", map[string]string{phoneTopic + "state": "not_home"})
	})
}

// A level the broker did not take is offered again. Bite: return when the
// level is the one decided before.
func TestConnectedIsSentAgainUntilTheBrokerTakesIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, testConfig(), nil, nil)
		refuse := func(down bool) {
			o.b.mu.Lock()
			defer o.b.mu.Unlock()
			o.b.fail = func(topic string) error {
				if down && topic == "unifi/connected" {
					return errBroker
				}
				return nil
			}
		}
		refuse(true)
		startRun(t, o.harness)
		pass(time.Minute)
		refuse(false)
		pass(2 * time.Minute)
		o.want(t, "after the start", map[string]string{"unifi/connected": "2"})

		refuse(true)
		o.b.mu.Lock()
		clear(o.b.store)
		o.b.mu.Unlock()
		o.c.OnConnect(t.Context())
		refuse(false)
		pass(2 * time.Minute)
		o.want(t, "after a reconnect", map[string]string{"unifi/connected": "2"})
	})
}

// A value that came and went during an outage must not come back with the
// broker. Bite: forget that the item was empty only after a publish that got
// through.
func TestValueThatCameAndWentDuringAnOutage(t *testing.T) {
	t.Parallel()
	b := newRetainedBroker(nil)
	p := newPublisher(b, nil, nil, slog.New(slog.DiscardHandler))
	ctx := t.Context()
	_ = p.publish(ctx, "a", nil)
	b.fail = func(string) error { return errBroker }
	_ = p.publish(ctx, "a", 5)
	_ = p.publish(ctx, "a", nil)
	b.fail = nil
	if _, err := p.republish(ctx); err != nil {
		t.Fatal(err)
	}
	if got, ok := b.snapshot()["a"]; ok {
		t.Errorf("a = %s after the reconnect, want nothing", got)
	}
}

// The classic layer stays away: site health must not read as live for ever.
// Bite: keep the last values.
func TestSiteHealthIsClearedWithoutTheClassicLayer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig()
		cfg.ClassicEnable = true
		const wan = "unifi/status/default/health/wan/state"
		// What an earlier run left counts as well.
		o := newOutage(t, cfg, &gainedCaps{}, map[string][]byte{wan: status(`"ok"`)})
		o.src.set(func(s *fakeSource) { s.healthErr = unifi.ErrCapabilityUnavailable })
		startRun(t, o.harness)
		pass(9 * time.Minute)
		o.want(t, "9 min without it", map[string]string{wan: "ok"})
		pass(3 * time.Minute)
		o.want(t, "12 min without it", map[string]string{wan: ""})

		o.src.set(func(s *fakeSource) {
			s.healthErr, s.health = nil, model.Health{WAN: model.SubsystemHealth{Status: "ok"}, WANIP: netip.MustParseAddr("192.0.2.9")}
		})
		pass(2 * time.Minute)
		o.want(t, "with it again", map[string]string{wan: "ok", "unifi/status/default/health/wan/ip": "192.0.2.9"})
		if o.store.Snapshot().Health == nil {
			t.Error("the page has no health although the console reports it")
		}

		o.src.set(func(s *fakeSource) { s.healthErr = unifi.ErrCapabilityUnavailable })
		pass(12 * time.Minute)
		for topic, payload := range o.b.snapshot() {
			if strings.HasPrefix(topic, "unifi/status/default/health/") {
				t.Errorf("%s = %s, want it cleared", topic, payload)
			}
		}
		if o.store.Snapshot().Health != nil {
			t.Error("the page still shows the health of 12 min ago")
		}
	})
}

// An SSID that was deleted goes, as a device does: not after one poll and
// never because of an empty list. Bite: only add to the catalogue.
func TestDeletedSSIDIsRemoved(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := hassConfig(t)
		cfg.ClassicEnable = true
		cfg.Controls.Enable, cfg.Controls.WLANEnable = true, true
		caps := &gainedCaps{}
		caps.set(true, unifi.CapWLANToggle)
		o := newOutage(t, cfg, caps, nil)
		startRun(t, o.harness)
		const two = "unifi/status/default/wlan/wlan-2/"
		o.want(t, "at the start", map[string]string{two + "enabled": "false", two + "name": "IoT"})
		if len(o.configs("wlan-2")) == 0 {
			t.Fatalf("no switch for wlan-2: %v", o.b.snapshot())
		}

		var all []model.WLAN
		o.src.set(func(s *fakeSource) { all, s.wlans = s.wlans, nil })
		pass(6 * time.Hour)
		o.want(t, "with empty lists", map[string]string{two + "name": "IoT"})

		o.src.set(func(s *fakeSource) { s.wlans = all[:1] })
		o.c.nudge(o.c.nudgeStatic)
		pass(time.Minute)
		o.want(t, "after one poll", map[string]string{two + "name": "IoT"})
		pass(4 * time.Hour)
		o.want(t, "after four", map[string]string{two + "enabled": "", two + "name": "", "unifi/status/default/wlan/wlan-1/name": "HomeNet"})
		if left := o.configs("wlan-2"); len(left) != 0 {
			t.Errorf("the switch of the deleted SSID is still there: %v", left)
		}
		if _, ok := o.c.wlanIDFor("wlan-2"); ok {
			t.Error("a command still finds the deleted SSID")
		}
	})
}

// The page shows who is away, and since when. Bite: drop everybody the last
// poll did not list.
func TestPageKeepsAbsentClients(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, clientConfig(t, ""), nil, nil)
		withClients(t, o.harness)
		startRun(t, o.harness)
		seen := time.Now()
		o.src.set(func(s *fakeSource) { s.clients = s.clients[1:] })
		pass(time.Minute)
		phone := func() *state.ClientView {
			for _, c := range o.store.Snapshot().Clients {
				if c.Name == "Phone" {
					return &c
				}
			}
			return nil
		}
		if c := phone(); c == nil || !c.Home {
			t.Errorf("after a missed poll the page has %+v, want the phone at home", c)
		}
		pass(10 * time.Minute)
		if c := phone(); c == nil || c.Home || !c.LastSeen.Equal(seen) {
			t.Errorf("after the grace time the page has %+v, want the phone away since %v", c, seen)
		}
	})
}

// A device that was adopted again has another id at the console, which a
// command needs. Bite: wait for the next static poll.
func TestNewDeviceIDIsReadSoon(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, testConfig(), nil, nil)
		startRun(t, o.harness)
		o.src.set(func(s *fakeSource) { s.devices[1].ID, s.details[1].ID = "id-new", "id-new" })
		pass(3 * time.Minute)
		if d, ok := o.c.deviceFor(swMAC); !ok || d.ID != "id-new" {
			t.Errorf("commands use id %q, want id-new", d.ID)
		}
	})
}

// The broker is not there, or refuses, when the bridge subscribes. Bite:
// subscribe once.
func TestSubscriptionsAreMadeUpFor(t *testing.T) {
	t.Parallel()
	for name, reconnect := range map[string]bool{"on the same connection": false, "on the next connection": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				cfg := hassConfig(t)
				cfg.Controls.Enable = true
				o := newOutage(t, cfg, nil, nil)
				o.away(true)
				startRun(t, o.harness)
				o.away(false)
				if reconnect {
					o.c.OnConnect(t.Context())
				}
				pass(time.Minute)
				want := append(o.c.commandFilters(), "homeassistant/status", "unifi/maintenance/set/#")
				o.b.mu.Lock()
				defer o.b.mu.Unlock()
				for _, f := range want {
					n := 0
					for _, s := range o.b.subs {
						if s.filter == f {
							n++
						}
					}
					if n != 1 {
						t.Errorf("%d subscriptions of %s, want 1", n, f)
					}
				}
			})
		})
	}
}

// What an option no longer publishes goes at the start. Bite: leave it.
func TestTopicsOfSwitchedOffOptionsAreCleared(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, testConfig(), nil, map[string][]byte{
			phoneTopic + "state":                                    status(`"home"`),
			phoneTopic + "attributes":                               status(`{"name":"Phone"}`),
			"unifi/status/default/health/wan/state":                 status(`"ok"`),
			"unifi/status/default/device/00005e005302/locate":       status(`true`),
			"unifi/status/garage/client/00005e005310/state":         status(`"home"`),
			"homeassistant/device_tracker/unifi_client_x/tr/config": []byte(`{"unique_id":"unifi_client_x"}`),
		})
		startRun(t, o.harness)
		pass(time.Minute)
		o.want(t, "after the start", map[string]string{
			phoneTopic + "state": "", phoneTopic + "attributes": "",
			"unifi/status/default/health/wan/state":           "",
			"unifi/status/default/device/00005e005302/locate": "",
			"unifi/status/default/device/00005e005302/state":  "ONLINE",
			"unifi/status/garage/client/00005e005310/state":   "home",
		})
		if len(o.configs("unifi_client_x")) != 1 {
			t.Error("a discovery config was cleared; nobody knows whose it is")
		}
	})
}

// A command that waited too long is not what somebody wants now.
func TestOldCommandIsNotCarriedOut(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		o := newOutage(t, testConfig(), nil, nil)
		o.c.cfg.Controls.Enable = true
		if err := o.c.refreshStatic(t.Context()); err != nil {
			t.Fatal(err)
		}
		restart := func() {
			o.c.onCommand(o.c.topics.deviceCommand(swMAC, cmdRestart), "PRESS", false, hapub.SetValue{Text: "PRESS"})
		}
		restart()
		time.Sleep(3 * time.Minute)
		restart()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _ = o.c.commandLoop(ctx) }()
		synctest.Wait()
		if got := o.src.callCount("RestartDevice"); got != 1 {
			t.Errorf("%d restarts, want only the one from just now", got)
		}
	})
}
