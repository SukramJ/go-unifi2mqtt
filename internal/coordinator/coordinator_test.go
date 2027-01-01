// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mqtt "sukramj.dev/go-mqtt"

	"github.com/SukramJ/go-unifi2mqtt/internal/config"
	"github.com/SukramJ/go-unifi2mqtt/internal/model"
	"github.com/SukramJ/go-unifi2mqtt/internal/state"
	"github.com/SukramJ/go-unifi2mqtt/internal/unifi"
)

// --- test doubles ----------------------------------------------------

// fakeBroker records every publish so tests can assert on the resulting
// topic tree rather than on call sequences.
type fakeBroker struct {
	mu sync.Mutex
	// msgs is the full ordered history, including repeats.
	msgs []published
	// fail, when set, makes every publish fail.
	fail error
}

type published struct {
	topic   string
	payload string
	qos     mqtt.QoS
	retain  bool
}

func (b *fakeBroker) Publish(_ context.Context, topic string, payload []byte, qos mqtt.QoS, retain bool, _ ...mqtt.PublishOption) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail != nil {
		return b.fail
	}
	b.msgs = append(b.msgs, published{topic: topic, payload: string(payload), qos: qos, retain: retain})
	return nil
}

// latest returns the most recent payload for topic, with a status
// object unwrapped to its `val` in the plain spelling of spec §5.1 — a
// string without its quotes, anything else as its JSON — so a test
// reads "ONLINE" or "true" rather than the whole object. Every other
// payload, a discovery config above all, comes back as published.
func (b *fakeBroker) latest(topic string) (string, bool) {
	raw, ok := b.latestRaw(topic)
	if !ok {
		return "", false
	}
	return plainVal(raw), true
}

// latestRaw returns the most recent payload for topic, as published.
func (b *fakeBroker) latestRaw(topic string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range slices.Backward(b.msgs) {
		if b.msgs[i].topic == topic {
			return b.msgs[i].payload, true
		}
	}
	return "", false
}

// plainVal unwraps a `{"val","ts","lc"}` status object to its `val`'s
// plain spelling, and returns anything else unchanged.
func plainVal(payload string) string {
	var obj struct {
		Val json.RawMessage `json:"val"`
		TS  *int64          `json:"ts"`
		LC  *int64          `json:"lc"`
	}
	if !strings.HasPrefix(payload, "{") || json.Unmarshal([]byte(payload), &obj) != nil ||
		obj.Val == nil || obj.TS == nil || obj.LC == nil {
		return payload
	}
	var s string
	if json.Unmarshal(obj.Val, &s) == nil {
		return s
	}
	return string(obj.Val)
}

// count returns how often topic was published.
func (b *fakeBroker) count(topic string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	var n int
	for _, m := range b.msgs {
		if m.topic == topic {
			n++
		}
	}
	return n
}

func (b *fakeBroker) total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.msgs)
}

func (b *fakeBroker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.msgs = nil
}

// topicsWithPrefix returns the distinct topics published under prefix.
func (b *fakeBroker) topicsWithPrefix(prefix string) map[string]bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]bool{}
	for _, m := range b.msgs {
		if strings.HasPrefix(m.topic, prefix) {
			out[m.topic] = true
		}
	}
	return out
}

// fakeSource is a stub console. Each field can be swapped per test.
type fakeSource struct {
	mu sync.Mutex

	devices  []model.Device
	details  []model.Device
	networks []model.Network
	wlans    []model.WLAN
	clients  []model.Client
	stats    map[string]model.DeviceStats

	health    model.Health
	healthErr error

	clientsErr  error
	devicesErr  error
	detailsErr  error
	statsErr    error
	actuatorErr error

	actuators []actuatorCall
	// actuatorCh, when set, receives each call so a test can wait for
	// the asynchronous command loop without sleeping.
	actuatorCh chan actuatorCall

	// calls counts requests per method for cadence assertions.
	calls map[string]int
}

func newFakeSource() *fakeSource {
	return &fakeSource{
		stats: map[string]model.DeviceStats{},
		calls: map[string]int{},
	}
}

func (s *fakeSource) note(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls[name]++
}

func (s *fakeSource) callCount(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func (s *fakeSource) Info(context.Context) (model.ControllerInfo, error) {
	s.note("Info")
	return model.ControllerInfo{ApplicationVersion: "10.5.67"}, nil
}

func (s *fakeSource) Devices(context.Context, string) ([]model.Device, error) {
	s.note("Devices")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.devicesErr != nil {
		return nil, s.devicesErr
	}
	return append([]model.Device(nil), s.devices...), nil
}

func (s *fakeSource) DevicesWithDetails(context.Context, string) ([]model.Device, error) {
	s.note("DevicesWithDetails")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.detailsErr != nil {
		return nil, s.detailsErr
	}
	return append([]model.Device(nil), s.details...), nil
}

func (s *fakeSource) DeviceStats(_ context.Context, _, deviceID string) (model.DeviceStats, error) {
	s.note("DeviceStats")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statsErr != nil {
		return model.DeviceStats{}, s.statsErr
	}
	return s.stats[deviceID], nil
}

func (s *fakeSource) Networks(context.Context, string) ([]model.Network, error) {
	s.note("Networks")
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Network(nil), s.networks...), nil
}

func (s *fakeSource) WLANs(context.Context, string) ([]model.WLAN, error) {
	s.note("WLANs")
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.WLAN(nil), s.wlans...), nil
}

// actuatorCall records one write-back so tests can assert on what
// actually reached the console.
type actuatorCall struct {
	kind    string
	id      string
	mac     model.MAC
	portIdx int
	on      bool
	minutes int
}

