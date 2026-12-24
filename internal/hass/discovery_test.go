// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package hass

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"

	hatopic "sukramj.dev/go-hamqtt/topic"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// stubTopics mirrors the coordinator's layout closely enough to assert
// that discovery points at the topics it is given rather than at ones
// it rebuilt itself.
type stubTopics struct{}

func (stubTopics) DeviceTopic(mac model.MAC, key string) string {
	return "unifi/status/default/device/" + mac.String() + "/" + key
}

func (stubTopics) DeviceCommandTopic(mac model.MAC, key string) string {
	return "unifi/set/default/device/" + mac.String() + "/" + key
}

func (stubTopics) ClientTopic(key, valueKey string) string {
	return "unifi/status/default/client/" + key + "/" + valueKey
}

func (stubTopics) ClientCommandTopic(key, valueKey string) string {
	return "unifi/set/default/client/" + key + "/" + valueKey
}
func (stubTopics) HealthTopic(key string) string { return "unifi/status/default/health/" + key }
func (stubTopics) WLANTopic(id, key string) string {
	return "unifi/status/default/wlan/" + id + "/" + key
}

func (stubTopics) WLANCommandTopic(id, key string) string {
	return "unifi/set/default/wlan/" + id + "/" + key
}
func (stubTopics) AvailabilityTopic() string { return "unifi/connected" }

func (stubTopics) SmartHome() hatopic.SmartHome {
	l, _ := hatopic.NewSmartHome("unifi")
	return l
}

func newTestDiscovery(lang string) *Discovery {
	return New(Config{
		BaseTopic: "homeassistant", Topics: stubTopics{},
		Site: "default", SiteName: "Default", Language: lang,
	})
}

// TestSiteNameFallsBackToTheAddressingToken covers the one branch no
// scenario reaches.
//
// F14 made both the health plane and the SSID switches name the site
// after Site.Name. A console that reports no display name would then
// leave the device called "UniFi Site " — and the SSID switches, which
// used Site.Internal unconditionally before F14, would be the half that
// regressed. The fallback is what stops that, and without this test it
// would be an untested branch.
func TestSiteNameFallsBackToTheAddressingToken(t *testing.T) {
	t.Parallel()

	d := New(Config{
		BaseTopic: "homeassistant", Topics: stubTopics{},
		Site: "default", SiteName: "", Language: LangEN,
	})
	entries, err := d.Health()
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no health entries")
	}
	var body struct {
		Device struct {
			Name string `json:"name"`
		} `json:"device"`
	}
	if err := json.Unmarshal(entries[0].Payload, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := "UniFi Site default"; body.Device.Name != want {
		t.Errorf("device.name = %q, want %q", body.Device.Name, want)
	}
}

func testDevice() *model.Device {
	return &model.Device{
		MAC:       model.MustParseMAC("00:00:5e:00:53:02"),
		ID:        "id-sw",
		Name:      "Basement Switch",
		Model:     "USW Pro Max 16 PoE",
		Type:      model.DeviceSwitch,
		State:     model.DeviceOnline,
		Firmware:  "7.4.1",
		UplinkMAC: model.MustParseMAC("00:00:5e:00:53:01"),
		Ports: []model.Port{
			{Idx: 1, State: model.PortUp, SpeedMbps: 1000, PoE: &model.PoEState{Enabled: true}},
			{Idx: 2, State: model.PortDown},
		},
		Radios: []model.Radio{
			{FrequencyGHz: 5, Channel: 36},
		},
	}
}

// decode returns the entries keyed by config topic with their payloads
// unmarshalled.
func decode(t *testing.T, entries []Entry) map[string]map[string]any {
	t.Helper()
	out := make(map[string]map[string]any, len(entries))
	for _, e := range entries {
		var payload map[string]any
		if err := json.Unmarshal(e.Payload, &payload); err != nil {
			t.Fatalf("payload for %s is not JSON: %v", e.ConfigTopic, err)
		}
		out[e.ConfigTopic] = payload
	}
	return out
}

