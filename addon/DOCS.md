# go-unifi2mqtt — Add-on documentation

Bridges a local UniFi Network console to MQTT, with Home Assistant MQTT
auto-discovery. Devices, ports, radios, WLANs and — optionally —
network clients appear as entities on their own, wired into your actual
network topology.

## Prerequisites

- A UniFi OS console (UDM / UDM-Pro / UDR / UCG / UX / UniFi OS Server)
  or a software controller, reachable from your Home Assistant host.
- **UniFi Network 10.5 or newer** for the official Integration API.
  Older versions may work but are untested.
- An MQTT broker. Leaving `mqtt_server` empty makes the add-on use the
  broker the Supervisor already knows about (the MQTT integration or the
  core-mosquitto add-on).

## Getting started

1. UniFi Network → **Settings → Control Plane → Integrations** → create
   an API key. It is shown exactly once.
2. Fill in `unifi_host` and `unifi_api_key`.
3. Start the add-on. Devices appear in Home Assistant within a minute.

The API key inherits the permissions of the admin that created it. With
`controls_enable` off, a **read-only** admin is enough — and is the
recommended setup.

## What you get

| Object | Entities |
| --- | --- |
| Device | state, reachable, uptime, CPU, memory, uplink TX/RX, firmware, update available |
| Port | link, speed, PoE state |
| Radio | channel, TX retries |
| Client | presence (`device_tracker`), IP, signal (classic layer) |
| Site | WAN connectivity, WAN IP, latency, throughput, client counts (classic layer) |
| WLAN | enabled switch (classic layer, with controls on) |

Devices are linked by `via_device`, so Home Assistant draws the real
hierarchy: gateway → switch → access point → client.

## Options

### UniFi console

| Option | Default | Description |
| --- | --- | --- |
| `unifi_host` | — | IP or hostname of the console. Required. |
| `unifi_port` | `443` | `443` UniFi OS · `8443` software controller · `11443` UniFi OS Server |
| `unifi_api_key` | — | Integration API key. Required. |
| `unifi_site` | `default` | Site to bridge. |
| `unifi_verify_tls` | `false` | Verify the console's certificate. Off by default because consoles present a self-signed certificate on their LAN address. If you reach the console through a hostname with a trusted certificate, turn this on. |
| `unifi_ca_file` | *(empty)* | PEM file with the console's certificate or the CA that signed it, e.g. `/ssl/unifi-ca.pem`. **Turns verification on, whatever `unifi_verify_tls` says.** Empty: `unifi_verify_tls` decides. See [TLS to the console](#tls-to-the-console). |

#### TLS to the console

The add-on can read Home Assistant's `/ssl` and `/share` folders
(read-only), so a file placed there can be named in `unifi_ca_file`. It is
trusted in addition to the system's certificate authorities, for the
official and the classic API alike.

With `unifi_ca_file` set, `unifi_host` must be a name or IP address the
certificate carries as a subject alternative name; otherwise the console's
certificate is refused and the add-on does not start. A wrong path or a
file without a certificate stops the add-on at start too, with `CA_FILE`
and the file named in the log. (`CA_FILE`, `VERIFY_TLS` and `HOST` in the
log and in reports are the options `unifi_ca_file`, `unifi_verify_tls` and
`unifi_host`.)

### Classic API fallback

The official Integration API exposes no site health, no per-client SSID
or signal strength, no PoE wattage, no client blocking and no WLAN
toggle. Enabling this adds a cookie-session client against the classic
controller API to fill those gaps.

| Option | Default | Description |
| --- | --- | --- |
| `classic_enable` | `false` | Enable the classic client. |
| `classic_username` | — | A **local** UniFi admin (Settings → Admins). Not a Ubiquiti SSO account, and 2FA must be off — neither can be satisfied non-interactively. |
| `classic_password` | — | That account's password. |

> The classic API is undocumented and can change between controller
> releases. Everything it powers is optional: if the login fails, those
> capabilities simply stay unavailable and the add-on keeps running on
> the official API.

### MQTT

