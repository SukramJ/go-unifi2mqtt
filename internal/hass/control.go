// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package hass

import (
	"encoding/json"
	"strconv"

	"sukramj.dev/go-hamqtt/discovery"

	"github.com/SukramJ/go-unifi2mqtt/internal/model"
)

// Control entities — the write-back half of the integration.
//
// These are gated twice: on the operator having enabled the control,
// and on the capability actually being available. Announcing a switch
// the daemon cannot serve produces an entity that errors on click,
// which is worse than not offering it at all (CONCEPT.md §3.3).

// ControlOptions selects which control entities to announce.
type ControlOptions struct {
	DeviceRestart  bool
	PortPowerCycle bool
	DeviceLocate   bool
	ClientBlock    bool
	GuestAuthorize bool
	WLANEnable     bool
}

// Any reports whether any control is enabled.
func (o ControlOptions) Any() bool {
	return o.DeviceRestart || o.PortPowerCycle || o.DeviceLocate ||
		o.ClientBlock || o.GuestAuthorize || o.WLANEnable
}

// controlEntity extends the shared shape with the command-side fields.
type controlEntity struct {
	entity
	CommandTopic string `json:"command_topic"`
	PayloadPress string `json:"payload_press,omitempty"`
	StateOn      string `json:"state_on,omitempty"`
	StateOff     string `json:"state_off,omitempty"`
	// Optimistic is deliberately false everywhere: the state comes back
	// from the console after the follow-up poll, so a failed command
	// snaps the entity back instead of lying (CONCEPT.md §9).
	//
	// Nothing sets it, so nothing publishes the key. Home Assistant's
	// MQTT switch turns optimistic mode on only when no state_topic is
	// given, and every switch here gives one — so saying false says
	// nothing the default does not. The button schema does not declare
	// the key at all, and a payload carrying it is refused by a
	// validator reading it as a document; at step 6 a refused device
	// bundle publishes no entities whatsoever.
	//
	// A pointer, not a bare bool, because `omitempty` behind a bare
	// bool is the opposite defect: it makes a deliberate false
	// unpublishable. Here that would be silent — every value this
	// bridge could want to state happens to be the platform default —
	// which is precisely why it should not be possible to write.
	Optimistic *bool `json:"optimistic,omitempty"`
}

// DeviceControls returns the control entities for one device.
func (d *Discovery) DeviceControls(dev *model.Device, opts ControlOptions) ([]Entry, error) {
	if dev.MAC.IsZero() {
		return nil, nil
	}
	info := d.deviceInfo(dev)
	entries := make([]Entry, 0, 2+len(dev.Ports))

	if opts.DeviceRestart {
		e, err := d.button(dev.MAC, info, "restart", "device_restart",
			d.topics.DeviceCommandTopic(dev.MAC, "cmd/restart"), "mdi:restart", "config")
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}

	if opts.DeviceLocate {
		e, err := d.deviceSwitch(dev.MAC, info, "locate", "device_locate",
			d.topics.DeviceTopic(dev.MAC, "locate"),
			d.topics.DeviceCommandTopic(dev.MAC, "cmd/locate"), "mdi:map-marker-radius")
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}

	if opts.PortPowerCycle {
		for i := range dev.Ports {
			p := &dev.Ports[i]
			// A port with no PoE has nothing to power-cycle.
			if p.PoE == nil {
				continue
			}
			idx := strconv.Itoa(p.Idx)
			e, err := d.button(dev.MAC, info, "port_"+idx+"_power_cycle", "port_power_cycle",
				d.topics.DeviceCommandTopic(dev.MAC, "port/"+idx+"/cmd/power_cycle"),
				"mdi:power-cycle", "config")
			if err != nil {
				return nil, err
			}
			// The port number belongs in the name, not just the key.
			if err := renameWith(&e, nameWith("port_power_cycle", d.lang, idx)); err != nil {
				return nil, err
			}
			entries = append(entries, e)
		}
	}
	return entries, nil
}

// ClientControls returns the control entities for one client.
func (d *Discovery) ClientControls(cl *model.Client, opts ControlOptions) ([]Entry, error) {
	key := cl.Key()
	if key == "" {
		return nil, nil
	}
	info := d.clientDeviceInfo(cl)
	entries := make([]Entry, 0, 2)

	// Blocking is keyed by MAC on the wire, so a client without one
	// (VPN, Teleport) cannot be blocked.
	if opts.ClientBlock && !cl.MAC.IsZero() {
		uid := idPrefix + "_client_" + key + "_blocked"
		seed := entityIDSeed(info.Name, "blocked")
		e := controlEntity{
			Name:             name("client_blocked", d.lang),
			UniqueID:         uid,
			DefaultEntityID:  string(PlatformSwitch) + "." + seed,
			StateTopic:       d.topics.ClientTopic(key, "blocked"),
			ValueTemplate:    valueTemplateFor(PlatformSwitch, ""),
			Icon:             "mdi:cancel",
			Availability:     []availabilityEntry{d.bridgeAvailability()},
			AvailabilityMode: "all",
			Device:           info,
			Origin:           origin(),
			CommandTopic:     d.topics.ClientCommandTopic(key, "blocked"),
			StateOn:          discovery.PayloadTrue,
			StateOff:         discovery.PayloadFalse,
		}
		payload, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		entries = append(entries, Entry{
			ConfigTopic: d.clientConfigTopic(PlatformSwitch, key, "blocked"),
			Payload:     payload,
		})
	}

	if opts.GuestAuthorize && cl.IsGuest {
		uid := idPrefix + "_client_" + key + "_authorize"
		seed := entityIDSeed(info.Name, "authorize")
		e := controlEntity{
			Name:            name("client_authorize", d.lang),
			UniqueID:        uid,
			DefaultEntityID: string(PlatformButton) + "." + seed,
			// No StateTopic: a button has none, and "state_topic" is
			// not a key the MQTT button schema declares.
			Icon:             "mdi:account-check",
			Availability:     []availabilityEntry{d.bridgeAvailability()},
			AvailabilityMode: "all",
			Device:           info,
			Origin:           origin(),
			CommandTopic:     d.topics.ClientCommandTopic(key, "cmd/authorize"),
			PayloadPress:     "PRESS",
		}
		payload, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		entries = append(entries, Entry{
			ConfigTopic: d.clientConfigTopic(PlatformButton, key, "authorize"),
			Payload:     payload,
		})
	}
	return entries, nil
}