func TestDeviceEntities(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	byTopic := decode(t, entries)

	want := []string{
		"homeassistant/sensor/unifi_00005e005302/state/config",
		"homeassistant/binary_sensor/unifi_00005e005302/reachable/config",
		"homeassistant/sensor/unifi_00005e005302/uptime/config",
		"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config",
		"homeassistant/sensor/unifi_00005e005302/memory_utilization/config",
		"homeassistant/sensor/unifi_00005e005302/uplink_tx_bps/config",
		"homeassistant/sensor/unifi_00005e005302/uplink_rx_bps/config",
		"homeassistant/sensor/unifi_00005e005302/firmware/config",
		"homeassistant/binary_sensor/unifi_00005e005302/update_available/config",
		// Ports
		"homeassistant/binary_sensor/unifi_00005e005302/port_1_link/config",
		"homeassistant/sensor/unifi_00005e005302/port_1_speed/config",
		"homeassistant/binary_sensor/unifi_00005e005302/port_1_poe/config",
		"homeassistant/binary_sensor/unifi_00005e005302/port_2_link/config",
		// Radio
		"homeassistant/sensor/unifi_00005e005302/radio_5g_channel/config",
		"homeassistant/sensor/unifi_00005e005302/radio_5g_tx_retries/config",
	}
	for _, topic := range want {
		if _, ok := byTopic[topic]; !ok {
			t.Errorf("missing discovery topic %s", topic)
		}
	}

	// A port without PoE hardware must get no PoE entity: the
	// coordinator publishes no such topic, so the entity would sit
	// unavailable forever.
	if _, ok := byTopic["homeassistant/binary_sensor/unifi_00005e005302/port_2_poe/config"]; ok {
		t.Error("a non-PoE port got a PoE entity")
	}
}

// The state topic in a discovery config must be exactly what the
// coordinator publishes to. This is why the layout is injected rather
// than rebuilt here.
func TestStateTopicsComeFromTheInjectedLayout(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	byTopic := decode(t, entries)

	checks := map[string]string{
		"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config":   "unifi/status/default/device/00005e005302/cpu_utilization",
		"homeassistant/binary_sensor/unifi_00005e005302/port_1_poe/config": "unifi/status/default/device/00005e005302/port/1/poe",
		"homeassistant/sensor/unifi_00005e005302/radio_5g_channel/config":  "unifi/status/default/device/00005e005302/radio/5g/channel",
	}
	for configTopic, wantState := range checks {
		e, ok := byTopic[configTopic]
		if !ok {
			t.Errorf("missing %s", configTopic)
			continue
		}
		if got := e["state_topic"]; got != wantState {
			t.Errorf("%s state_topic = %v, want %v", configTopic, got, wantState)
		}
	}
}

// The device block is what groups entities and draws the topology.
func TestDeviceBlock(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	e := decode(t, entries)["homeassistant/sensor/unifi_00005e005302/state/config"]

	dev, ok := e["device"].(map[string]any)
	if !ok {
		t.Fatal("no device block")
	}
	if got := dev["identifiers"].([]any)[0]; got != "unifi_00005e005302" {
		t.Errorf("identifiers = %v, want unifi_00005e005302", got)
	}
	if got := dev["manufacturer"]; got != Manufacturer {
		t.Errorf("manufacturer = %v, want %v", got, Manufacturer)
	}
	if got := dev["sw_version"]; got != "7.4.1" {
		t.Errorf("sw_version = %v", got)
	}
	// via_device is what makes Home Assistant draw client → AP → switch
	// → gateway instead of a flat list.
	if got := dev["via_device"]; got != "unifi_00005e005301" {
		t.Errorf("via_device = %v, want unifi_00005e005301", got)
	}
	// The MAC connection lets Home Assistant merge this device with one
	// discovered by another integration.
	conn := dev["connections"].([]any)[0].([]any)
	if conn[0] != "mac" || conn[1] != "00:00:5e:00:53:02" {
		t.Errorf("connections = %v, want [mac 00:00:5e:00:53:02]", conn)
	}
}