| Option | Default | Description |
| --- | --- | --- |
| `mqtt_server` | — | Broker host. **Leave empty** to use the Home Assistant MQTT service. |
| `mqtt_port` | `1883` | Broker port. |
| `mqtt_login` / `mqtt_password` | — | Broker credentials. |
| `mqtt_topic` | `unifi` | The instance name, first level of every topic (`unifi/status/…`, `unifi/set/…`, `unifi/connected`, `unifi/info`). **It is the only thing that keeps two instances on one broker apart**: two consoles or sites need two different names. The default `unifi` is also the default instance name of hobbyquaker's Node.js adapter `unifi2mqtt`; running both on one broker needs one of them renamed. |
| `mqtt_maintenance` | `true` | The mqtt-smarthome maintenance topics: `unifi/maintenance/set/loglevel` (`error`/`warn`/`info`/`debug`, not persisted), `unifi/maintenance/set/restart`, `unifi/maintenance/stats`, `unifi/maintenance/set/report` (any payload: the site's device profile report) and the retained `unifi/maintenance/report` (head of the newest diagnostic report, for a notification). See the security note below. |
| `mqtt_stats_interval` | `60` | Seconds between `unifi/maintenance/stats`; `0` switches them off. |
| `mqtt_client_id` | *(empty)* | Identifier presented to the broker. Empty means `unifi2mqtt-` + `mqtt_topic`. Set it when two instances share one broker — two clients on one identifier evict each other in a loop. |
| `mqtt_tls` | `false` | Connect to the broker via TLS. With the default `mqtt_port` 1883 the add-on then uses 8883. Switched on automatically when the broker comes from the Home Assistant MQTT service and that service announces TLS. See [TLS to the broker](#tls-to-the-broker). |
| `mqtt_tls_ca` | *(empty)* | PEM CA bundle the broker's certificate is checked against, e.g. `/ssl/ca.crt`. **Replaces** the system trust store for the broker connection. |
| `mqtt_tls_insecure` | `false` | **Dangerous:** accept any broker certificate. Only for a self-signed broker you control; prefer `mqtt_tls_ca`. Refused together with `mqtt_tls_ca`. |
| `hass_enable` | `true` | Publish Home Assistant discovery. |
| `hass_base_topic` | `homeassistant` | Discovery prefix. Only change this if you changed it in the MQTT integration too. |
| `hass_birth_topic` | *(empty)* | Where Home Assistant announces itself (its MQTT birth message). Empty means Home Assistant's default, `homeassistant/status`, whatever the discovery prefix. Set it only if you changed the birth topic in the MQTT integration's options. |
| `hass_cleanup` | `true` | On start, remove the discovery configs **this run of the add-on published and has since given up**. A config it did not publish itself is never removed, even one that looks exactly like its own — two UniFi consoles bridged to one broker publish indistinguishable configs, and removing the wrong one deletes another console's entities from Home Assistant with nothing in any log to say so. Leftovers from an earlier version or a removed device are therefore listed in the log (`reconcile_unclaimed`) instead of removed; see Troubleshooting. |

#### TLS to the broker

The add-on can read Home Assistant's `/ssl` and `/share` folders
(read-only), so a CA file placed there can be named in `mqtt_tls_ca`:
`/ssl/ca.crt`, or for example `/share/mqtt/ca.pem`. A wrong path, a file
without a certificate or a private key named by mistake stops the add-on
at start with the file named in the log. The certificate must be issued
for the name in `mqtt_server` — with the auto-discovered broker that is
the service host, usually `core-mosquitto`.

`mqtt_tls_ca` replaces the system trust store rather than adding to it:
with it set, the broker is trusted only if its certificate chains to
that file.

Since 2.0.0 the topics follow the mqtt-smarthome 2.0 convention:
status items under `unifi/status/<site>/…` as `{"val","ts","lc"}`
objects, commands under `unifi/set/<site>/…`, `unifi/connected`
(`0`/`1`/`2`) and `unifi/info`. The Home Assistant entities keep their
identities and move with it by themselves; flows and dashboards that read
the raw topics have to move. The old and new topics are listed side by
side in the project README ("Upgrading from 1.x"), and the add-on clears
the 1.x leftovers it owns on every start. A `unifi_site` whose reference
is `bridge`, `alarm`, `security`, `system` or an mqtt-smarthome function
name (`status`, `set`, `info`, …) is refused at start.

**`unifi/maintenance/set/restart` is refused in the add-on** (logged as
`publisher.maintenance.restart_refused`). The restart is a clean exit
that relies on something starting the process again, and for an add-on
that is only the Supervisor's Watchdog switch — off by default, and not
visible to the add-on. Restart the add-on from Home Assistant instead.
The log level and the statistics work as described.

> **Anyone who can publish to your broker can change the add-on's log
> level** through the maintenance topics, and restart your network
> hardware once controls are on. Give the add-on's broker user an ACL for
> `unifi/#` and the discovery prefix, and turn `mqtt_maintenance` off on
> a broker without authentication.

### Polling

| Option | Default | Description |
| --- | --- | --- |
| `refresh_devices` | `60` | Device list: state, firmware, update flag. |
| `refresh_clients` | `30` | Client list — sets presence latency. |
| `refresh_health` | `60` | Site health (needs `classic_enable`). |
| `refresh_static` | `3600` | Device details (ports, radios, uplinks) and the network/WLAN catalogues. These change rarely and cost one request per object, so they sit on a slow loop. |

### Clients and presence

**Off by default.** A busy network would otherwise create hundreds of
entities on first start — the reference installation has 121 clients.

A client is published only when it matches **every** non-empty filter.
Empty lists mean "no restriction on this dimension".

| Option | Default | Description |
| --- | --- | --- |
| `clients_enable` | `false` | Publish clients at all. |
| `clients_types` | `[WIRELESS]` | `WIRED`, `WIRELESS`, `VPN`, `TELEPORT`. |
| `clients_networks` | `[]` | Network names, e.g. `["LAN", "IoT"]`. |
| `clients_vlans` | `[]` | VLAN IDs, e.g. `[1, 20]`. |
| `clients_ssids` | `[]` | SSIDs. **Needs `classic_enable`** — the Integration API does not report a client's SSID. |
| `clients_include_macs` | `[]` | When set, **only** these MACs. This is an either/or: it bypasses every other filter, it does not add to them. With `controls_client_block`, a client named here can be unblocked even if the console has not listed it since the add-on started. |
| `clients_exclude_macs` | `[]` | Never published. Beats everything, including the allowlist. |
| `clients_exclude_guests` | `true` | Skip guest-network clients. |
| `clients_max` | `100` | Cap for new clients; reaching it logs a warning naming how many matched. A client already published keeps its place. Clients that left stay as `not_home`, up to 500 clients in all (twice `clients_max` if that is more); beyond that the one away the longest is removed, except those in `clients_include_macs`. |
| `clients_away_timeout` | `300` | Seconds a client may be absent before presence flips to `not_home`. Below `2 × refresh_clients` this flaps: wireless clients drop out for a cycle while roaming between access points. |
| `clients_signal_sensor` | `false` | Signal-strength sensor per wireless client. Needs `classic_enable`. |

**Example** — only the wireless clients on the IoT VLAN, never the
printer:

```yaml
clients_enable: true
clients_types: ["WIRELESS"]
clients_vlans: [20]
clients_exclude_macs: ["aa:bb:cc:11:22:33"]
```

Note that clients without an IP cannot be matched against a VLAN filter
and are therefore skipped — on the reference installation that is about
14% of them, mostly wired devices the console has not seen an address
for.

### Controls

`controls_enable` is the master switch; each control then decides
individually what Home Assistant may do.

| Option | Default | Needs classic | Entity |
| --- | --- | --- | --- |
| `controls_enable` | `false` | — | master switch |
| `controls_device_restart` | `true` | no | button per device |
| `controls_port_power_cycle` | `true` | no | button per PoE port |
| `controls_guest_authorize` | `true` | no | button per guest |
| `controls_device_locate` | `false` | **yes** | switch per device |
| `controls_client_block` | `false` | **yes** | switch per client |
| `controls_wlan_enable` | `false` | **yes** | switch per SSID |

Turning a classic-only control on without `classic_enable` is a startup
error rather than a silently dead entity. `controls_guest_authorize` and
`controls_client_block` act on published clients: they have no effect
while `clients_enable` is off.

A client has to be published since the add-on started, or have been at home when
it last stopped, before it can be blocked. Unblocking also works without that for a client in
`clients_include_macs` that is not in `clients_exclude_macs`. Its switch, if
Home Assistant still has one from before the restart, keeps its last value until
the console lists the client again; send the off command even if it already
shows off. Any other client that is
blocked while the add-on restarts may be missing from the console's list (not
verified against a console) and then has to be unblocked on the console.

> **Anyone who can publish to your broker can restart your network
> hardware.** Restrict write access with a broker ACL before enabling
> controls.

### Miscellaneous

| Option | Default | Description |
| --- | --- | --- |
| `web_enable` | `true` | Serve the diagnostic UI as an Ingress panel. |
| `web_user` / `web_password` | *(empty)* | Login of the page. Only needed to open it by a mapped port, see [The diagnostic panel](#the-diagnostic-panel). Set both or neither: with only one of them the add-on stops at start with a message naming the two keys. |
| `language` | `en` | `en` or `de`. Affects display names only — entity ids never change, so switching language never re-creates entities or loses history. The configuration page you are reading options on is translated too. |
| `debug` | `false` | Verbose logging. |

## The diagnostic panel

With `web_enable` on, the add-on adds a sidebar panel showing the broker
link, every poll loop with its age, which classic capabilities are live,
site health and WLANs, all devices with live statistics and PoE draw, and
the published clients (filterable from ten on). It is read-only: it
answers "is the bridge doing what it should?", nothing more.

Without `web_user` and `web_password` the page is served through Ingress
only. To open it by a port of its own, assign a host port to `8080/tcp` in
the add-on's Network tab **and** set both options; the sidebar panel then
asks for them too. On a mapped port without them the page answers every
request with `403`.

## Diagnostic reports

The panel's **Diagnostics** section lists a report for every start, every
failed poll of the console, every capability the classic layer loses and
every refused command — with the debug log of exactly that operation,
whether or not debug logging is on, and a diagnosis with what to try.
"Open issue" opens the bug form prefilled and copies the report; with it,
the debug log and the site inventory are not needed. For a device with
missing values, "Create device profile" (the whole site; clients as counts
only) and a learn recording go into the *Device support* form. The API
key and the passwords are never in a report; the public variant hashes the
console's and the broker's host, the logins, the site, the networks and
SSIDs, and the devices' MACs, names and addresses. The newest 20 reports
per kind are kept in `/data/diagreports`.

## Troubleshooting

**`401` on every request** — the API key is wrong or belongs to a
different console. Regenerate it under Settings → Control Plane →
Integrations. At startup the add-on stops with this error. If the console
refuses the key later on, the add-on keeps running, the entities become
unavailable, and it tries again at least every 15 minutes.

**`404` on `/proxy/network/integration/v1/…`** — the console's
UniFi Network has no Integration API, or `unifi_host` is no UniFi console.
Update to Network 10.5 or newer.

**Classic login fails with "Invalid username or password"** — UniFi OS
answers a rejected login with HTTP 403. Check that the account is a
**local** admin rather than a Ubiquiti SSO login, and that 2FA is off.
The add-on keeps running without it; only the classic-only features stay
unavailable. While the console does not answer, it tries the login again
after a minute, later every 30 minutes. A login the console refuses is
repeated after 15 minutes at the earliest and later every 6 hours, because
UniFi OS locks an account after too many failed logins. After you corrected
the account, restart the add-on to log in at once.

**TLS errors** — the console's certificate was refused. Either name the
console's certificate in `unifi_ca_file` and set `unifi_host` to a name or
address it carries, or turn `unifi_verify_tls` off **and** leave
`unifi_ca_file` empty to connect without verification. See
[TLS to the console](#tls-to-the-console).

**The panel opens, but shows no devices** — the add-on shows its page before
it has reached the console and the broker, and the page names the one that is
missing. It goes on by itself once both answer.

**Site health turns unknown** — the classic login has not answered for ten
minutes. The log and the report of the classic layer say why; the values come back
with the next answer.

**No entities appear** — check that `hass_enable` is on, the MQTT
integration is configured, and the log shows a successful broker
connect. The entities' configs are retained on the broker, so they are
there again after a Home Assistant restart.

**An entity is stuck and nothing publishes to it** — it may
be a leftover discovery config from an earlier run. The add-on does
**not** remove it: it cannot tell that config apart from a live entity of
a second UniFi console bridged to the same broker, so it names it in the
log instead, with the full topic.

Which log line it appears in decides what you may do about it, and the
difference matters:

- `coordinator.reconcile_unclaimed` — the source that would announce
  this entity **did** report on this run, and it still did not claim the
  topic. If you do not run a second console against this broker and MQTT
  topic root, these are safe to clear yourself. One empty retained
  publish per topic deletes the entity:

  ```sh
  mosquitto_pub -h <broker> -r -n -t 'homeassistant/sensor/unifi_.../state/config'
  ```

- `coordinator.reconcile_unclaimed_unready` (a warning) — the source
  that would announce these **has not reported on this run**: a console
  that was unreachable at start-up, rotated credentials, a controller
  mid-upgrade. **Do not clear these.** They may be this add-on's own live
  entities, whose source simply never answered; deleting them deletes
  the entity and its history out of Home Assistant, and it comes back
  only once the source recovers. The line names the silent classes as
  `silent_classes`. Fix the source, restart, and read the run where every
  source reported.

A related line, `coordinator.reconcile_partial`, says that not every
source reported within three minutes of start-up — the same condition,
seen from the other side.

Configs this run published itself and then gave up are still cleared
automatically, once the poll they belong to has reported.

**A device or client shows the wrong state after an outage** — a client that left
meanwhile becomes `not_home` after `clients_away_timeout`, counted from the
restart of the add-on or the return of the console. A device that left the site
becomes unavailable after about three minutes.

## Backup and updates

A Home Assistant backup that includes the add-on holds its options, with the API key
and the passwords, and the diagnostic reports. Everything else comes back from the
console. You can update from any release and skip others. Make a backup before an
update: it is the way back.

**Entity ids came out in German** — entities created before version
1.0.1 could pick up their id from the translated name. Home Assistant
keys entities by `unique_id`, so an update cannot rename them: delete
the affected entities (or the whole device) under Settings → Devices &
Services → MQTT, then restart the add-on. They come back with English
ids and translated display names.

**Site health is missing** — it needs `classic_enable`. The Integration
API's WAN endpoint returns only an id and a name.