// WLANControl returns the enable/disable switch for one SSID.
func (d *Discovery) WLANControl(w *model.WLAN) (Entry, error) {
	uid := idPrefix + "_wlan_" + w.ID + "_enabled"
	seed := entityIDSeed("unifi_wlan", w.Name)
	info := d.siteDeviceInfo()

	e := controlEntity{
		// The SSID is the useful label here; the generic "Enabled"
		// would produce a page full of identical names.
		Name:             w.Name,
		UniqueID:         uid,
		DefaultEntityID:  string(PlatformSwitch) + "." + seed,
		StateTopic:       d.topics.WLANTopic(w.ID, "enabled"),
		ValueTemplate:    valueTemplateFor(PlatformSwitch, ""),
		Icon:             "mdi:wifi",
		Availability:     []availabilityEntry{d.bridgeAvailability()},
		AvailabilityMode: "all",
		Device:           info,
		Origin:           origin(),
		CommandTopic:     d.topics.WLANCommandTopic(w.ID, "enabled"),
		StateOn:          discovery.PayloadTrue,
		StateOff:         discovery.PayloadFalse,
	}

	payload, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ConfigTopic: d.configTopic(PlatformSwitch, siteDeviceID(d.site), "wlan_"+w.ID),
		Payload:     payload,
	}, nil
}

// Binary payloads of the binary sensors that map a status token —
// ONLINE, UP, ok — onto on/off through their own value template.
const (
	payloadON  = "ON"
	payloadOFF = "OFF"
)

func (d *Discovery) button(
	mac model.MAC, info deviceInfo, key, nameKey, commandTopic, icon, category string,
) (Entry, error) {
	uid := idPrefix + "_" + mac.String() + "_" + key
	seed := entityIDSeed(info.Name, key)
	e := controlEntity{
		Name:             name(nameKey, d.lang),
		UniqueID:         uid,
		DefaultEntityID:  string(PlatformButton) + "." + seed,
		Icon:             icon,
		EntityCategory:   category,
		Availability:     []availabilityEntry{d.bridgeAvailability(), d.deviceAvailability(mac)},
		AvailabilityMode: "all",
		Device:           info,
		Origin:           origin(),
		CommandTopic:     commandTopic,
		PayloadPress:     "PRESS",
	}

	payload, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ConfigTopic: d.configTopic(PlatformButton, deviceID(mac), key),
		Payload:     payload,
	}, nil
}

func (d *Discovery) deviceSwitch(
	mac model.MAC, info deviceInfo, key, nameKey, stateTopic, commandTopic, icon string,
) (Entry, error) {
	uid := idPrefix + "_" + mac.String() + "_" + key
	seed := entityIDSeed(info.Name, key)
	e := controlEntity{
		Name:     name(nameKey, d.lang),
		UniqueID: uid,
		// PlatformSwitch, matching the config topic this entity is published
		// on. A cross-domain seed is not usable by the platform that reads it,
		// so the entity falls back to deriving its id from the localised name —
		// which is the exact failure the seed exists to prevent.
		DefaultEntityID:  string(PlatformSwitch) + "." + seed,
		StateTopic:       stateTopic,
		ValueTemplate:    valueTemplateFor(PlatformSwitch, ""),
		Icon:             icon,
		EntityCategory:   "config",
		Availability:     []availabilityEntry{d.bridgeAvailability(), d.deviceAvailability(mac)},
		AvailabilityMode: "all",
		Device:           info,
		Origin:           origin(),
		CommandTopic:     commandTopic,
		StateOn:          discovery.PayloadTrue,
		StateOff:         discovery.PayloadFalse,
	}

	payload, err := json.Marshal(e)
	if err != nil {
		return Entry{}, err
	}
	return Entry{
		ConfigTopic: d.configTopic(PlatformSwitch, deviceID(mac), key),
		Payload:     payload,
	}, nil
}

// renameWith rewrites an already-marshalled entry's display name.
// Cheaper than threading a name override through every constructor for
// the one case that needs it.
func renameWith(e *Entry, newName string) error {
	var payload map[string]any
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return err
	}
	payload["name"] = newName
	out, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	e.Payload = out
	return nil
}