func (s *fakeSource) RestartDevice(_ context.Context, _, deviceID string) error {
	s.note("RestartDevice")
	return s.recordActuator(actuatorCall{kind: "restart", id: deviceID})
}

func (s *fakeSource) PowerCyclePort(_ context.Context, _, deviceID string, portIdx int) error {
	s.note("PowerCyclePort")
	return s.recordActuator(actuatorCall{kind: "power_cycle", id: deviceID, portIdx: portIdx})
}

func (s *fakeSource) AuthorizeGuest(_ context.Context, _, clientID string, minutes int) error {
	s.note("AuthorizeGuest")
	return s.recordActuator(actuatorCall{kind: "authorize", id: clientID, minutes: minutes})
}

func (s *fakeSource) SetLocate(_ context.Context, _ string, mac model.MAC, on bool) error {
	s.note("SetLocate")
	return s.recordActuator(actuatorCall{kind: "locate", mac: mac, on: on})
}

func (s *fakeSource) SetClientBlocked(_ context.Context, _ string, mac model.MAC, blocked bool) error {
	s.note("SetClientBlocked")
	return s.recordActuator(actuatorCall{kind: "block", mac: mac, on: blocked})
}

func (s *fakeSource) SetWLANEnabled(_ context.Context, _, wlanID string, enabled bool) error {
	s.note("SetWLANEnabled")
	return s.recordActuator(actuatorCall{kind: "wlan", id: wlanID, on: enabled})
}

func (s *fakeSource) recordActuator(c actuatorCall) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actuatorErr != nil {
		return s.actuatorErr
	}
	s.actuators = append(s.actuators, c)
	if s.actuatorCh != nil {
		select {
		case s.actuatorCh <- c:
		default:
		}
	}
	return nil
}

func (s *fakeSource) Health(context.Context, string) (model.Health, error) {
	s.note("Health")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.healthErr != nil {
		return model.Health{}, s.healthErr
	}
	return s.health, nil
}

func (s *fakeSource) Clients(context.Context, string) ([]model.Client, error) {
	s.note("Clients")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clientsErr != nil {
		return nil, s.clientsErr
	}
	return append([]model.Client(nil), s.clients...), nil
}

// --- fixtures --------------------------------------------------------

var (
	gwMAC = model.MustParseMAC("00:00:5e:00:53:01")
	swMAC = model.MustParseMAC("00:00:5e:00:53:02")
	apMAC = model.MustParseMAC("00:00:5e:00:53:03")
)

func testConfig() *config.Config {
	cfg, err := config.Load(strings.NewReader(`
HOST: 192.0.2.1
API_KEY: k
MQTT_SERVER: broker
MQTT_TOPIC: unifi
`), config.MapEnv{})
	if err != nil {
		panic(err)
	}
	return cfg
}

// testClock pins the status objects' `ts`, so a published payload is
// the same bytes on every run.
func testClock() time.Time { return time.UnixMilli(1_760_000_000_000) }

func testSite() model.Site {
	return model.Site{ID: "site-uuid", Name: "Default", Internal: "default"}
}

func sampleDevices() []model.Device {
	return []model.Device{
		{
			MAC: gwMAC, ID: "id-gw", Name: "Gateway", Model: "UCG-Ultra",
			Type: model.DeviceGateway, State: model.DeviceOnline,
			IP: netip.MustParseAddr("192.0.2.1"), Supported: true,
			Firmware: "4.3.6",
		},
		{
			MAC: swMAC, ID: "id-sw", Name: "Switch", Model: "USW-Pro-24-PoE",
			Type: model.DeviceSwitch, State: model.DeviceOnline,
			IP: netip.MustParseAddr("192.0.2.2"), Supported: true,
			Firmware: "7.0.25", UpdateAvail: true,
		},
		{
			MAC: apMAC, ID: "id-ap", Name: "AP", Model: "U6-Pro",
			Type: model.DeviceAccessPoint, State: model.DeviceOffline,
			Supported: true, Firmware: "6.6.55",
		},
	}
}

// sampleDetails adds what only the detail endpoint carries.
func sampleDetails() []model.Device {
	d := sampleDevices()
	d[1].UplinkID = "id-gw"
	d[1].UplinkMAC = gwMAC
	d[1].Ports = []model.Port{
		{
			Idx: 1, State: model.PortUp, Connector: "RJ45", SpeedMbps: 1000, MaxSpeedMbps: 1000,
			PoE: &model.PoEState{Enabled: true, Standard: "802.3at", Type: 2, State: "UP"},
		},
		{Idx: 25, State: model.PortUp, Connector: "SFPPLUS", SpeedMbps: 10000, MaxSpeedMbps: 10000},
	}
	d[2].UplinkID = "id-sw"
	d[2].UplinkMAC = swMAC
	d[2].Radios = []model.Radio{
		{FrequencyGHz: 2.4, Channel: 6, ChannelWidth: 20, Standard: "802.11ax"},
		{FrequencyGHz: 5, Channel: 36, ChannelWidth: 80, Standard: "802.11ax"},
	}
	return d
}

type harness struct {
	c      *Coordinator
	broker *fakeBroker
	src    *fakeSource
}

func newHarness(t *testing.T, cfg *config.Config) *harness {
	t.Helper()
	return newHarnessWith(t, cfg, nil)
}

func newHarnessWith(t *testing.T, cfg *config.Config, caps Capabilities) *harness {
	t.Helper()
	return newHarnessLogging(t, cfg, caps, slog.New(slog.DiscardHandler))
}

