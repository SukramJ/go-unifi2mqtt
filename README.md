# go-unifi2mqtt

[![ci](https://github.com/SukramJ/go-unifi2mqtt/actions/workflows/ci.yml/badge.svg)](https://github.com/SukramJ/go-unifi2mqtt/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Open your Home Assistant instance and add this add-on repository.](https://my.home-assistant.io/badges/supervisor_add_addon_repository.svg)](https://my.home-assistant.io/redirect/supervisor_add_addon_repository/?repository_url=https%3A%2F%2Fgithub.com%2FSukramJ%2Fgo-unifi2mqtt)

A pure-Go daemon that bridges a **local UniFi Network installation** to
**MQTT**, with **Home Assistant** auto-discovery.

It talks to the console over the **official UniFi Network Integration
API** — an API key, no cloud account, no traffic to Ubiquiti's servers —
and optionally the classic controller API for the handful of things the
official surface does not expose.

## What you get

Devices appear in Home Assistant on their own, wired into your actual
network topology: `via_device` links each client to its access point,
each AP to its switch, each switch to the gateway.

| Area | Entities | Source |
| --- | --- | --- |
| **Devices** | state, reachable, uptime, CPU, memory, uplink TX/RX, firmware, update available | Integration API |
| **Ports** | link, speed, PoE state · PoE watts (topic only) | Integration API · classic |
| **Radios** | channel, TX retries | Integration API |
| **Clients** | presence (`device_tracker`), IP · signal, SSID (attribute) | Integration API · classic |
| **Site** | WAN connectivity, WAN IP, latency, throughput, client counts | classic |
| **Controls** | restart device, power-cycle PoE port, authorize guest · locate LED, block client, toggle WLAN | Integration API · classic |

Clients are **off by default** and filtered by connection type,
network/VLAN, SSID and MAC lists — a busy network would otherwise create
hundreds of entities. Controls are off by default too.

## Requirements

- A UniFi OS console (UDM / UDM-Pro / UDR / UCG / UX / UniFi OS Server)
  or a standalone software controller.
- **UniFi Network 10.5+** for the official Integration API. Older
  versions may work but are untested.
- An MQTT broker (e.g. Mosquitto).

## Getting an API key

UniFi Network → **Settings → Control Plane → Integrations** → create a
key. It is displayed exactly once and inherits the creating admin's
permissions — a **read-only** admin is sufficient unless you enable the
control entities.

## Quickstart

### Home Assistant add-on

Add `https://github.com/SukramJ/go-unifi2mqtt` under **Settings →
Apps → Install app → ⋮ → Repositories** (formerly *Settings → Add-ons →
Add-on Store*), install *go-unifi2mqtt*,
fill in `unifi_host` and `unifi_api_key`, start. Details in
[`addon/DOCS.md`](addon/DOCS.md).

### Docker

```sh
docker run -d --restart unless-stopped --name unifi2mqtt \
  -v unifi2mqtt-data:/data \
  -e UNIFI_HOST=192.168.1.1 \
  -e UNIFI_API_KEY=... \
  -e UNIFI_MQTT_SERVER=192.168.1.10 \
  -e UNIFI_HASS_ENABLE=true \
  ghcr.io/sukramj/go-unifi2mqtt:latest
```

Or mount a directory that holds `unifi2mqtt/config.yaml`:

```sh
docker run -d --restart unless-stopped --name unifi2mqtt \
  -v unifi2mqtt-data:/data \
  -v "$PWD/my-config:/config:ro" \
  ghcr.io/sukramj/go-unifi2mqtt:latest
```

The volume keeps the diagnostic reports when the container is made anew; the
bridge writes nothing else. The restart policy starts the bridge again after a
reboot, or after a start that refused the settings.

### Plain binary

Download a release archive from the
[releases page](https://github.com/SukramJ/go-unifi2mqtt/releases):

```sh
mkdir -p ~/.config/unifi2mqtt
cp config-template.yaml ~/.config/unifi2mqtt/config.yaml
$EDITOR ~/.config/unifi2mqtt/config.yaml

# Check the connection and see what the console reports:
./unifi2mqtt --once

# Then run it for real:
./unifi2mqtt
```

`--once` connects, resolves the site and prints every device, network,
WLAN and client — including which VLAN each client maps to, so you can
check your filters before turning client publication on. It needs no
broker.

## Configuration

[`config-template.yaml`](config-template.yaml) documents every key
inline. Each is also settable as an environment variable with the
`UNIFI_` prefix (`UNIFI_HOST`, `UNIFI_MQTT_SERVER`, …); env always wins
over the file, so an env-only deployment needs no config file at all.

Search order: `--config <path>` →
`$XDG_CONFIG_HOME/unifi2mqtt/config.yaml` →
`~/.config/unifi2mqtt/config.yaml`.

Misconfiguration is rejected at startup with a message naming the key.
In particular, a filter or control that needs the classic API layer
while it is disabled is an error rather than a silently dead entity: an
SSID filter with no SSID data would drop *every* client.

## MQTT topic layout

Since 2.0.0 the tree follows the
[mqtt-smarthome 2.0](https://github.com/mqtt-smarthome/mqtt-smarthome/blob/master/SPEC.md)
convention, `<name>/<function>/<item...>` (openccu-loom ADR 0083). The
instance name is `MQTT_TOPIC` (default `unifi`); below `status` and
`set` the items are keyed by site and MAC:

```
unifi/connected                                       0 | 1 | 2        (retained, Last Will 0)
unifi/info                                            {"name":"go-unifi2mqtt","version":…,"spec":"2.0",…}
unifi/status/bridge/error                             {"val":{"loop":…,"error":…},…}   (not retained)

unifi/status/<site>/health/wan/state                  ok | warning | error
unifi/status/<site>/health/wan/ip                     203.0.113.7
unifi/status/<site>/health/wan/latency_ms             12
unifi/status/<site>/health/clients/total              47

unifi/status/<site>/device/<mac>/state                ONLINE | OFFLINE | …
unifi/status/<site>/device/<mac>/online               true | false
unifi/status/<site>/device/<mac>/cpu_utilization      12.5
unifi/status/<site>/device/<mac>/memory_utilization   48
unifi/status/<site>/device/<mac>/uptime               864000
unifi/status/<site>/device/<mac>/uplink_tx_bps        1048576
unifi/status/<site>/device/<mac>/firmware             7.0.25
unifi/status/<site>/device/<mac>/update_available     true | false
unifi/status/<site>/device/<mac>/attributes           {"model":…,"uplink_mac":…}
unifi/status/<site>/device/<mac>/port/3/state         UP | DOWN
unifi/status/<site>/device/<mac>/port/3/poe           true | false
unifi/status/<site>/device/<mac>/port/3/poe/power_w   7.4
unifi/status/<site>/device/<mac>/radio/5g/channel     36

unifi/status/<site>/client/<mac>/state                home | not_home
unifi/status/<site>/client/<mac>/online               true | false
unifi/status/<site>/client/<mac>/ip                   192.168.1.42
unifi/status/<site>/client/<mac>/signal               -52
unifi/status/<site>/client/<mac>/attributes           {"ssid":…,"vlan":…}

unifi/status/<site>/wlan/<id>/enabled                 true | false
unifi/status/<site>/wlan/<id>/name                    HomeNet
```

The values above are each item's `val`. Every status item is published
as a status object, never as a plain value:

```json
{"val": 12.5, "ts": 1760000000000, "lc": 1759999940000}
```

`ts` is when the value was observed and `lc` when it last changed, both
integer milliseconds. Booleans are JSON booleans, numbers JSON numbers,
states their English token. A value is published when it changes and
again, unchanged, after every broker reconnect — never periodically. An
empty retained payload means "no value" (an absent client's `ip`).

`unifi/connected` is `0` when the daemon is gone (Last Will, and on a
clean stop), `1` while it is connected to the broker but the console
does not answer its device poll, and `2` while it does. A device's or
client's own reachability is its `online` item. Home Assistant entities
are available while `connected` is 2 and, where the entity has one,
the object's `online` is true.

Command items, only with `CONTROLS.ENABLE`, on the same item path under
`set`. A plain value or `{"val": …}` is accepted; switches take
`true/false`, `on/off`, `1/0` or `yes/no` in any case and reject
anything else; the `cmd/…` actions fire on any non-empty payload.
Empty and retained messages are ignored, and a rejected or failed
request is logged at warn with its topic and payload:

```
unifi/set/<site>/device/<mac>/cmd/restart             ← any non-empty payload
unifi/set/<site>/device/<mac>/cmd/locate              ← true | false
unifi/set/<site>/device/<mac>/port/3/cmd/power_cycle  ← any non-empty payload
unifi/set/<site>/client/<mac>/blocked                 ← true | false
unifi/set/<site>/client/<mac>/cmd/authorize           ← {} or {"minutes":60}
unifi/set/<site>/wlan/<id>/enabled                    ← true | false
```

A command has to name an object the bridge has published since its start: a
device of the site, a PoE port of it, an SSID the console has listed, or a
client that passed the filters or that the run before left at home. Anything else is refused. So blocking and
authorizing a client need `CLIENTS.ENABLE`; without it no client is published,
and there is no switch or button for one either.

The bridge reads the list of connected clients, and a blocked client may be
missing from it (not verified against a console). A client named in
`CLIENTS.INCLUDE_MACS` can therefore be **unblocked** without having been
published since the start, unless `EXCLUDE_MACS` names it too; blocking it
still needs that. The command does not
change its `blocked` item: that keeps the value of the earlier run, which may
be `false` although the client was blocked, until the console lists the client
again. Any other client that is blocked while the bridge restarts may
afterwards have to be unblocked on the console. `INCLUDE_MACS` is no mere
addition: once it is set, only the clients in it are published.

`bridge` sits beside the sites as a literal item, so a site whose
reference is `bridge`, `alarm`, `security`, `system` or one of the
function names (`connected`, `status`, `set`, `get`, `info`, `meta`,
`maintenance`) is refused at start.

### `MQTT_TOPIC`: the instance name

`MQTT_TOPIC` is the only thing that keeps two instances apart on one
broker, and nothing checks it. Two consoles — or two sites of one
console — bridged to the same broker need two different names, or they
overwrite each other's `connected`, `info` and status items. With two consoles
whose sites have the same reference (`default`, for example), each start also
shows the other's devices as unreachable and its clients as away, or clears
them. The default `unifi` is also the default instance name of hobbyquaker's
Node.js adapter [unifi2mqtt](https://github.com/hobbyquaker/unifi2mqtt);
running both on one broker needs one of them renamed.

### After an outage

The page, the broker connection and the console connection start side by side and
wait for each other. The page says which one is missing, and `/api/health` stays
at `200` meanwhile, because a restart would bring neither back. Only refused
credentials, an unknown `SITE` and settings that cannot be used end the start. A
taken web port costs the page alone: the bridge logs it and tries again.

- What the broker did not take, a config, a removal or a subscription, is sent
  again, at the latest with the next connection.
- **Presence.** A client that left while the bridge was stopped becomes `not_home`
  `AWAY_TIMEOUT` after the bridge is back; one that left while only the broker was
  away, as soon as the broker is back and that time has passed. The time in
  which the console did not answer does not count.
- **Commands** wait behind one that the console holds up, for two minutes at
  most. An older one is dropped with a warning and a report.
- **Site health** comes from the classic layer. Without an answer for ten minutes
  its values are cleared, and Home Assistant shows them as unknown.

### What is gone, and what is switched off

- A **device** that leaves the site gets `online` `false` after three device polls
  and two `REFRESH_DEVICES`. Its entities are removed if it went while the bridge
  was running. If it went while the bridge was stopped they stay, unavailable,
  until you delete the device in Home Assistant. Its other status topics stay on
  the broker in both cases.
- An **SSID** you delete loses its switch and its topics after three polls and two
  `REFRESH_STATIC`, two hours with the defaults.
- A **client** that leaves stays, as `not_home`.
- Status topics of an option you switch off (clients, classic layer, signal
  sensor, client block, locate LED) are cleared at the next start. Their Home
  Assistant entities stay until you remove them, see [Discovery](#discovery).

The bridge leaves two things for you to clear on the broker, with an empty
retained message per topic: everything under a former `MQTT_TOPIC`, and the
discovery configs after `HASS_ENABLE` was switched off.

### Backup, updates and the way back

Keep a copy of your `config.yaml`, or of the environment you pass; it holds the
API key and the passwords. Everything else comes back from the console.

You can update from any release and skip others. The start names an option that was
renamed; the [changelog](changelog.md) says what else to do. Before you go back to
an older release, make a copy of the configuration as it is, and use the one from
before the update.

### Upgrading from 1.x

2.0.0 is a clean break, with no compatibility switch. Home Assistant
users need to do nothing: `unique_id`s, device identifiers and discovery
config topics are unchanged, and the entities re-point to the new
topics by themselves — since 2.0.1 also those of clients that are away
during the upgrade (2.0.0 left them `unavailable`; see the 2.0.1
changelog). Anything that reads the raw topics — Node-RED
flows, dashboards, scripts — has to move:

| 1.x | 2.0 |
|---|---|
| `unifi/<site>/…/<key>` = `12.5` | `unifi/status/<site>/…/<key>` = `{"val":12.5,"ts":…,"lc":…}` |
| `ON` / `OFF` | `true` / `false` |
| `unifi/bridge/status` = `online` / `offline` | `unifi/connected` = `0` / `1` / `2` |
| `unifi/bridge/info` | `unifi/info` (`bridge_version` → `version`, `host` → `console_host`) |
| `unifi/bridge/error` | `unifi/status/bridge/error` (still not retained) |
| — | `unifi/status/<site>/device/<mac>/online`, `…/client/<mac>/online` |
| `…/device/<mac>/cmd/restart` | `unifi/set/<site>/device/<mac>/cmd/restart` |
| `…/device/<mac>/cmd/locate/set` | `unifi/set/<site>/device/<mac>/cmd/locate` |
| `…/device/<mac>/port/<p>/cmd/power_cycle` | `unifi/set/<site>/device/<mac>/port/<p>/cmd/power_cycle` |
| `…/client/<mac>/blocked/set` | `unifi/set/<site>/client/<mac>/blocked` |
| `…/client/<mac>/cmd/authorize` (empty payload allowed) | `unifi/set/<site>/client/<mac>/cmd/authorize` (needs `{}` or `{"minutes": n}`) |
| `…/wlan/<id>/enabled/set` | `unifi/set/<site>/wlan/<id>/enabled` |
| every value republished every `FORCE_REPUBLISH` s | on change and on reconnect only; the key is ignored |

On every start the daemon clears what 1.x left retained under its own
name: `unifi/bridge/status`, `unifi/bridge/info`, the site's health
items, and the 1.x items of every device, client and SSID it has polled
from its own console in this run — exact 1.x shapes only, never a
prefix, never a topic whose second level is a function name.

Before that, it settles every Home Assistant discovery config it wrote
in the 1.x layout that its first poll cycles did not already replace —
recognised exactly: this bridge's `unique_id` and node id, availability
only `unifi/bridge/status` of its own name (plus the object's own 1.x
`state`), and state and command topics under its own name and site. An
absent client is re-pointed to the new topics and shown as `not_home`;
a device or SSID the console no longer has, and an entity the current
configuration no longer produces, is retracted with a
`coordinator.migration_retracted` log line. Anything else this run does
not see keeps its old topics until a later start does.
A site whose reference is now reserved (see above) stops the daemon
with a message naming `SITE`.

### Maintenance topics

On by default (`MQTT_MAINTENANCE: false` turns them off), per spec §7:

```
unifi/maintenance/set/loglevel   ← error | warn | info | debug   (not persisted)
unifi/maintenance/set/restart    ← any                            (graceful stop, exit 0)
unifi/maintenance/stats          {"rss":…,"heapUsed":…,"cpu":…,"uptime":…,"ts":…}  every MQTT_STATS_INTERVAL s (0 = off)
unifi/maintenance/set/report     ← any                            (device profile report of the site, in the background)
unifi/maintenance/report         {"id":…,"kind":…,"outcome":…,"code":…,"responsibility":…,"summary":…}  retained head of the newest diagnostic report
```

`restart` exits cleanly and relies on something starting the daemon
again, so it is honoured only when the daemon knows it is supervised:
`UNIFI_SUPERVISED=1` (or `0` to refuse), otherwise detected —
Kubernetes, a container. A systemd unit has to say so: give it
`Restart=always` (`on-failure` does not start a process again after a
clean exit) and `Environment=UNIFI_SUPERVISED=1`, or the restart is
refused. A container without a restart policy is
detected as supervised, and a restart then stops it for good; set
`UNIFI_SUPERVISED=0` there. A `restart` within 30 seconds of the
daemon's start is refused too (logged as
`publisher.maintenance.restart_refused`), so a repeated or retained
command cannot restart it in a loop. The Home Assistant add-on refuses
it (see its documentation).

**Security.** Anyone allowed to publish on the broker can change the
log level and restart the daemon. Give the daemon's broker user an ACL
for `unifi/#` and the discovery prefix and nothing else, give consumers
publish rights only where they need them, and on a broker that cannot
be secured set `MQTT_MAINTENANCE: false`.

### Discovery

When Home Assistant announces itself (its MQTT birth message), the
daemon republishes discovery after `HASS_BIRTH_GRACETIME`. It listens on
`homeassistant/status` whatever `HASS_BASE_TOPIC` is — Home Assistant's
default birth topic does not follow the discovery prefix — or on
`HASS_BIRTH_TOPIC` if you changed the birth topic in the MQTT
integration's options.

Discovery configs are retained too. On start the daemon reads back what
is retained under the discovery prefix and clears the orphans among
them — but only ones **it published itself during this run** and has
since given up. A retained config it did not publish is never cleared,
however exactly it matches this daemon's own shape: two instances
bridging two different UniFi consoles to one broker under one
`MQTT_TOPIC` emit byte-identical config topics, `unique_id`s,
availability topics and state topics for the whole site plane, so
"looks like mine" would delete the other console's entities. Those
configs are logged with their topics, in one of two lines. A config
whose source reported on this run is logged as
`coordinator.reconcile_unclaimed`, for an operator who runs no second
console to clear with one empty retained publish each. A config whose
source did **not** report — a console unreachable at start-up, rotated
credentials, a controller mid-upgrade — is logged as a warning,
`coordinator.reconcile_unclaimed_unready`, and is explicitly **not**
safe to clear: it may be this daemon's own live entity, missing from the
announced set only because nothing announced it yet. Clearing that one
deletes a live entity and its history. `HASS_CLEANUP: false` disables the
sweep entirely.

One retained config per entity is a deliberate choice, not a leftover:
Home Assistant also accepts a single "device bundle" config per device,
and two consoles that cannot be told apart would then replace each
other's whole entity set instead of overwriting it entity by entity. The
reasoning, and the condition under which that could change, is in
[`CONCEPT.md`](CONCEPT.md#66-one-config-per-entity-not-a-device-bundle).

Status items are retained, command items are not. **Retained commands
are ignored on purpose**: a stale `mosquitto_pub -r` would otherwise
power-cycle a port every time the daemon starts.

The full specification, including why each choice was made, is in
[`CONCEPT.md`](CONCEPT.md#5-mqtt-topic-layout).

## Diagnostic web UI

`WEB_ENABLE: true` serves a small read-only page: the broker link, every
poll loop with its age, which classic capabilities are live, site
health and WLANs, all devices with statistics and PoE draw, and the
published clients — the dashboard every go-*2mqtt bridge shares, live
over Server-Sent Events, in German or English, light or dark. In the
Home Assistant add-on it is the sidebar panel.

It binds to `127.0.0.1:8080` by default. Set `WEB_USER` and
`WEB_PASSWORD` (both or neither) before binding it anywhere else.

Without these credentials the page answers requests for its IP address,
`localhost` and the name in `WEB_BIND`, and any other name gets a `403`.
Opened by a name (`http://nas.local:8080`) or through a reverse proxy
without credentials it needs one of these lists (env: comma-separated):

| Key | Holds |
|---|---|
| `WEB_ALLOWED_HOSTS` | the names the page is opened by, without port |
| `WEB_TRUSTED_PROXIES` | addresses or CIDR prefixes of proxies that sign their users in and pass the browser's `Host` header on; they may name any host |
| `WEB_ALLOWED_PEERS` | addresses or CIDR prefixes that may connect at all, with and without credentials; empty means every address |

`WEB_ALLOWED_PEERS` includes loopback only when it is listed: add
`127.0.0.0/8` when something on the same host or in the same container asks
the page. The Home Assistant add-on sets the last two itself: its page
serves Ingress only, unless `web_user` and `web_password` are set.

## Diagnostic reports

Every start, every failed poll of the console (the device poll's first
outcome too), every switch of the classic layer that takes a capability
down, and every refused or failed command leaves a **diagnostic report**:
the steps with their typed errors (the console's HTTP status and error
identifier, the broker's reason code), and the debug log of exactly that
operation — whatever `DEBUG` is set to. A fixed table of codes reads it
into a diagnosis with who acts and what to try. The web UI lists the
reports under **Diagnostics**; "Open issue" opens the bug form prefilled
and copies the report for pasting. No variant carries the API key or a
password — they are masked on the console log too; the public one also
hashes the console's and the broker's host, the logins, the site, the
networks and SSIDs, this computer's name and home directory, and the
devices' MACs, names and addresses.

For a device with missing or wrong values, **Create device profile**
covers the whole site: every adopted device with its type, features,
ports, radios and statistics and what the bridge makes of each (curated,
generic for a type the bridge does not know, skipped for a device the
console marks unsupported, unknown for a feature it does not interpret),
the classic layer's capabilities, and the clients **as counts only** — by
type, guest state, VLAN and uplink device, published or filtered; no
client's name, MAC or address. A **learn recording** captures every value
that changes at the polls while you act, with your notes. It only
listens, so it sees a change at the next device poll. Both go into the
*Device support* issue form.

The newest 20 reports per kind are kept in `$UNIFI_DATA_DIR/diagreports`
(the add-on: `/data/diagreports`), else
`$XDG_STATE_HOME/unifi2mqtt/diagreports` or
`~/.local/state/unifi2mqtt/diagreports`; without a writable directory
they stay in memory. The image keeps them in `/data`; mount a volume
there. `--once` keeps no reports.

| Code | Who acts | Meaning |
| --- | --- | --- |
| `console-unreachable` | network | the console did not answer |
| `console-tls` | you | the console's certificate was refused (`CA_FILE`, `VERIFY_TLS`) |
| `api-key-refused` | you | the console answered 401 to `API_KEY` |
| `capability-forbidden` | you | 403: the key's admin lacks the permission |
| `integration-api-missing` | you | no Integration API: UniFi Network too old for it, or `HOST` is no console |
| `site-not-found`, `site-reserved` | you | `SITE` names no site, or one whose reference is a reserved topic level |
| `rate-limited` | you | the console keeps answering 429 |
| `console-server-error` | console | the console answered with a 5xx |
| `console-bad-response` | bridge | the console's answer could not be used |
| `console-version-untested` | you | UniFi Network is older than the verified 10.5 (the start succeeds) |
| `classic-login-failed`, `classic-2fa-required` | you | the classic layer could not log in |
| `capability-unavailable` | you | a command needs the classic layer, which is off or degraded |
| `command-target-unknown` | you | a command names a device, port, client or SSID the bridge has not published since its start (unblocking a client in `CLIENTS.INCLUDE_MACS` is allowed without that) |
| `command-refused` | console | the console refused a command (its answer is in the report) |
| `command-queue-full` | you | too many commands at once |
| `command-expired` | your network | a command waited more than two minutes for the console and was dropped |
| `config-invalid`, `command-unroutable`, `mqtt-*`, `internal` | — | shared by all bridges (go-bridgeui) |

## Security notes

- With controls off, a **read-only** UniFi admin is enough for the API
  key. That is the recommended setup.
- `VERIFY_TLS` is off by default because consoles serve a self-signed
  certificate on their LAN address. `CA_FILE` is the better fix: it
  turns verification on, whatever `VERIFY_TLS` says, and trusts the
  console's own certificate. `HOST` must be a name or address that
  certificate carries.
- The broker connection is plaintext unless `MQTT_TLS` is on. For a
  broker with a private CA set `MQTT_TLS_CA` to its PEM bundle — the
  broker-side counterpart of `CA_FILE`, except that it replaces the
  system roots rather than adding to them. `MQTT_TLS_INSECURE` turns
  verification off altogether; it is an explicit opt-in, logged as a
  warning at every start, and refused together with `MQTT_TLS_CA`.
- **Whoever can publish to your broker can restart your network
  hardware** once controls are enabled, and restart this daemon or
  change its log level through the maintenance topics. Use a broker
  ACL; see [Maintenance topics](#maintenance-topics).
- Credentials never reach a log line, an error message, the web UI or an
  MQTT payload.

## Development

```sh
make setup   # tooling + git hooks
make check   # vet + gofumpt + golangci-lint + race tests
make build   # -> bin/unifi2mqtt
```

Contributions must pass the same gates regardless of origin — see
[`AI_POLICY.md`](AI_POLICY.md) for the rules on AI-assisted
contributions, and [`CONCEPT.md`](CONCEPT.md) for the design rationale
behind anything that looks arbitrary.

## Related projects

- [go-mtec2mqtt](https://github.com/SukramJ/go-mtec2mqtt) — the
  bridge this repository's layout, CI and add-on packaging began in
  (M-TEC inverter → MQTT).
- [go-mqtt](https://github.com/SukramJ/go-mqtt) — the dependency-free
  MQTT 3.1.1 / 5.0 client used here.

## License

MIT — see [LICENSE](LICENSE). [THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md)
names the modules the binaries link; [docs/provenance.md](docs/provenance.md)
says how files name their origin and where facts about UniFi come from.

This project is not affiliated with, endorsed by, or sponsored by
Ubiquiti Inc. "UniFi" is a trademark of Ubiquiti Inc.