// A gateway has no uplink; advertising an empty via_device would make
// Home Assistant complain about a missing parent device.
func TestGatewayHasNoViaDevice(t *testing.T) {
	t.Parallel()

	dev := testDevice()
	dev.UplinkMAC = ""

	entries, err := newTestDiscovery(LangEN).Device(dev)
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	e := decode(t, entries)["homeassistant/sensor/unifi_00005e005302/state/config"]
	block := e["device"].(map[string]any)
	if _, ok := block["via_device"]; ok {
		t.Errorf("via_device is present for a device with no uplink: %v", block["via_device"])
	}
}

// The core rule of CONCEPT.md §6.2: switching language renames what the
// user sees and nothing else. Anything that changes an identifier would
// re-create the entity and lose its history.
func TestLanguageChangesOnlyTheDisplayName(t *testing.T) {
	t.Parallel()

	en, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device(en): %v", err)
	}
	de, err := newTestDiscovery(LangDE).Device(testDevice())
	if err != nil {
		t.Fatalf("Device(de): %v", err)
	}
	if len(en) != len(de) {
		t.Fatalf("entity count differs by language: %d vs %d", len(en), len(de))
	}

	enByTopic, deByTopic := decode(t, en), decode(t, de)
	var sawTranslation bool

	for topic, enPayload := range enByTopic {
		dePayload, ok := deByTopic[topic]
		if !ok {
			t.Errorf("topic %s exists only in English — the config topic must not be localised", topic)
			continue
		}
		for _, field := range []string{"unique_id", "default_entity_id", "state_topic", "json_attributes_topic"} {
			if enPayload[field] != dePayload[field] {
				t.Errorf("%s: %s differs by language (%v vs %v) — this would orphan the entity",
					topic, field, enPayload[field], dePayload[field])
			}
		}
		if enPayload["name"] != dePayload["name"] {
			sawTranslation = true
		}
	}

	if !sawTranslation {
		t.Error("no entity name was translated — the German table is not being applied")
	}
}

// Identifiers are an interface with recorded history behind them. This
// pins the exact strings so a refactor cannot quietly change them.
func TestIdentifiersAreStable(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangDE).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	byTopic := decode(t, entries)

	// unique_id is the identity Home Assistant tracks an entity by:
	// changing one orphans the entity and drops its history. These
	// strings are an interface with a year of recorded data behind them.
	wantUnique := map[string]string{
		"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config":     "unifi_00005e005302_cpu_utilization",
		"homeassistant/binary_sensor/unifi_00005e005302/port_1_poe/config":   "unifi_00005e005302_port_1_poe",
		"homeassistant/sensor/unifi_00005e005302/radio_5g_tx_retries/config": "unifi_00005e005302_radio_5g_tx_retries",
	}
	for topic, uid := range wantUnique {
		e, ok := byTopic[topic]
		if !ok {
			t.Errorf("missing %s", topic)
			continue
		}
		if got := e["unique_id"]; got != uid {
			t.Errorf("%s unique_id = %v, want %v", topic, got, uid)
		}
	}

	// The entity_id seed is derived from the device name so automations
	// read sensibly. It is MAC-independent on purpose — renaming a
	// device changes the seed but never an existing entity.
	wantSeed := map[string]string{
		"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config":   "basement_switch_cpu_utilization",
		"homeassistant/binary_sensor/unifi_00005e005302/port_1_poe/config": "basement_switch_port_1_poe",
	}
	for topic, seed := range wantSeed {
		e := byTopic[topic]
		platform := strings.Split(topic, "/")[1]
		if want, got := platform+"."+seed, e["default_entity_id"]; got != want {
			t.Errorf("%s default_entity_id = %v, want %v", topic, got, want)
		}
	}
}