// newHarnessLogging is newHarnessWith with the daemon's logger under
// the test's control, for the assertions whose subject is the log line
// itself rather than a published message.
func newHarnessLogging(t *testing.T, cfg *config.Config, caps Capabilities, log *slog.Logger) *harness {
	t.Helper()
	if cfg == nil {
		cfg = testConfig()
	}

	src := newFakeSource()
	src.devices = sampleDevices()
	src.details = sampleDetails()
	src.wlans = []model.WLAN{
		{ID: "wlan-1", Name: "HomeNet", Enabled: true},
		{ID: "wlan-2", Name: "IoT", Enabled: false},
	}
	src.networks = []model.Network{
		{
			ID: "net-1", Name: "LAN", VLAN: 1, Enabled: true, Default: true,
			Subnets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		},
	}
	src.stats["id-gw"] = model.DeviceStats{
		Uptime: 864000 * time.Second, CPUPct: 12.5, MemoryPct: 48,
		UplinkTxBps: 1048576, UplinkRxBps: 2097152,
	}
	src.stats["id-sw"] = model.DeviceStats{
		Uptime: 3600 * time.Second, CPUPct: 5, MemoryPct: 30,
		RadioTxRetry: map[float64]float64{5: 1.2},
	}

	broker := &fakeBroker{}

	c := New(Deps{
		Cfg:          cfg,
		Site:         testSite(),
		Source:       src,
		MQTT:         broker,
		Capabilities: caps,
		Info:         model.ControllerInfo{ApplicationVersion: "10.5.67"},
		Logger:       log,
		Clock:        testClock,
	})
	return &harness{c: c, broker: broker, src: src}
}

// --- tests -----------------------------------------------------------

func TestPublishesDeviceTopics(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}

	want := map[string]string{
		"unifi/status/default/device/00005e005302/state":            "ONLINE",
		"unifi/status/default/device/00005e005302/firmware":         "7.0.25",
		"unifi/status/default/device/00005e005302/update_available": "true",
		"unifi/status/default/device/00005e005301/update_available": "false",
		// Reachability as its own boolean item, for availability.
		"unifi/status/default/device/00005e005302/online": "true",
		"unifi/status/default/device/00005e005303/online": "false",
		"unifi/status/default/device/00005e005303/state":  "OFFLINE",
		// Ports and radios come from the static loop's snapshot, merged
		// into the fast loop's publish.
		"unifi/status/default/device/00005e005302/port/1/state":      "UP",
		"unifi/status/default/device/00005e005302/port/1/speed":      "1000",
		"unifi/status/default/device/00005e005302/port/1/poe":        "true",
		"unifi/status/default/device/00005e005303/radio/2g4/channel": "6",
		"unifi/status/default/device/00005e005303/radio/5g/channel":  "36",
	}
	for topic, wantPayload := range want {
		got, ok := h.broker.latest(topic)
		if !ok {
			t.Errorf("topic %s was never published", topic)
			continue
		}
		if got != wantPayload {
			t.Errorf("%s = %q, want %q", topic, got, wantPayload)
		}
	}

	// An SFP+ port has no PoE hardware; publishing false there would
	// create a Home Assistant entity for a capability it lacks.
	if _, ok := h.broker.latest("unifi/status/default/device/00005e005302/port/25/poe"); ok {
		t.Error("a non-PoE port got a poe topic")
	}
}

func TestDeviceAttributes(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}

	raw, ok := h.broker.latest("unifi/status/default/device/00005e005302/attributes")
	if !ok {
		t.Fatal("no attributes topic")
	}
	var attrs map[string]any
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		t.Fatalf("attributes is not JSON: %v", err)
	}

	if got, want := attrs["model"], "USW-Pro-24-PoE"; got != want {
		t.Errorf("model = %v, want %v", got, want)
	}
	// The uplink MAC is what drives Home Assistant's via_device, so it
	// has to survive the merge from the static snapshot.
	if got, want := attrs["uplink_mac"], "00:00:5e:00:53:01"; got != want {
		t.Errorf("uplink_mac = %v, want %v", got, want)
	}
	if got, want := attrs["mac"], "00:00:5e:00:53:02"; got != want {
		t.Errorf("mac = %v, want %v", got, want)
	}

	// The gateway has no uplink; the field must be absent rather than
	// present and empty.
	raw, _ = h.broker.latest("unifi/status/default/device/00005e005301/attributes")
	if strings.Contains(raw, "uplink_mac") {
		t.Errorf("gateway attributes advertise an uplink: %s", raw)
	}
}

// Change detection is the difference between a quiet broker and one
// carrying hundreds of identical messages a minute.
func TestChangeDetectionSuppressesIdenticalPayloads(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	first := h.broker.total()
	if first == 0 {
		t.Fatal("nothing was published")
	}

	// Nothing changed on the console.
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if got := h.broker.total(); got != first {
		t.Errorf("second identical poll published %d more messages, want 0", got-first)
	}

	// One value changes: only that topic goes out.
	h.src.mu.Lock()
	h.src.devices[1].State = model.DeviceUpdating
	h.src.mu.Unlock()

	h.broker.reset()
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	// The state and the `online` item derived from it: nothing else.
	if got := h.broker.total(); got != 2 {
		t.Errorf("published %d messages for a single changed state, want 2", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005302/state"); got != "UPDATING" {
		t.Errorf("state = %q, want UPDATING", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005302/online"); got != "false" {
		t.Errorf("online = %q, want false", got)
	}
}

// 2.0 dropped the periodic forced republish: mqtt-smarthome §3.2 says
// an adapter MUST NOT republish unchanged state, and a subscriber that
// missed a message has the retained value and the replay on every
// broker reconnect. An unchanged poll an hour later sends nothing.
func TestNoPeriodicRepublish(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.c.refreshDevices(t.Context()); err != nil {
			t.Fatalf("refreshDevices: %v", err)
		}

		time.Sleep(time.Hour)
		h.broker.reset()
		if err := h.c.refreshDevices(t.Context()); err != nil {
			t.Fatalf("refreshDevices: %v", err)
		}
		if got := h.broker.total(); got != 0 {
			t.Errorf("an unchanged poll an hour later published %d messages, want 0", got)
		}
	})
}

// Every status item is the spec §5.2 object: `val` typed as what it is,
// `ts` the observation and `lc` the last change, in integer ms.
func TestStatusItemsAreStatusObjects(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if err := h.c.refreshDeviceStats(t.Context()); err != nil {
		t.Fatalf("refreshDeviceStats: %v", err)
	}

	ts := testClock().UnixMilli()
	for topic, want := range map[string]string{
		"unifi/status/default/device/00005e005302/state":            `{"val":"ONLINE","ts":%d,"lc":%d}`,
		"unifi/status/default/device/00005e005302/update_available": `{"val":true,"ts":%d,"lc":%d}`,
		"unifi/status/default/device/00005e005302/port/1/speed":     `{"val":1000,"ts":%d,"lc":%d}`,
		"unifi/status/default/device/00005e005301/cpu_utilization":  `{"val":12.5,"ts":%d,"lc":%d}`,
		"unifi/status/default/device/00005e005301/uptime":           `{"val":864000,"ts":%d,"lc":%d}`,
	} {
		got, ok := h.broker.latestRaw(topic)
		if !ok {
			t.Errorf("%s was never published", topic)
			continue
		}
		if want := fmt.Sprintf(want, ts, ts); got != want {
			t.Errorf("%s = %s, want %s", topic, got, want)
		}
	}

	raw, _ := h.broker.latestRaw("unifi/status/default/device/00005e005302/attributes")
	var attrs struct {
		Val map[string]any `json:"val"`
	}
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil || attrs.Val["model"] != "USW-Pro-24-PoE" {
		t.Errorf("attributes = %s, want the object as val", raw)
	}
}

func TestDeviceStatsSkipsOfflineDevices(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshDeviceStats(t.Context()); err != nil {
		t.Fatalf("refreshDeviceStats: %v", err)
	}

	// Two of the three sample devices are online. Statistics mean
	// nothing for a device that is offline, and publishing zeros would draw a CPU drop to 0 in Home Assistant
	// rather than a gap.
	if got, want := h.src.callCount("DeviceStats"), 2; got != want {
		t.Errorf("made %d statistics calls, want %d (offline devices skipped)", got, want)
	}
	if _, ok := h.broker.latest("unifi/status/default/device/00005e005303/cpu_utilization"); ok {
		t.Error("an offline device got CPU statistics published")
	}

	if got, _ := h.broker.latest("unifi/status/default/device/00005e005301/uptime"); got != "864000" {
		t.Errorf("uptime = %q, want 864000", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005301/cpu_utilization"); got != "12.5" {
		t.Errorf("cpu_utilization = %q, want 12.5", got)
	}
	// Radio retry rates are keyed by band, the only identifier the
	// statistics response carries.
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005302/radio/5g/tx_retries"); got != "1.2" {
		t.Errorf("tx_retries = %q, want 1.2", got)
	}
}

// The console reports values like 12.500000001; formatting with %v
// would make an identical reading look different every poll and defeat
// change detection entirely.
func TestPercentFormattingIsStable(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.src.stats["id-gw"] = model.DeviceStats{CPUPct: 12.500000001}
	if err := h.c.refreshDeviceStats(t.Context()); err != nil {
		t.Fatalf("refreshDeviceStats: %v", err)
	}
	h.src.stats["id-gw"] = model.DeviceStats{CPUPct: 12.499999999}

	h.broker.reset()
	if err := h.c.refreshDeviceStats(t.Context()); err != nil {
		t.Fatalf("refreshDeviceStats: %v", err)
	}
	if got, ok := h.broker.latest("unifi/status/default/device/00005e005301/cpu_utilization"); ok {
		t.Errorf("a jittering float republished as %q, want it suppressed", got)
	}
}

func TestWLANPublication(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshStatic(t.Context()); err != nil {
		t.Fatalf("refreshStatic: %v", err)
	}

	if got, _ := h.broker.latest("unifi/status/default/wlan/wlan-1/enabled"); got != "true" {
		t.Errorf("wlan-1 enabled = %q, want true", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/wlan/wlan-2/enabled"); got != "false" {
		t.Errorf("wlan-2 enabled = %q, want false", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/wlan/wlan-1/name"); got != "HomeNet" {
		t.Errorf("wlan-1 name = %q, want HomeNet", got)
	}
}

// A device that disappears must lose its change-detection memory, or it
// would come back silent: every value would compare equal to what was
// remembered and nothing would be republished.
func TestRemovedDeviceForgetsItsTopics(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.c.refreshStatic(t.Context()); err != nil {
			t.Fatalf("refreshStatic: %v", err)
		}
		if err := h.c.refreshDevices(t.Context()); err != nil {
			t.Fatalf("refreshDevices: %v", err)
		}

		prefix := "unifi/status/default/device/00005e005303/"
		if len(h.c.pub.knownTopics()) == 0 {
			t.Fatal("nothing was remembered")
		}

		// The AP is removed from the site.
		h.src.mu.Lock()
		h.src.devices = h.src.devices[:2]
		h.src.mu.Unlock()

		h.pollDevicesUntilGone(t)
		for _, topic := range h.c.pub.knownTopics() {
			if strings.HasPrefix(topic, prefix) {
				t.Errorf("topic %s is still remembered after the device disappeared", topic)
			}
		}

		// It comes back: every value must be republished, not suppressed.
		h.src.mu.Lock()
		h.src.devices = sampleDevices()
		h.src.mu.Unlock()

		h.broker.reset()
		if err := h.c.refreshDevices(t.Context()); err != nil {
			t.Fatalf("refreshDevices: %v", err)
		}
		if got := h.broker.topicsWithPrefix(prefix); len(got) == 0 {
			t.Error("a returning device published nothing — its memory was not cleared")
		}
	})
}