// default_entity_id is the only entity_id seed published. The older
// object_id key is dropped unread by Home Assistant's discovery
// schemas (extra=REMOVE_EXTRA; 0 of 32 MQTT platforms accept it as of
// 2026.9), so publishing it would only mislead anyone reading a
// retained config.
func TestEntityIDSeedIsPublished(t *testing.T) {
	t.Parallel()

	// Every builder, not only Device(). The platform-prefix assertion below
	// is the one that catches a seed naming a different domain than the
	// topic it rides on, and running it over one builder is how such a
	// mismatch stayed invisible in deviceSwitch: the seed said `button.`
	// while the config went to `switch/`.
	d := newTestDiscovery(LangDE)
	var entries []Entry
	for _, build := range []struct {
		what string
		fn   func() ([]Entry, error)
	}{
		{"Device", func() ([]Entry, error) { return d.Device(testDevice()) }},
		{"DeviceControls", func() ([]Entry, error) { return d.DeviceControls(testDevice(), allControls()) }},
		{"ClientControls", func() ([]Entry, error) { return d.ClientControls(testClient(), allControls()) }},
		{"WLANControl", func() ([]Entry, error) {
			e, err := d.WLANControl(&model.WLAN{ID: "w-1", Name: "HomeNet", Enabled: true})
			return []Entry{e}, err
		}},
		{"Health", func() ([]Entry, error) { return d.Health() }},
	} {
		got, err := build.fn()
		if err != nil {
			t.Fatalf("%s: %v", build.what, err)
		}
		if len(got) == 0 {
			t.Fatalf("%s produced no entries, so it would pass vacuously", build.what)
		}
		entries = append(entries, got...)
	}

	for topic, payload := range decode(t, entries) {
		def, hasDef := payload["default_entity_id"].(string)
		if !hasDef || def == "" {
			t.Errorf("%s has no default_entity_id — the localised name would seed the entity_id", topic)
			continue
		}
		if _, ok := payload["object_id"]; ok {
			t.Errorf("%s still carries object_id — Home Assistant drops it unread", topic)
		}
		// default_entity_id is "<platform>.<seed>".
		platform := strings.Split(topic, "/")[1]
		if !strings.HasPrefix(def, platform+".") {
			t.Errorf("%s default_entity_id = %q, want prefix %q", topic, def, platform+".")
		}
	}
}

// The seed must survive a language switch: that is the whole reason for
// setting it. A German display name may not reach the entity_id.
func TestEntityIDSeedIsLanguageIndependent(t *testing.T) {
	t.Parallel()

	en, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device(en): %v", err)
	}
	de, err := newTestDiscovery(LangDE).Device(testDevice())
	if err != nil {
		t.Fatalf("Device(de): %v", err)
	}

	enByTopic, deByTopic := decode(t, en), decode(t, de)
	for topic, e := range enByTopic {
		d := deByTopic[topic]
		for _, field := range []string{"unique_id", "default_entity_id"} {
			if e[field] != d[field] {
				t.Errorf("%s: %s differs by language (%v vs %v)", topic, field, e[field], d[field])
			}
		}
		// And nothing German may appear in the seed at all.
		seed, _ := d["default_entity_id"].(string)
		for _, german := range []string{"auslastung", "betriebszeit", "erreichbar", "verfuegbar"} {
			if strings.Contains(seed, german) {
				t.Errorf("%s default_entity_id = %q contains a localised word", topic, seed)
			}
		}
	}
}