// `<name>/connected` is 0 by the will and on a clean stop, 1 while the
// broker is up but the console is not known to answer, and 2 once the
// device poll succeeds (spec §3.1). It is retained, at QoS 1.
func TestAvailabilityLifecycle(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	topic := h.c.AvailabilityTopic()
	if got, want := topic, "unifi/connected"; got != want {
		t.Errorf("AvailabilityTopic() = %q, want %q", got, want)
	}
	will, err := h.c.Will()
	if err != nil || will.Topic != topic || string(will.Payload) != "0" || !will.Retain {
		t.Errorf("will = %+v (%v), want 0 retained on %s", will, err, topic)
	}

	h.c.OnConnect(t.Context())
	if got, _ := h.broker.latest(topic); got != "1" {
		t.Errorf("after connect = %q, want 1 — nothing has said the console answers yet", got)
	}
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if got, _ := h.broker.latest(topic); got != "2" {
		t.Errorf("after a device poll = %q, want 2", got)
	}
	// A clean DISCONNECT suppresses the broker-side will, so shutdown
	// has to publish 0 itself.
	h.c.AnnounceOffline(t.Context())
	if got, _ := h.broker.latest(topic); got != "0" {
		t.Errorf("after shutdown = %q, want 0", got)
	}

	// Retained and QoS 1: a subscriber connecting later has to learn
	// the bridge's state.
	h.broker.mu.Lock()
	defer h.broker.mu.Unlock()
	for _, m := range h.broker.msgs {
		if m.topic != topic {
			continue
		}
		if !m.retain {
			t.Error("connected was published without the retain flag")
		}
		if m.qos != mqtt.QoS1 {
			t.Errorf("connected QoS = %v, want 1", m.qos)
		}
	}
}

// 1 vs 2 follows the console: a failing device poll drops the bridge to
// 1 and a recovered one lifts it back to 2, each transition published
// once — and a reconnect, which rebuilds the runtime at 1, republishes
// the level the console is actually at.
func TestConnectedFollowsTheConsole(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	topic := h.c.AvailabilityTopic()
	h.c.OnConnect(t.Context())
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}

	h.src.mu.Lock()
	h.src.devicesErr = errors.New("connection refused")
	h.src.mu.Unlock()
	_ = h.c.refreshDevices(t.Context())
	_ = h.c.refreshDevices(t.Context())
	if got, _ := h.broker.latest(topic); got != "1" {
		t.Errorf("console down: connected = %q, want 1", got)
	}

	h.src.mu.Lock()
	h.src.devicesErr = nil
	h.src.mu.Unlock()
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if got, _ := h.broker.latest(topic); got != "2" {
		t.Errorf("console back: connected = %q, want 2", got)
	}
	// Connect 1, then 2, 1, 2 — the second failing poll is no transition.
	if got := h.broker.count(topic); got != 4 {
		t.Errorf("connected published %d times, want 4 (one per transition)", got)
	}

	h.broker.reset()
	h.c.OnConnect(t.Context())
	if got, _ := h.broker.latest(topic); got != "2" {
		t.Errorf("after a reconnect connected = %q, want the console's 2", got)
	}
}

// A reconnect may land on a broker that lost its retained store, or on
// a different broker entirely. Every status item is replayed on it,
// unchanged — original `ts` included — and the next unchanged poll then
// sends nothing.
func TestReconnectRepublishesEverything(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	status := h.broker.topicsWithPrefix("unifi/status/")
	if len(status) == 0 {
		t.Fatal("nothing was published")
	}
	before := map[string]string{}
	for topic := range status {
		before[topic], _ = h.broker.latestRaw(topic)
	}

	h.broker.reset()
	h.c.OnConnect(t.Context()) // simulates a reconnect
	for topic, want := range before {
		if got, ok := h.broker.latestRaw(topic); !ok || got != want {
			t.Errorf("%s after reconnect = %q (sent=%v), want the cached %q", topic, got, ok, want)
		}
	}

	h.broker.reset()
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if got := len(h.broker.topicsWithPrefix("unifi/status/")); got != 0 {
		t.Errorf("an unchanged poll after the replay sent %d status items, want 0", got)
	}
}

// `<name>/info` is spec §6's instance document, retained, carrying what
// 1.x put on `bridge/info` as project fields.
func TestInstanceInfo(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.c.OnConnect(t.Context())

	raw, ok := h.broker.latest("unifi/info")
	if !ok {
		t.Fatal("no info topic")
	}
	var info map[string]any
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		t.Fatalf("info is not JSON: %v", err)
	}
	for key, want := range map[string]any{
		// The Go project, never hobbyquaker's npm package unifi2mqtt.
		"name":                "go-unifi2mqtt",
		"spec":                "2.0",
		"maintenance":         true,
		"application_version": "10.5.67",
		"site":                "default",
		"site_id":             "site-uuid",
		"console_host":        "192.0.2.1",
	} {
		if got := info[key]; got != want {
			t.Errorf("info[%q] = %v, want %v", key, got, want)
		}
	}
	for _, key := range []string{"version", "go", "pid", "started"} {
		if _, ok := info[key]; !ok {
			t.Errorf("info carries no %q", key)
		}
	}
	if _, ok := h.broker.latest("unifi/bridge/info"); ok {
		t.Error("the 1.x bridge/info topic is still published")
	}
	// The API key must never reach a payload.
	if strings.Contains(raw, "\"k\"") {
		t.Errorf("info leaked a credential: %s", raw)
	}
}

// A console that stops answering one endpoint must not take the daemon
// down — that is what separates a transient failure from a fatal one.
func TestNonFatalErrorKeepsLoopAlive(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.src.devicesErr = errors.New("connection refused")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- h.c.loop(ctx, "devices", 10*time.Millisecond, h.c.refreshDevices)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Errorf("loop returned %v, want context.Canceled — a refused connection must not stop it", err)
	}
	if got := h.src.callCount("Devices"); got < 2 {
		t.Errorf("loop made %d attempts, want it to keep retrying", got)
	}
	// The failure should be visible on the bridge error item: a status
	// object, not retained — an error outliving its condition misleads.
	raw, ok := h.broker.latestRaw("unifi/status/bridge/error")
	if !ok {
		t.Fatal("a loop failure was not surfaced on the bridge error item")
	}
	var obj struct {
		Val struct {
			Loop  string `json:"loop"`
			Error string `json:"error"`
		} `json:"val"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil ||
		obj.Val.Loop != "devices" || obj.Val.Error != "connection refused" {
		t.Errorf("bridge error = %s", raw)
	}
	h.broker.mu.Lock()
	for _, m := range h.broker.msgs {
		if m.topic == "unifi/status/bridge/error" && (m.retain || m.qos != mqtt.QoS0) {
			t.Errorf("bridge error published retain=%v qos=%v, want a QoS 0 event", m.retain, m.qos)
		}
	}
	h.broker.mu.Unlock()
}

// set changes the stub console while the loops read it.
func (s *fakeSource) set(change func(s *fakeSource)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// startRun starts the daemon's loops in a synctest bubble and returns a
// function reporting whether Run has ended, and with what.
func startRun(t *testing.T, h *harness) (ended func() (error, bool)) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		synctest.Wait()
		h.c.Close()
	})
	synctest.Wait()
	return func() (error, bool) {
		select {
		case err := <-done:
			return err, true
		default:
			return nil, false
		}
	}
}

// A console that refuses the key or the permission while the daemon runs
// does not end it: the key may be about to be put back, the console in
// the middle of an update. The daemon says so on `connected` and carries
// on once it is let in again.
func TestRefusalWhileRunningDoesNotEndTheDaemon(t *testing.T) {
	t.Parallel()

	for name, refusal := range map[string]error{
		"unauthorized": unifi.ErrUnauthorized,
		"forbidden":    unifi.ErrForbidden,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, nil)
				ended := startRun(t, h)
				if got, _ := h.broker.latest("unifi/connected"); got != "2" {
					t.Fatalf("connected = %q after a good start, want 2", got)
				}

				h.src.set(func(s *fakeSource) { s.devicesErr, s.detailsErr, s.statsErr = refusal, refusal, refusal })
				time.Sleep(3 * time.Hour)
				synctest.Wait()
				if err, over := ended(); over {
					t.Fatalf("the daemon ended with %v", err)
				}
				if got, _ := h.broker.latest("unifi/connected"); got != "1" {
					t.Errorf("connected = %q while the console refuses, want 1", got)
				}

				h.src.set(func(s *fakeSource) { s.devicesErr, s.detailsErr, s.statsErr = nil, nil, nil })
				time.Sleep(15 * time.Minute)
				synctest.Wait()
				if got, _ := h.broker.latest("unifi/connected"); got != "2" {
					t.Errorf("connected = %q after the console lets the daemon in again, want 2", got)
				}
			})
		})
	}
}

// A refusal of the classic account takes site health away and nothing
// else.
func TestClassicRefusalOnlyTakesSiteHealth(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, healthConfig(t))
		h.src.set(func(s *fakeSource) { s.healthErr = unifi.ErrForbidden })
		ended := startRun(t, h)
		time.Sleep(time.Hour)
		synctest.Wait()
		if err, over := ended(); over {
			t.Fatalf("the daemon ended with %v", err)
		}
		if got, _ := h.broker.latest("unifi/connected"); got != "2" {
			t.Errorf("connected = %q, want 2: the console itself answers", got)
		}
	})
}

// A wrong key at startup is a mistake somebody is looking at right now:
// the daemon ends with the reason instead of running without data.
func TestRefusalAtStartupEndsTheDaemon(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	defer h.c.Close()
	h.src.detailsErr = unifi.ErrUnauthorized
	if err := h.c.Run(t.Context()); !errors.Is(err, unifi.ErrUnauthorized) {
		t.Errorf("Run returned %v, want ErrUnauthorized", err)
	}
}

// A refused loop asks less and less often, and a command's nudge still
// gets an answer at once.
func TestRefusedLoopThinsOut(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := time.Now()
		var mu sync.Mutex
		var tries []time.Duration
		nudge := make(chan struct{}, 1)
		go func() {
			_ = h.c.loopWithNudge(ctx, "devices", time.Minute, nudge, func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				tries = append(tries, time.Since(start))
				if time.Since(start) >= time.Hour {
					return nil
				}
				return unifi.ErrUnauthorized
			})
		}()
		time.Sleep(50*time.Minute + time.Second)
		nudge <- struct{}{}
		time.Sleep(15*time.Minute + 30*time.Second)
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		minutes := make([]int, len(tries))
		for i, d := range tries {
			minutes[i] = int(d.Minutes())
		}
		// The nudge at 50 starts the longest pause anew; at 65 the console
		// answers.
		want := []int{0, 1, 3, 7, 15, 30, 45, 50, 65}
		if !slices.Equal(minutes, want) {
			t.Errorf("tried at minutes %v, want %v", minutes, want)
		}
	})
}

// gainedCaps is a capability set a test can change while loops read it.
type gainedCaps struct {
	mu   sync.Mutex
	live map[unifi.Capability]bool
}

func (g *gainedCaps) Has(c unifi.Capability) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.live[c]
}

func (g *gainedCaps) set(live bool, caps ...unifi.Capability) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.live == nil {
		g.live = map[unifi.Capability]bool{}
	}
	for _, c := range caps {
		g.live[c] = live
	}
}

// When the classic layer comes up only after the start, the entities that
// need it are announced then, not after the next restart, and the web UI
// shows the capability as available.
func TestCapabilityGainedLaterAnnouncesItsEntities(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		cfg := clientConfig(t, `
CLASSIC_ENABLE: true
CLASSIC_USERNAME: admin
CLASSIC_PASSWORD: pw
CONTROLS:
  ENABLE: true
  DEVICE_LOCATE: true
  CLIENT_BLOCK: true
  WLAN_ENABLE: true
`)
		caps := &gainedCaps{}
		h := newHarnessWith(t, cfg, caps)
		h.c.store = state.New(time.Now())
		withClients(t, h)
		h.src.set(func(s *fakeSource) { s.healthErr = unifi.ErrCapabilityUnavailable })
		startRun(t, h)

		classicOnly := []string{
			"homeassistant/switch/unifi_00005e005302/locate/config",
			"homeassistant/switch/unifi_client_00005e005310/blocked/config",
			"homeassistant/switch/unifi_site_default/wlan_wlan-1/config",
		}
		for _, topic := range classicOnly {
			if n := h.broker.count(topic); n != 0 {
				t.Errorf("%s announced without the classic layer", topic)
			}
		}

		caps.set(true, unifi.CapHealth, unifi.CapClientDetails, unifi.CapPortPower,
			unifi.CapClientBlock, unifi.CapDeviceLocate, unifi.CapWLANToggle)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		for _, topic := range classicOnly {
			if n := h.broker.count(topic); n != 1 {
				t.Errorf("%s announced %d times after the classic layer came up, want 1", topic, n)
			}
		}
		if !h.c.store.Snapshot().Capabilities[string(unifi.CapDeviceLocate)] {
			t.Error("the web UI still shows device_locate as unavailable")
		}
	})
}

// A login refused while the daemon runs takes every classic capability
// away for hours. The switches already announced stay in Home Assistant:
// removed, they would drop out of every automation that names them.
func TestLostCapabilityKeepsItsEntities(t *testing.T) {
	t.Parallel()

	cfg := clientConfig(t, `
CLASSIC_ENABLE: true
CLASSIC_USERNAME: admin
CLASSIC_PASSWORD: pw
CONTROLS:
  ENABLE: true
  DEVICE_LOCATE: true
`)
	caps := &gainedCaps{}
	caps.set(true, unifi.CapPortPower, unifi.CapDeviceLocate)
	h := newHarnessWith(t, cfg, caps)
	topic := "homeassistant/switch/unifi_00005e005302/locate/config"
	for _, live := range []bool{true, false} {
		caps.set(live, unifi.CapPortPower, unifi.CapDeviceLocate)
		if err := h.c.refreshStatic(t.Context()); err != nil {
			t.Fatalf("refreshStatic: %v", err)
		}
		if got, ok := h.broker.latest(topic); !ok || got == "" {
			t.Errorf("live=%v: the locate switch is not announced (present=%v)", live, ok)
		}
	}
}

// While the classic read is down there is no blocked flag, no signal and
// no LED state to report: the last known values stay what they are or
// go, but none is made up.
func TestNoValuesAreInventedWhileDegraded(t *testing.T) {
	t.Parallel()

	cfg := clientConfig(t, `  SIGNAL_SENSOR: true
CLASSIC_ENABLE: true
CLASSIC_USERNAME: admin
CLASSIC_PASSWORD: pw
CONTROLS:
  ENABLE: true
  DEVICE_LOCATE: true
  CLIENT_BLOCK: true
`)
	caps := &gainedCaps{}
	caps.set(true, unifi.CapClientDetails, unifi.CapPortPower, unifi.CapClientBlock, unifi.CapDeviceLocate)
	h := newHarnessWith(t, cfg, caps)
	h.src.details[1].Locating = true
	cl := model.Client{
		MAC: model.MustParseMAC("00:00:5e:00:53:10"), Name: "Phone",
		Type: model.ClientWireless, Blocked: true, SignalDBm: -52,
	}
	h.src.clients = []model.Client{cl}
	poll := func() {
		t.Helper()
		if err := h.c.refreshStatic(t.Context()); err != nil {
			t.Fatalf("refreshStatic: %v", err)
		}
		if err := h.c.refreshClients(t.Context()); err != nil {
			t.Fatalf("refreshClients: %v", err)
		}
	}
	poll()

	// What the facade hands out while both reads fail.
	caps.set(false, unifi.CapClientDetails, unifi.CapPortPower)
	h.src.details[1].Locating = false
	h.src.clients[0].Blocked, h.src.clients[0].SignalDBm = false, 0
	poll()

	for topic, want := range map[string]string{
		"unifi/status/default/device/00005e005302/locate":  "true",
		"unifi/status/default/client/00005e005310/blocked": "true",
		"unifi/status/default/client/00005e005310/signal":  "",
	} {
		if got, ok := h.broker.latest(topic); !ok || got != want {
			t.Errorf("%s = %q (present=%v), want %q", topic, got, ok, want)
		}
	}
}

// A port that stops delivering power loses its wattage: the retained
// value would otherwise claim the old draw forever.
func TestPoEPowerIsClearedWhenThePortStopsDelivering(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	topic := "unifi/status/default/device/00005e005302/port/1/poe/power_w"
	port := &model.Port{Idx: 1, State: model.PortUp, PoE: &model.PoEState{Enabled: true, PowerW: 7.4}}
	publish := func() {
		t.Helper()
		if err := h.c.publishPort(t.Context(), swMAC, port); err != nil {
			t.Fatalf("publishPort: %v", err)
		}
	}
	publish()
	if got, _ := h.broker.latest(topic); got != "7.4" {
		t.Fatalf("power = %q, want 7.4", got)
	}

	port.PoE.PowerW = 0
	publish()
	publish()
	if got, _ := h.broker.latest(topic); got != "" {
		t.Errorf("power = %q on a port that delivers nothing, want the item cleared", got)
	}
	if got := h.broker.count(topic); got != 2 {
		t.Errorf("%d publishes, want 2: the value, and clearing it once", got)
	}
}

// A broker outage must not abort a poll: the next cycle republishes.
func TestPublishFailureDoesNotAbortPoll(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.broker.fail = errors.New("broker unreachable")

	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Errorf("refreshDevices returned %v, want nil — a broker outage is not a poll failure", err)
	}

	// Once the broker returns, the values must go out — the failed
	// publishes must not have been recorded as sent.
	h.broker.fail = nil
	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	if got, ok := h.broker.latest("unifi/status/default/device/00005e005302/state"); !ok || got != "ONLINE" {
		t.Errorf("state after broker recovery = %q (present=%v), want ONLINE", got, ok)
	}
}

// A device without a MAC has no stable topic to publish under. It must
// be skipped, not published under an empty segment.
func TestDeviceWithoutMACIsSkipped(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.src.devices = []model.Device{{ID: "id-x", Name: "Broken", State: model.DeviceOnline}}

	if err := h.c.refreshDevices(t.Context()); err != nil {
		t.Fatalf("refreshDevices: %v", err)
	}
	for _, topic := range h.c.pub.knownTopics() {
		if strings.Contains(topic, "device//") {
			t.Errorf("published under an empty MAC segment: %s", topic)
		}
	}
	if got := h.broker.topicsWithPrefix("unifi/status/"); len(got) != 0 {
		t.Errorf("published %v for a device with no MAC, want nothing", got)
	}
}

func TestRunPrimesStaticBeforePolling(t *testing.T) {
	t.Parallel()

	cfg := testConfig()
	cfg.RefreshDevices = 3600
	cfg.RefreshStatic = 3600
	h := newHarness(t, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if err := h.c.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The very first device publish must already carry ports and radios,
	// otherwise Home Assistant briefly sees a flat topology and creates
	// entities for it.
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005302/port/1/state"); got != "UP" {
		t.Errorf("port state = %q, want UP — static data was not primed before the first poll", got)
	}
	if got, _ := h.broker.latest("unifi/status/default/device/00005e005302/attributes"); !strings.Contains(got, "uplink_mac") {
		t.Error("first device publish carried no uplink — static data was not primed")
	}
}

// Regression: the MQTT lifecycle calls its connect hook from inside
// Start(), so a hook that publishes runs before any code written after
// Start() does. Wiring the publisher afterwards must not panic here and
// take the whole daemon down on the first successful broker connect.
func TestOnConnectWithoutPublisherDoesNotPanic(t *testing.T) {
	t.Parallel()

	c := New(Deps{
		Cfg:    testConfig(),
		Site:   testSite(),
		Source: newFakeSource(),
		// MQTT deliberately unset.
		Logger: slog.New(slog.DiscardHandler),
	})

	// Must log and carry on rather than dereference a nil publisher.
	c.OnConnect(t.Context())
	c.AnnounceOffline(t.Context())

	if err := c.refreshDevices(t.Context()); err != nil {
		t.Errorf("refreshDevices returned %v, want nil", err)
	}
}

func TestPublishWithoutPublisherReportsAnError(t *testing.T) {
	t.Parallel()

	p := newPublisher(nil, nil, nil, slog.New(slog.DiscardHandler))
	if err := p.publish(t.Context(), "a", "v"); !errors.Is(err, ErrNoPublisher) {
		t.Errorf("publish error = %v, want ErrNoPublisher", err)
	}
	if err := p.publish(t.Context(), "a", nil); !errors.Is(err, ErrNoPublisher) {
		t.Errorf("publish of an empty value error = %v, want ErrNoPublisher", err)
	}
}

// SetPublisher has to take effect for subsequent publishes — that is
// the whole point of the two-step wiring.
func TestSetPublisherTakesEffect(t *testing.T) {
	t.Parallel()

	broker := &fakeBroker{}
	c := New(Deps{
		Cfg:    testConfig(),
		Site:   testSite(),
		Source: newFakeSource(),
		Logger: slog.New(slog.DiscardHandler),
	})
	c.SetPublisher(broker)

	c.OnConnect(t.Context())
	if got, _ := broker.latest("unifi/connected"); got != "1" {
		t.Errorf("connected = %q, want 1 after SetPublisher", got)
	}
}