func TestSlugify(t *testing.T) {
	t.Parallel()

	tests := []struct{ in, want string }{
		{"UniFi-SW-HAR", "unifi_sw_har"},
		{"Basement Switch", "basement_switch"},
		{"USW Pro Max 16 PoE", "usw_pro_max_16_poe"},
		// Umlauts lose the diaeresis rather than expanding it, because
		// that is what Home Assistant's own slugify does: it unidecodes
		// before slugging, so "Süd" is "sud" there and must be here too.
		{"Küche", "kuche"},
		{"Süd", "sud"},
		{"Größe", "grosse"},
		{"Kläranlage", "klaranlage"},
		{"Groß & Klein", "gross_klein"},
		{"  padded  ", "padded"},
		{"a///b", "a_b"},
		{"", ""},
		{"---", ""},
	}
	for _, tt := range tests {
		if got := slugify(tt.in); got != tt.want {
			t.Errorf("slugify(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// A device whose name already ends in the word the key starts with must
// not stutter it back.
func TestEntityIDSeedCollapsesRepeatedTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		device, key, want string
	}{
		{"Switch Garage", "state", "switch_garage_state"},
		{"Garage Switch", "switch_state", "garage_switch_state"},
		{"UniFi-SW-HAR", "cpu_utilization", "unifi_sw_har_cpu_utilization"},
	}
	for _, tt := range tests {
		if got := entityIDSeed(tt.device, tt.key); got != tt.want {
			t.Errorf("entityIDSeed(%q, %q) = %q, want %q", tt.device, tt.key, got, tt.want)
		}
	}
}

// A device with no name still needs a usable seed rather than one
// starting with an underscore.
func TestEntityIDSeedWithoutDeviceName(t *testing.T) {
	t.Parallel()

	if got := entityIDSeed("", "cpu_utilization"); got != "cpu_utilization" {
		t.Errorf("= %q, want the bare key", got)
	}
}

// Two-stage availability: `<name>/connected` covers the daemon or the
// console being gone, the device's `online` item covers the device
// being gone. Each entry carries the four keys spec §8 allows and no
// other.
func TestAvailability(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	byTopic := decode(t, entries)

	// A statistics sensor should go unavailable when the device does —
	// otherwise it sits there showing a stale CPU reading as current.
	cpu := byTopic["homeassistant/sensor/unifi_00005e005302/cpu_utilization/config"]
	avail := cpu["availability"].([]any)
	if len(avail) != 2 {
		t.Fatalf("cpu availability has %d sources, want 2", len(avail))
	}
	if got := cpu["availability_mode"]; got != "all" {
		t.Errorf("availability_mode = %v, want all", got)
	}
	wantFirst := map[string]any{
		"topic":                 "unifi/connected",
		"value_template":        "{{ 'online' if value | int(0) >= 2 else 'offline' }}",
		"payload_available":     "online",
		"payload_not_available": "offline",
	}
	if got := avail[0].(map[string]any); !reflect.DeepEqual(got, wantFirst) {
		t.Errorf("first availability source = %v, want %v", got, wantFirst)
	}
	wantSecond := map[string]any{
		"topic":                 "unifi/status/default/device/00005e005302/online",
		"value_template":        "{{ value_json.val | lower }}",
		"payload_available":     "true",
		"payload_not_available": "false",
	}
	if got := avail[1].(map[string]any); !reflect.DeepEqual(got, wantSecond) {
		t.Errorf("second availability source = %v, want %v", got, wantSecond)
	}

	// The state sensor is the entity that reports being offline, so
	// making it unavailable when the device is offline would hide
	// exactly the information the user needs.
	state := byTopic["homeassistant/sensor/unifi_00005e005302/state/config"]
	if got := len(state["availability"].([]any)); got != 1 {
		t.Errorf("state sensor has %d availability sources, want 1 (bridge only)", got)
	}
	update := byTopic["homeassistant/binary_sensor/unifi_00005e005302/update_available/config"]
	if got := len(update["availability"].([]any)); got != 1 {
		t.Errorf("update sensor has %d availability sources, want 1 (bridge only)", got)
	}
}

func TestSensorMetadata(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	byTopic := decode(t, entries)

	tests := []struct {
		topic string
		field string
		want  any
	}{
		{"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config", "unit_of_measurement", "%"},
		{"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config", "state_class", "measurement"},
		{"homeassistant/sensor/unifi_00005e005302/uptime/config", "device_class", "duration"},
		{"homeassistant/sensor/unifi_00005e005302/uptime/config", "unit_of_measurement", "s"},
		{"homeassistant/sensor/unifi_00005e005302/uplink_tx_bps/config", "device_class", "data_rate"},
		{"homeassistant/binary_sensor/unifi_00005e005302/reachable/config", "device_class", "connectivity"},
		{"homeassistant/binary_sensor/unifi_00005e005302/reachable/config", "payload_on", "ON"},
		{"homeassistant/binary_sensor/unifi_00005e005302/reachable/config", "payload_off", "OFF"},
		{
			"homeassistant/binary_sensor/unifi_00005e005302/reachable/config", "value_template",
			"{{ 'ON' if value_json.val == 'ONLINE' else 'OFF' }}",
		},
		{"homeassistant/binary_sensor/unifi_00005e005302/update_available/config", "device_class", "update"},
		{"homeassistant/binary_sensor/unifi_00005e005302/update_available/config", "payload_on", "true"},
		{
			"homeassistant/binary_sensor/unifi_00005e005302/update_available/config", "value_template",
			"{{ value_json.val | lower }}",
		},
		{"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config", "value_template", "{{ value_json.val }}"},
		{
			"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config", "json_attributes_template",
			"{{ value_json.val | tojson }}",
		},
		{"homeassistant/binary_sensor/unifi_00005e005302/port_1_link/config", "payload_on", "ON"},
		{
			"homeassistant/binary_sensor/unifi_00005e005302/port_1_link/config", "value_template",
			"{{ 'ON' if value_json.val == 'UP' else 'OFF' }}",
		},
	}
	for _, tt := range tests {
		e, ok := byTopic[tt.topic]
		if !ok {
			t.Errorf("missing %s", tt.topic)
			continue
		}
		if got := e[tt.field]; got != tt.want {
			t.Errorf("%s %s = %v, want %v", tt.topic, tt.field, got, tt.want)
		}
	}

	// Diagnostic entities should not clutter the main device page.
	for _, topic := range []string{
		"homeassistant/sensor/unifi_00005e005302/cpu_utilization/config",
		"homeassistant/sensor/unifi_00005e005302/uptime/config",
	} {
		if got := byTopic[topic]["entity_category"]; got != "diagnostic" {
			t.Errorf("%s entity_category = %v, want diagnostic", topic, got)
		}
	}
}

// A device with no MAC has no stable identity, so it must produce no
// entities rather than entities keyed on an empty string.
func TestDeviceWithoutMACProducesNothing(t *testing.T) {
	t.Parallel()

	entries, err := newTestDiscovery(LangEN).Device(&model.Device{Name: "Broken"})
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("got %d entries for a device with no MAC, want 0", len(entries))
	}
}

// An unnamed device still needs a label; without one Home Assistant
// shows a blank row in the device registry.
func TestUnnamedDeviceGetsAFallbackName(t *testing.T) {
	t.Parallel()

	dev := testDevice()
	dev.Name = ""

	entries, err := newTestDiscovery(LangEN).Device(dev)
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	block := decode(t, entries)["homeassistant/sensor/unifi_00005e005302/state/config"]["device"].(map[string]any)
	if got := block["name"].(string); !strings.Contains(got, "00:00:5e:00:53:02") {
		t.Errorf("fallback device name = %q, want it to carry the MAC", got)
	}
}

// TestEveryBinarySensorCanReportBothStates is the regression for F1 of
// notes/adr0070-phase9-measurement.md.
//
// A binary sensor matches an inbound payload against payload_on and
// payload_off and does nothing at all with anything else. The device
// "reachable" sensor named payload_on: "ONLINE" and no payload_off — an
// empty string, dropped by omitempty, leaving Home Assistant's schema
// default of "OFF" — while the topic carries every model.DeviceState
// string, none of which is "OFF". So the sensor turned on at the first
// ONLINE and could match nothing on OFFLINE, ADOPTING, UPDATING or any
// of the rest: a connectivity sensor that reports a permanently
// reachable device whatever the console says, and stays available while
// doing it.
//
// The measurement could not settle whether Home Assistant leaves such
// an entity latched or blanks it to "unknown". This test does not need
// the answer: what it requires is that no third outcome is reachable at
// all — every value the state topic can carry has to render as exactly
// payload_on or payload_off. A value_template that maps the whole
// domain onto the two payloads is the only shape with that property,
// which is why this asserts over the real state vocabulary rather than
// asserting that the two keys are merely present.
func TestEveryBinarySensorCanReportBothStates(t *testing.T) {
	t.Parallel()

	// The complete vocabulary each binary sensor's state topic carries,
	// keyed by the entity key.
	//
	// The device-state row is *derived* from model.AllDeviceStates
	// rather than transcribed, and that is not tidiness. The
	// transcription it replaces listed ten values while
	// model.DeviceState declared eleven — model.DeviceGettingReady was
	// missing, and integration.toDeviceState puts it on the wire. This
	// test exists to prove the value_template maps the *whole* domain
	// onto exactly two payloads, and it was proving that over a domain
	// short by one, green only because the template's else branch
	// happens to absorb the eleventh. A totality proof is worth exactly
	// what its notion of the total is worth, so the total is now read
	// from the declaration; model.TestAllDeviceStatesCoversTheConstBlock
	// ties that declaration to the const block in turn.
	//
	// The other rows stay literal because their domains are two or
	// three values declared next to the code that renders them; if any
	// grows an enum of its own it should be derived the same way.
	vocabulary := map[string][]string{
		"reachable":        deviceStateVocabulary(),
		"update_available": {"true", "false"},
		"port_link":        {"UP", "DOWN", "UNKNOWN"},
		"port_poe":         {"true", "false"},
		"wan_connectivity": {"ok", "warning", "error", "unknown"},
	}

	entries, err := newTestDiscovery(LangEN).Device(testDevice())
	if err != nil {
		t.Fatalf("Device: %v", err)
	}
	health, err := newTestDiscovery(LangEN).Health()
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	byTopic := decode(t, append(entries, health...))

	checked := 0
	for topic, payload := range byTopic {
		if !strings.HasPrefix(topic, "homeassistant/binary_sensor/") {
			continue
		}
		// port_3_link and port_12_poe share one vocabulary; the index
		// is not part of what the sensor can report.
		key := portIndexPattern.ReplaceAllString(strings.Split(topic, "/")[3], "port_")
		values, ok := vocabulary[key]
		if !ok {
			t.Errorf("%s: no state vocabulary transcribed for %q; add it "+
				"rather than leaving the sensor unchecked", topic, key)
			continue
		}
		checked++

		on, _ := payload["payload_on"].(string)
		off, _ := payload["payload_off"].(string)
		if on == "" || off == "" {
			t.Errorf("%s: payload_on=%q payload_off=%q — a sensor missing "+
				"either can only ever move one way", topic, on, off)
			continue
		}
		tmpl, _ := payload["value_template"].(string)
		for _, v := range values {
			got := renderBinaryTemplate(tmpl, v)
			if got != on && got != off {
				t.Errorf("%s: state %q renders as %q, which matches neither "+
					"payload_on %q nor payload_off %q — the entity cannot "+
					"report it at all", topic, v, got, on, off)
			}
		}
	}
	// Four device-level binary sensors (reachable, update_available and
	// the two ports' link sensors — only port 1 has PoE) plus the site
	// WAN sensor.
	const wantChecked = 6
	if checked != wantChecked {
		t.Errorf("checked %d binary sensors, want %d", checked, wantChecked)
	}
}

// renderBinaryTemplate evaluates the two Jinja shapes this bridge uses
// for a binary sensor over the `val` of a status object:
// {{ 'A' if value_json.val == 'X' else 'B' }} for a token, and
// {{ value_json.val | lower }} for a JSON boolean, which Jinja renders
// as True/False and the filter lowers. value is the `val` as Jinja
// would print it lowered, so the boolean form is the identity.
//
// Deliberately not a general Jinja engine: it understands exactly the
// form the specs are allowed to use, so a spec that reaches for
// something else fails here rather than being waved through.
var portIndexPattern = regexp.MustCompile(`^port_\d+_`)

func renderBinaryTemplate(tmpl, value string) string {
	if tmpl == "{{ value_json.val | lower }}" {
		return strings.ToLower(value)
	}
	// Parse "{{ 'ON' if value_json.val == 'ONLINE' else 'OFF' }}" by its quotes.
	parts := strings.Split(tmpl, "'")
	if len(parts) != 7 || !strings.Contains(parts[2], "if value_json.val ==") ||
		!strings.Contains(parts[4], "else") {
		panic("unsupported value_template shape: " + tmpl)
	}
	on, match, off := parts[1], parts[3], parts[5]
	if value == match {
		return on
	}
	return off
}

// deviceStateVocabulary is every string the device `state` topic can
// carry, read from the model package's own declaration.
//
// A twelfth DeviceState therefore reaches this test automatically, and
// a template that does not render it as payload_on or payload_off fails
// here rather than shipping.
func deviceStateVocabulary() []string {
	states := model.AllDeviceStates()
	out := make([]string, 0, len(states))
	for _, s := range states {
		out = append(out, string(s))
	}
	return out
}
