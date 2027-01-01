# Version 3.9.0 (2027-01-01)

## Changed

- Library updates: go-bridgeui v0.13.0, go-hamqtt v0.47.0,
  go-mqtt v1.10.1, go-ha-catalog v0.6.3.

## Fixed

- **The add-on waits for Home Assistant's MQTT service** when `mqtt_server` is
  empty and the service is not there yet, as after a power cut. It used to go on
  with `core-mosquitto` and no login until somebody restarted it.
- **The bridge waits for the console at start**: a console that does not answer
  yet, as after a power cut or its own update, is tried again after 1 s at
  first and at most every minute later. The bridge used to end when the retries
  of one request were used up, and the add-on could stay stopped. Refused
  credentials, an unknown `SITE` and a CA file that cannot be used still end the
  start. `--once` does not wait.
- **The web page starts first**, before the console and the broker, and says which
  of them is missing. Both are waited for beside each other. A taken web port no
  longer ends the bridge: it logs the error and tries again.
- **Presence after an outage.** A client that left while the bridge was stopped, or
  while the broker was away, becomes `not_home`; it used to stay `home` until it was
  seen again. The time in which the console did not answer no longer counts as
  absence, and a client keeps its SSID and its network while the classic layer or a
  detail request fails, so a filter does not show it as away.
- **What the broker did not accept is sent again**: configs, removed entities,
  subscriptions, `connected`, `info`. A device removed during an outage of the
  broker used to keep its entities. A broker that lost its store now also gets the
  entities of clients that are away.
- A device that leaves the site gets `online` `false`, also when it went while the
  bridge was stopped.
- An SSID that was deleted loses its switch and topics after three polls and two
  `REFRESH_STATIC`.
- **Site health is cleared after ten minutes without an answer** of the classic
  layer. The last values used to stand as live without end.
- **A command is not sent twice** when the console does not answer in time, and one
  that waited more than two minutes is dropped with a warning and a report
  (`command-expired`).
- Status topics of options that are switched off are cleared at the start.
- A failed poll is repeated after a minute at first. The hourly poll of ports,
  networks and SSIDs used to wait for its next turn.
- A read that runs into a timeout is repeated, and a console that lists no site at
  all is waited for at the start instead of being reported as a wrong `SITE`.
- The page keeps clients that are away, with the time they were last seen.
- The container image keeps the diagnostic reports in `/data`, a volume.
- **Two consoles on one broker need two `MQTT_TOPIC`**, as documented. With one
  name for both and the same site reference, each start now also shows the other's
  devices as unreachable and its clients as away, or clears them.
- The add-on stops with an error when the Supervisor does not answer at its start,
  instead of going on with empty settings.

# Version 3.8.0 (2026-12-30)

## Added

- **Add-on option `unifi_ca_file`** (`CA_FILE`): a PEM file with the console's
  certificate or the CA that signed it, in `/ssl` or `/share`. Setting it turns
  verification on, whatever `unifi_verify_tls` says; `unifi_host` must then be a
  name or address the certificate carries. A missing file stops the add-on at
  start with the file named in the log. Empty, the default, changes nothing.

# Version 3.7.0 (2026-12-30)

## Changed

- **Responses of the console have a size limit**: 8 MiB per response, 64 MiB
  for the lists of the classic API, counted after decompression. A larger one
  is an error of that poll.
- **A `Retry-After` of the console counts up to 15 minutes**, for a refused
  classic login up to 6 hours. A command ends after (`HTTP_RETRIES` + 1) ×
  (`HTTP_TIMEOUT` + 1 minute), 280 seconds with the defaults and 15 minutes at
  most, and the next one runs.
- **`CA_FILE` turns the verification of the console's certificate on**,
  whatever `VERIFY_TLS` says. Until now it was not read while `VERIFY_TLS` was
  off, its default. **What to do** if the bridge no longer connects: name the
  console's certificate in `CA_FILE` and set `HOST` to a name or address it
  carries, or remove `CA_FILE`.
- **A command has to name something the bridge publishes**: block and
  authorize a client that passed the filters since the start, locate and
  restart a device of the site, power-cycle one of its PoE ports, switch an
  SSID the console has listed since the start. Anything else is refused as
  `command-target-unknown`. **What to know:** with `CLIENTS.ENABLE: false` no
  client is published, so a block command sent over MQTT, which worked there
  until now, is refused; there was no switch for it in Home Assistant. The
  bridge reads the list of connected clients, and a blocked client may be
  missing from it (not verified against a console). So a client named in
  `CLIENTS.INCLUDE_MACS`, and not in `EXCLUDE_MACS`, can be unblocked without
  having been published since the start. Home Assistant has a switch for such a
  client only if the broker still holds the one of the earlier run; it keeps that
  run's last value until the console lists the client again. Unblocking is its
  off command, or `false` on the client's `blocked` command topic. Any other client that is blocked while the bridge restarts
  may afterwards have to be unblocked on the console.
- **A device keeps its entities through a list that lacks it once**: they are
  removed when three device polls in a row did not list the device and two
  `REFRESH_DEVICES` have passed since the first of them. With the defaults that
  is two to three minutes after the first list without the device; it can take
  one more poll. A list without any device removes nothing; the log says
  `coordinator.device_list_empty`. A device that is new or back gets its
  entities at once instead of within the hour.
- **The number of clients that keep topics and entities is bounded**: 500, or
  twice `CLIENTS.MAX` if that is more, those away included. For a new client
  beyond it the one away the longest is removed. Clients in `INCLUDE_MACS` and
  clients blocked by a command are never removed. **What to do** if more than
  that should stay: raise `CLIENTS.MAX`, or name them in `INCLUDE_MACS`.

## Fixed

- **A command the classic API refuses counts as failed** (block a client,
  locate a device, switch an SSID): an error in the body of a 200, the form
  known from an expired session, is now read for commands too. An expired
  session is renewed and the command sent once more; any other error is logged
  and reported as `command-refused`. That a console reports other refusals in
  this form is not verified.
- Ids are escaped in every request path, and a request whose path has an empty
  or a dot segment is not sent.
- A device whose detail request failed keeps the entities of its ports and
  radios.
- **A published client stays `home` while the console lists it**, also when
  more clients join than `CLIENTS.MAX` allows. `MAX` now limits the new ones
  only.

# Version 3.6.0 (2026-12-30)

## Added

- **Who may open the web UI**: `WEB_ALLOWED_HOSTS` (names the page is opened
  by), `WEB_TRUSTED_PROXIES` and `WEB_ALLOWED_PEERS` (addresses or CIDR
  prefixes), also as `UNIFI_WEB_…` with commas.
- **Add-on options `web_user` and `web_password`** for opening the page by a
  mapped port.

## Changed

- **The page asks by which name it is opened**: without `WEB_USER` and
  `WEB_PASSWORD` it answers requests for its IP address, `localhost` and the
  name in `WEB_BIND`; any other name gets a 403 that says so. **What to do:** if
  you open it by a name (`http://nas.local:8080`) or through a reverse proxy,
  put that name into `WEB_ALLOWED_HOSTS`, or set a user and a password.
- **The add-on's page serves Ingress only** as long as no password is set, also
  when a host port is mapped. **What to do:** to open it by the port, set
  `web_user` and `web_password`; the sidebar panel then asks for them too.
- **`WEB_USER` and `WEB_PASSWORD` belong together**: with the web UI on and only
  one of them set, the bridge stops at start with a message. **What to do:** set
  both or neither.
- **The MQTT restart under systemd has to be switched on**:
  `<name>/maintenance/set/restart` is refused in a systemd unit that does not
  set `UNIFI_SUPERVISED`. **What to do:** give the unit `Restart=always` and
  `Environment=UNIFI_SUPERVISED=1`. Containers and Kubernetes are detected as
  before.
- **Diagnostic reports for an issue name less**: the public variant also hashes
  the names of networks and SSIDs, this computer's name and home directory, the
  names the page is opened by and the instance name, also when the
  configuration was refused. The classic session's cookies and CSRF token are
  masked in the log and in every report.
- The log warns with `web.open` when the page is open to the network without
  credentials; the bridge's own warning about it is gone. Failed logins are
  logged as `web.login_failed`, at most once a minute.
- Library updates: go-bridgeui v0.11.0: long log texts in a report are cut, an
  open page connects again by itself after a restart behind Ingress, state
  colours have more contrast; go-hamqtt v0.46.0: a state or a discovery config
  whose write ended with an error is sent again; go-mqtt v1.10.0.

## Fixed

- **The add-on has its own icon and logo.** It showed those of
  go-mtec2mqtt, the name "mtec2mqtt" included.

# Version 3.5.0 (2026-12-24)

## Changed

- **Heads and notices**: the heads of the files name "The go-unifi2mqtt
  Authors" (`AUTHORS`); `THIRD-PARTY-NOTICES.md` names the linked modules,
  `docs/provenance.md` has the rules and `script/headercheck` checks them.
  The release archives carry the notices, both images the licence too.
- **Comments, messages and pages**: statements about the UniFi APIs, Home
  Assistant, MQTT and this bridge checked and corrected, among them what an
  SSID filter does without the classic API.
- Library updates: go-bridgeui v0.7.1: a diagnostic report that could not be
  written to disk opens all the same, and the page gives the right advice for a
  command the bridge cannot route and for a finished recording;
  go-hamqtt v0.45.1, go-ha-catalog v0.6.2, go-mqtt v1.9.2.

## Fixed

- **A refused API key no longer ends the running bridge**: when the console
  answered 401 or 403 while the bridge was running, also only for the
  classic account, the bridge stopped. Now it keeps running, sets
  `<name>/connected` to 1 while the device list is refused, reports the
  reason and tries again, less and less often, at least every 15 minutes. A
  refusal of the classic account only affects what needs that account. A
  wrong key at startup still ends the bridge with a message.
- **Classic features come back by themselves**: one failed request of the
  classic API, or a failed login at startup, switched site health, client
  details, PoE wattage and the classic controls off until the next restart.
  They are now tried again after a minute, later every 30 minutes, and
  their entities are announced once they work. After a login the console
  refused (wrong password, two-factor authentication, too many attempts) the
  bridge waits longer, 15 minutes up to 6 hours, and rejects classic commands
  with that reason meanwhile, because UniFi OS locks an account after too
  many failed logins; restart the bridge to log in at once. While the
  client details are missing, the signal strength is cleared and the blocked
  state is left as it was instead of going to "not blocked"; the locate
  switch keeps its state in the same way.
- **PoE wattage of a port that delivers no power**: `port/<idx>/poe/power_w`
  kept the last value when the device on the port was unplugged or switched
  off. The topic is now cleared.
- **`MQTT_PORT: 1883` with `MQTT_TLS: true`**: the bridge silently used 8883.
  A port that is set is now used as it is, with a warning at startup for
  this combination. **What to do:** if your `config.yaml` or your
  environment sets port 1883 together with TLS and your broker speaks TLS on
  8883, remove `MQTT_PORT` or set it to 8883; a `config.yaml` made from the
  template has the line `MQTT_PORT: 1883`. The Home Assistant add-on behaves
  as before: the default port 1883 becomes 8883 with TLS switched on.
- **`config-template.yaml`**: with the template's values, `CONTROLS.ENABLE:
  true` was refused, because `DEVICE_LOCATE` was on without the classic API.
  `DEVICE_LOCATE` is now off and `GUEST_AUTHORIZE` on, the same as without
  those lines. An existing `config.yaml` is not affected.
- **Credentials in the image build**: `docker build` in a working copy put
  `*_cred` files, `.env` and `config.yaml` into a layer of the build stage.
  They are left out now. The final image never contained them.
- **Gateways of an unknown model**: a gateway whose model name the bridge
  does not know was shown as a switch or access point. The console's own
  statement now counts; the `type` in the device's attributes becomes
  `gateway`.
- **Home Assistant restart with an empty broker**: after Home Assistant's
  birth message only the devices were announced again. Clients, SSID
  switches and site health now are, too.
- **Signal strength**: for a client without a `signal` value the bridge
  published `rssi`, a positive number that is not dBm. It now publishes no
  signal strength for such a client.
- **Classic controls on consoles that send the CSRF token only in the
  session cookie**: the bridge sent the whole cookie as the token. It now
  reads the token from the cookie, and takes over a renewed one.
- **Classic account with two-factor authentication on UniFi OS**: the
  console's answer (HTTP 499) was reported as a failed login. It is now
  reported as what it is.
- **`script/capture-fixtures.sh`**: from the fourth subnet on, several
  subnets got the same replacement addresses, as did all IPv6 addresses, and
  the 256th MAC address was not valid. Every address now gets its own.

# Version 3.4.0 (2026-12-20)

## Added

- **"Open issue" prefills more** (go-bridgeui v0.7.0): besides the title
  and the report, the issue form gets the bridge's version, the
  installation (bug report) and the model (device support).
- **Reports over MQTT** (go-hamqtt v0.45.0, go-bridgeui v0.6.0):
  `<name>/maintenance/set/report` (any payload) cuts the site's device
  profile without the web UI, and `<name>/maintenance/report` carries the
  retained head of the newest report (code, who acts, summary) for a Home
  Assistant notification. Both follow `MQTT_MAINTENANCE`.
- **Diagnostic reports** (go-bridgeui `diagreport`). Every start, every
  failed poll of the console (and the device poll's first outcome), every
  capability the classic layer loses, and every refused or failed command
  leaves a report: steps with typed errors (the console's HTTP status and
  error identifier, the broker's reason code), the target as the poll
  after a command saw it, and the debug log of exactly that operation,
  whatever `DEBUG` says. A diagnosis reads it into a stable code with who
  acts and what to try (17 UniFi codes, e.g. `api-key-refused`,
  `console-tls`, `classic-login-failed`, `command-refused`; README
  *Diagnostic reports*). A start on an older UniFi Network is reported as
  `console-version-untested`, one whose classic login failed with the
  login's code. The web UI's new **Diagnostics** section lists them,
  downloads both variants and opens the issue form prefilled. The API key
  and the passwords are in no variant — and are now masked on the console
  log too; the public variant hashes the console's host, the site and the
  devices' MACs, names and addresses. Kept: the newest 20 per kind in
  `$UNIFI_DATA_DIR/diagreports` (add-on `/data/diagreports`), else the XDG
  state directory.
- **Device profile and learn recording** for the site: every adopted
  device with its type, features, ports, radios and statistics and what
  the bridge makes of each (unknown features and types are listed as
  such), the classic layer's capabilities, and the clients as counts only
  (by type, guest state, VLAN and uplink, published or filtered — no
  client's name, MAC or address); and a recording of every value that
  changes at the polls while you act, with your notes. New issue form
  *Device support* (`device_support.yml`, also in German).
- Bug report form: a *Diagnostic report* field; with the pasted report the
  debug log and the site inventory are not needed (AI_POLICY.md updated).

## Changed

- Dependency: `github.com/SukramJ/go-bridgeui` 0.7.0 (was 0.4.1).
- Dependency: `sukramj.dev/go-hamqtt` 0.45.0 (was 0.44.0).
- The console's log records carry `subject=console`, the classic layer's
  `subject=classic`, a command's its target.
- Issue guard pinned to `SukramJ/.github` v1.1.0, which accepts the
  diagnostic report instead of the two files.

# Version 3.3.0 (2026-12-13)

## Changed

- Dependency: `sukramj.dev/go-hamqtt` 0.44.0 (was 0.42.0).
- Dependency: `sukramj.dev/go-ha-catalog` 0.6.1 (was 0.5.0), built against Home Assistant 2026.12.2.
- Dependency: `sukramj.dev/go-mqtt` 1.9.1 (was 1.9.0).
- Dependency: `github.com/SukramJ/go-bridgeui` 0.4.1 (was 0.4.0).
- The 32-bit (armv7) add-on, container image and release archives are no longer built.
- Built with Go 1.27.5.

# Version 3.2.0 (2026-12-02)

## Changed

- Dependency: `sukramj.dev/go-mqtt` 1.9.0 (was 1.8.0).
- Dependency: `sukramj.dev/go-hamqtt` 0.42.0 (was 0.41.0).
- Dependency: `sukramj.dev/go-ha-catalog` 0.5.0 (was 0.4.0).
- `unifi/maintenance/set/restart` is refused within 30 seconds of the
  daemon's start (logged as `publisher.maintenance.restart_refused`), so
  a repeated command cannot restart a supervised daemon in a loop.
- The startup cleanup of retained Home Assistant discovery configs
  (`HASS_CLEANUP`) subscribes `<HASS_BASE_TOPIC>/+/+/config` and
  `<HASS_BASE_TOPIC>/+/+/+/config` for its few seconds instead of
  `<HASS_BASE_TOPIC>/#`, and reads only retained configs. What it clears
  is unchanged.
- A publish refused while the broker connection is down no longer counts
  toward opening the MQTT circuit breaker, so the first publishes after
  a reconnect are no longer refused.
- A `set` command whose value is wrapped and empty or blank
  (`{"val":""}`, `{"val":"  "}`) is now dropped like an empty payload
  (logged at debug as `publisher.command.empty_set`), and a wrapped
  string value loses its leading and trailing spaces, as a plain payload
  already did.
- **Home Assistant's birth is heard on `homeassistant/status` whatever
  `HASS_BASE_TOPIC` is.** Home Assistant announces itself there by
  default also under another discovery prefix; with a non-default
  `HASS_BASE_TOPIC` the daemon listened on `<HASS_BASE_TOPIC>/status` and
  never heard that birth. The add-on's default prefix is unaffected. If
  you had moved Home Assistant's birth topic to `<HASS_BASE_TOPIC>/status`
  to match, set `HASS_BIRTH_TOPIC` to that topic.
- New option `HASS_BIRTH_TOPIC` (add-on: `hass_birth_topic`): the topic
  Home Assistant announces itself on. Unset means Home Assistant's
  default, `homeassistant/status`; set it only if you changed the birth
  topic in the MQTT integration's options. A value with `+`, `#` or NUL
  is refused at startup.
- On every (re)connect to the broker the MQTT circuit breaker is closed
  again, so publishes a connection drop failed cannot keep refusing the
  first publishes on the new connection.

# Version 3.1.0 (2026-10-27)

## Changed

- **The web UI follows Home Assistant's look** (go-bridgeui 0.4.0). In the
  add-on panel it takes Home Assistant's live theme — colours, light/dark
  mode and card style, custom themes included — and hides its own toggle.
  Opened directly it uses Home Assistant's default light and dark palettes,
  following the system preference, instead of the former navy theme.
- **Add-on sidebar title** is now `UniFi` instead of `go-unifi2mqtt`.

# Version 3.0.0 (2026-10-26)

TLS to the MQTT broker, with a private CA. **Breaking for anyone who set
`MQTT_SSL` or `MQTT_SSL_INSECURE`; the Home Assistant add-on had neither
option and needs nothing.**

## Breaking

- `MQTT_SSL` / `MQTT_SSL_INSECURE` (and `UNIFI_MQTT_SSL` /
  `UNIFI_MQTT_SSL_INSECURE`) were renamed to `MQTT_TLS` /
  `MQTT_TLS_INSECURE`. **Migration: rename the keys; the values stay the
  same.** A config or environment that still sets an old key — whatever
  its value — is refused at startup with a message naming the new key,
  because silently ignoring `MQTT_SSL: true` would connect in plaintext.
- `MQTT_SERVER` must be a bare host name or IP address. A scheme
  (`tls://…`), a port (`broker:8883`) or a path is refused at startup;
  none of them ever produced a working broker URL.

## Added

- The web UI is now [go-bridgeui](https://github.com/SukramJ/go-bridgeui),
  the dashboard every go-*2mqtt bridge shares: live over Server-Sent
  Events instead of polling, light/dark theme, the configuration
  (without secrets) under System, the loops' failures and unavailable
  capabilities as recent problems, and devices and clients as tables
  (filterable from ten rows on). It stays read-only. `GET /api/state` is
  gone; the page's API is go-bridgeui's (`/api/status`, `/api/snapshot`,
  `/api/events`, …), and `/api/health` stays a liveness probe.

- `MQTT_TLS_CA`: a PEM CA bundle the broker's certificate is verified
  against, for brokers with a private CA. It replaces the system roots
  for the broker connection (unlike the console's `CA_FILE`, which adds
  to them). A missing or unusable file stops the daemon at startup with
  the file named; together with `MQTT_TLS_INSECURE` it is a configuration
  error.
- Home Assistant add-on: `mqtt_tls`, `mqtt_tls_insecure` and
  `mqtt_tls_ca` options, with `/ssl` and `/share` mapped read-only so a
  CA such as `/ssl/ca.crt` can be named. When the broker comes from the
  Home Assistant MQTT service and that service announces TLS, the add-on
  now connects via TLS.
- An IPv6 literal in `MQTT_SERVER` now yields a valid broker URL.

## Changed

- Updated go-mqtt to v1.7.0 (`NewClientTLSConfigWithCA`).
- A warning when `MQTT_TLS_CA` is set while `MQTT_TLS` is off, and the
  `MQTT_TLS_INSECURE` warning now points at `MQTT_TLS_CA`.

# Version 2.1.0 (2026-10-12)

Maintenance release. **Nothing changes on the wire or in Home Assistant;
there is nothing to do.**

## Changed

- Updated go-hamqtt to v0.37.0. The release adds scoped discovery findings
  and a containment step that withholds only failing components of a
  device document instead of the whole document. This daemon publishes
  per-entity discovery configs, not device bundles, so it does not use
  them; the published payloads are unchanged.

## Security

- Built with Go 1.27.2, which fixes Go standard-library vulnerabilities
  (net/http and HTTP/2, crypto/tls, net/textproto, html/template). The
  builder images (`golang:1.27.2-alpine`), `go.mod`, CI, the CodeQL
  workflow and the release workflow all use it.
- golangci-lint v2.14.0 (reads Go 1.27.2's export data).

# Version 2.0.1 (2026-10-06)

A fix for the 2.0.0 upgrade. **Updating repairs every affected
installation by itself; there is nothing to do.**

## What was wrong in 2.0.0

2.0.0 said Home Assistant users need to do nothing, and that was only
true for the objects the daemon saw in its first poll after the upgrade.
A client — phone, laptop, tablet — that was **away while 2.0.0 started
for the first time** kept its 1.x discovery configs, whose only
availability topic was `unifi/bridge/status`. 2.0.0 no longer writes that
topic and clears it on start, and Home Assistant treats a topic that
carries nothing as "not available". So that client's tracker showed
`unavailable` instead of `not_home`, its blocked switch and authorize
button were `unavailable` too, and a client that never came back stayed
there for good: the orphan check did not recognise the 1.x configs as
this daemon's, so it neither cleared nor reported them. The same applied
to a device or SSID that was removed from the console while the daemon
was stopped, and to an entity whose option had been switched off.

A client that came back home while 2.0.0 was running repaired itself,
because it was then announced in the new layout.

## What 2.0.1 does

Once on every start (for the life of the 2.x line, beside the existing
1.x clean-up), after each part of the console has answered, the daemon
reads back the Home Assistant configs it wrote in the 1.x layout and
that the first poll did not already replace:

- **A client that is away is moved to the new topics** with its
  identity, name and history unchanged, and shown as **`not_home`** —
  available, exactly as 1.3.0 showed an away client. Its IP address and
  signal sensors stay unavailable while it is away, as in 1.x. Its
  blocked switch keeps the last value 1.x recorded.
- **A device or SSID the console no longer has**, a port or radio that is
  gone, and an entity whose option or source is now switched off (for
  example `CLASSIC_ENABLE: false` for the site-health sensors) is
  **removed** from Home Assistant, with a `coordinator.migration_retracted`
  log line naming the object, the reason and the topics.
- Their leftover 1.x status topics are cleared with the rest.

Only configs this instance wrote are touched: this bridge's `unique_id`
and device identifier, availability only on `<MQTT_TOPIC>/bridge/status`,
and state and command topics under its own `MQTT_TOPIC` **and** site. A
second instance under another `MQTT_TOPIC` or another site, hobbyquaker's
Node.js `unifi2mqtt`, and every other integration are left alone. This
works whether you update from 1.3.0 or from 2.0.0, and does not need
`unifi/bridge/status` to still exist. A start with nothing of the 1.x
layout left does nothing.

Client availability is unchanged from 2.0.0 and from 1.3.0: a client's
tracker, blocked switch and authorize button depend only on the daemon
(`unifi/connected`), its IP address and signal sensors also on the client
being home (`…/client/<mac>/online`).

# Version 2.0.0 (2026-10-06)

A breaking release: the MQTT tree moves to the
[mqtt-smarthome 2.0](https://github.com/mqtt-smarthome/mqtt-smarthome/blob/master/SPEC.md)
convention, which all six projects of this family adopt together
(openccu-loom ADR 0083). Every topic and every status payload changes,
there is no compatibility switch, and anything that reads the raw topics
— Node-RED flows, dashboards, scripts — has to move. The README lists
the old and the new topics side by side ("Upgrading from 1.x").

**Home Assistant users need to do nothing.** No `unique_id`, device
identifier, entity_id seed or discovery config topic changed — the whole
fleet is held to the frozen 1.3.0 rendering by a test — so every entity
keeps its history, area, name and automations and simply re-points to
the new topics.

## The new layout

- `<name>/<function>/<item...>`, `<name>` being `MQTT_TOPIC` (default
  `unifi`): status items under `unifi/status/<site>/…`, commands on the
  same item path under `unifi/set/<site>/…`.
- Every status item is `{"val": …, "ts": …, "lc": …}`: `ts` when the value
  was observed, `lc` when it last changed, integer milliseconds. `ON`/`OFF`
  are now JSON booleans, numbers are JSON numbers, states keep their
  English token (`ONLINE`, `UP`, `home`, `ok`).
- `unifi/bridge/status` (`online`/`offline`) is replaced by
  `unifi/connected`: `0` from the Last Will and on a clean stop, `1` while
  the broker is reachable but the console does not answer the device
  poll, `2` while it does. Entities are available at `2`.
- `unifi/bridge/info` is replaced by `unifi/info` (`name`
  `go-unifi2mqtt`, `version`, `spec`, `go`, `host`, `pid`, `started`,
  `maintenance`, plus `site`, `site_id`, `application_version` and the
  console's host as `console_host`).
- `unifi/bridge/error` moves to `unifi/status/bridge/error`, still not
  retained, as a status object whose `val` is `{"loop", "error"}`.
- New `online` items (`true`/`false`) for every device and every client;
  entities read them as their second availability entry instead of
  templating the `state` topic.
- Values are published on change and replayed unchanged after every
  broker reconnect. The forced republish every `FORCE_REPUBLISH` seconds
  is gone; the key is ignored if still set.

## Commands

`cmd/locate/set`, `blocked/set` and `enabled/set` become `cmd/locate`,
`blocked` and `enabled` under `unifi/set/<site>/…`; `cmd/restart`,
`port/<p>/cmd/power_cycle` and `cmd/authorize` keep their item path. A
plain value and `{"val": …}` are both accepted. Switches take
`true/false`, `on/off`, `1/0`, `yes/no` in any case and **reject anything
else** (1.x read an unknown payload as "off"). Empty and retained
messages are ignored, so **`cmd/authorize` no longer accepts an empty
payload** — send `{}` for the site default or `{"minutes": n}`. A
rejected or failed command is logged at warn with its topic and payload.

## Maintenance topics

New and on by default (`MQTT_MAINTENANCE`, `MQTT_STATS_INTERVAL`, also
add-on options `mqtt_maintenance` and `mqtt_stats_interval`):
`unifi/maintenance/set/loglevel`, `unifi/maintenance/set/restart` (a
graceful stop and exit 0, honoured only when the daemon is supervised —
`UNIFI_SUPERVISED`, else systemd, Kubernetes or a container is detected)
and `unifi/maintenance/stats`. **Anyone allowed to publish on the broker
can then restart the daemon or change its log level**; use broker ACLs,
or switch the topics off. The Home Assistant add-on refuses the restart:
the Supervisor only restarts an add-on through its Watchdog switch, which
is off by default — restart it from Home Assistant instead.

## Possible hard failures on upgrade

- A site whose reference is `bridge`, `alarm`, `security`, `system` or an
  mqtt-smarthome function name (`connected`, `status`, `set`, `get`,
  `info`, `meta`, `maintenance`) is refused at start.
- An `MQTT_TOPIC` starting with `$` is refused.

## Migration

On every start the daemon clears what 1.x left retained under its own
name: `bridge/status`, `bridge/info`, the site's health items, and the
1.x items of every device, client and SSID it polled from its own console
in that run — exact 1.x shapes only, never a prefix match, never another
name or site. An object not seen in a run keeps its old topics until a
later start sees it.

## `MQTT_TOPIC` is the instance name

It is the only thing that keeps two instances on one broker apart: two
consoles or sites need two different names. The default `unifi` is also
the default of hobbyquaker's Node.js adapter `unifi2mqtt`; running both
on one broker needs one of them renamed.

## Library updates

- `go-hamqtt` 0.35.0 → 0.36.0 (the mqtt-smarthome building blocks:
  `topic.SmartHome`, the status-object encoding, `Runtime.SetConnected`,
  `CommandRouter.HandleSet`, `publisher.Instance`, `DetectSupervised`).

# Version 1.3.0 (2026-10-02)

A toolchain and dependency release. The daemon and the add-on image are
now built with Go 1.27.1, and the three libraries this bridge is built on
move to their Go 1.27 releases. There is no new feature and no
operator-visible behaviour change that we know of: nothing that reaches
the MQTT broker, Home Assistant or the add-on options moved.

**Nothing re-registers.** No `unique_id`, device identifier, entity_id
seed, topic or discovery payload changed, so every entity keeps its
history, its area, its name and every automation pointing at it.

## Built with Go 1.27.1

The binary, the Docker image and the Home Assistant add-on image are
built with Go 1.27.1 (the builder stage is `golang:1.27.1-alpine`), and
`go.mod` now requires Go 1.27.1. CI, the CodeQL workflow and the release
workflow use the same toolchain. If you build from source, you need Go
1.27 or newer.

## Library updates

- `go-mqtt` 1.5.1 → 1.6.0
- `go-ha-catalog` 0.2.1 → 0.3.0
- `go-hamqtt` 0.34.1 → 0.35.0

go-mqtt 1.6.0 and go-hamqtt 0.35.0 state, in their own changelogs, that
they require Go 1.27, that no exported signature and nothing on the wire
changes, and that go-hamqtt's discovery field table is regenerated from
catalog snapshot 2026.9.4 with only its provenance line changing, not a
field. The test suite, including the byte-for-byte discovery goldens,
passes on the new versions.

## Internal changes

These do not alter what the bridge publishes; they are listed so the
release notes account for the whole diff.

- The Go 1.27 `go fix` modernizers were applied across the coordinator,
  the Home Assistant layer and the UniFi clients (mechanical rewrites to
  current idioms).
- The coordinator no longer carries an injected clock. Its code paths
  read the real clock, and the time-dependent tests were rewritten to
  run on `testing/synctest`; many coordinator, discovery, publish, plane
  and reconcile tests were touched as a result, and some assertions were
  restructured around the new time source.
- `paginate` in the UniFi Integration API client is now a generic method
  of the client instead of a separate helper.

# Version 1.2.0 (2026-09-14)

The release that comes out of a full measurement of everything this
bridge puts on an MQTT broker: every discovery payload, every topic,
every identity string, pinned byte for byte and then corrected. Four
entities that were reporting something untrue now report the truth, two
failures that only showed up after a broker restart are gone, and the
discovery payloads gained an `origin` block.

**Nothing re-registers.** No `unique_id`, no device identifier and no
entity_id seed moved in this release, so every entity keeps its
history, its area, its name and every automation pointing at it.

Two things below change what you should expect from this bridge, and
both are worth reading before you upgrade: the stale-config sweep now
decides ownership differently, and this bridge deliberately publishes
no Home Assistant device bundle. They lead the notes for that reason.

## Stale-config cleanup only removes what this run published

The startup cleanup used to remove any retained discovery config that
*looked* like one of ours. Two UniFi consoles bridged to one broker
publish byte-identical config topics, unique ids, availability topics
and state topics for the whole site plane, so on such a setup "looks
like mine" meant one console's bridge deleting the other console's
entities out of Home Assistant — silently, because Home Assistant says
nothing when entities disappear with their retained configs.

The rule is now ownership by record: a config is removed only if **this
run of the daemon published that exact topic**. The cost is stated
rather than hidden — a config genuinely left behind by an *earlier*
run, for example from a device you removed while the bridge was not
running, is no longer removed either, because from the broker it is
indistinguishable from a second console's live entity. Those are
reported, never cleared, and **which of two log lines a config lands on
decides whether clearing it by hand is safe**:

- `coordinator.reconcile_unclaimed` (Info) lists configs this process
  did not publish *and whose source is up to date* — the class that
  would have announced them has reported in this run. If no second
  UniFi console shares this broker and MQTT root, each can be cleared
  with one empty retained publish.
- `coordinator.reconcile_unclaimed_unready` (**Warn**) lists configs
  whose source has **not** reported in this run, and names the silent
  classes. These are **not safe to clear**: they may be this daemon's
  own live entities, missing from the announced set only because their
  source is down. Fix the source, restart, and read
  `coordinator.reconcile_unclaimed` on a run where every source
  reported.

The split matters most at boot. Before it, the advice was
unconditional, so a controller that was unreachable for the first few
minutes of a run — rotated credentials, a controller upgrade, a
three-minute outage — could report **every retained config this daemon
itself publishes** as safely deletable. An operator following that log
would have deleted their own live entities, and their history with
them. `HASS_CLEANUP: false` still turns the whole sweep off.

## This bridge deliberately publishes no Home Assistant device bundle

Unlike its four sibling bridges, this one announces **one retained
config per entity** and no device bundle. Home Assistant also accepts a
single bundled config per device; that form was measured, built and
proved byte-equal — and then deliberately not published.

The reason is that two UniFi consoles cannot be told apart. The API's
`internalReference` is `default` on every console, so two consoles on
one broker produce byte-identical config topics, `unique_id`s,
`device.identifiers`, node ids and state topics. Under the per-entity
form they overwrite each other entity by entity; under a bundle they
would replace each other's **entire entity set** at once, so a
staggered upgrade of two consoles would delete a sibling's whole fleet.
And every candidate identity that *would* separate them re-registers
entities Home Assistant has already registered, orphaning their
history, areas and automations behind a new key.

An operator comparing this bridge against its siblings is not missing a
feature — the bundle is withheld on purpose. The decision is recorded
with notice rather than left to be re-derived. The condition that
would make the bundle possible is an identity that is per console,
stable across restarts and upgrades, known before the first publish,
and **outside both registry keys** (`unique_id` and
`device.identifiers`).

## `CONCEPT.md` §6.5 promised an ownership guarantee that does not exist

§6.5 stated ownership of a retained discovery config as a two-signal
payload test — the `unifi_` id namespace plus this bridge's
availability topic — and told the reader that rule is what stops two
UniFi consoles on one broker from deleting each other's entities.

That rule was removed earlier in this same release precisely because it
does **not** separate two consoles: this repository's own test measured
the guarantee to be false, and driven, one console's daemon deleted the
other's SSID switch out of Home Assistant. An operator who read §6.5
and concluded they were protected was reading a description of the
mechanism that deletes their entities. §6.5 now describes the claim
list that actually ships, and states its cost: genuine leftovers from
an older topic shape are reported, never cleared.

No behaviour changed here — the documentation was the defect.
**Anyone who made a two-console decision on the strength of the old
§6.5 should re-read it.**

## Devices, ports and the WAN can now report being *not* reachable

The `reachable` connectivity sensor matched the value `ONLINE` and
nothing at all on the ten other states a UniFi device can be in
(`OFFLINE`, `UPDATING`, `ADOPTING`, `ISOLATED`, …). A Home Assistant
binary sensor ignores a payload that matches neither of its two
configured values, so the sensor turned *on* when a device first
appeared and never turned off again — while staying *available*, so
nothing indicated the reading was stale. A connectivity sensor that
reported every device permanently reachable, whatever the console said.

The same shape affected each port's link sensor (which could not report
a link the console cannot read) and the site's WAN connectivity sensor.

All three now report both states. **Existing installations will see
these entities change value on the first poll after the upgrade** —
which, for anything that was actually offline, is the first correct
reading they have given.

## The Locate switch reflects the LED

Its state topic was never written by anything, so the entity sat at
`unknown` forever: a press worked, the LED came on, and the switch did
not move. The LED state is now read back from the console and
published.

A press also refreshes promptly again, as does an SSID toggle — both
were waking a poll loop that does not publish their state, so the
entity kept its old value until the next hourly poll.

## Two bridges on one broker: `MQTT_CLIENT_ID`

Two daemons with the shipped configuration both presented the client
identifier `unifi2mqtt-unifi`, and MQTT requires a broker to disconnect
the existing session when a second client presents the same identifier.
They evicted each other in a loop, neither published reliably, and
nothing in either log said why.

`MQTT_CLIENT_ID` (add-on: `mqtt_client_id`) sets it explicitly. Leaving
it unset keeps exactly the identifier your installation presents today,
so there is nothing to do unless you run two.

## Discovery payloads name their origin, and the site device has one name

Every discovery config now carries an `origin` block identifying
`go-unifi2mqtt` as the integration that announced it, which Home
Assistant shows on the device page. It is additive and keys nothing.

The synthetic "UniFi Site" device was announced under two spellings —
`UniFi Site <site name>` by the health sensors and
`UniFi Site <internal reference>` by the SSID switches — which Home
Assistant resolved by whichever config happened to arrive last. Both
now use the site's display name. **On most installations this changes
nothing visible**, because the two differed only in one letter's case
and the health sensors already wrote last; on a console whose display
name differs from its internal reference, the site device is renamed to
the display name. The registry keys never used the name, so nothing
re-registers.

Client devices also stop reporting an empty manufacturer and report
none instead — which is what Home Assistant already displayed.

## Two failures that only appeared after the broker came back

Both are invisible until the thing they fix happens, and both left the
fleet in a state nothing reported:

- **A broker that comes back without its retained store** — a restart
  without persistence, or a failover to a fresh node — now gets every
  class of discovery config again. Client and site-health configs were
  announced once per daemon run and would not have come back at all
  until the daemon itself was restarted; device and SSID configs would
  have come back on the hourly cycle.
- **The bridge availability marker is no longer lost to the circuit
  breaker.** A connection drop is exactly what trips the breaker, and
  the first thing a reconnected daemon does is announce itself online —
  which the tripped breaker refused. The retained marker stayed at the
  `offline` the Last Will had just written, and **every entity sat
  unavailable** while the daemon was demonstrably connected and
  publishing. Birth and death now bypass the breaker; everything else
  still goes through it.

## Under the hood

- `object_id` is no longer published. Home Assistant's MQTT discovery
  schemas drop keys a platform does not declare, and `object_id` is
  accepted by 0 of the 32 platforms on 2026.9; `default_entity_id`,
  which every payload already carried alongside it, is the seed that is
  actually read. The device Locate switch's seed also named the wrong
  domain (`button.…` on a `switch` entity) and is corrected — on a new
  installation it now gets the entity id it asks for.
- Eighteen button payloads carried two keys the button schema does not
  declare (`state_topic`, `optimistic`). Home Assistant dropped them on
  arrival and the buttons worked, so nothing visible changes; they are
  gone because a payload should say what it means.
- The state, command and birth/availability planes now publish through
  the shared `go-hamqtt` library, with the delivery guarantee stated
  explicitly rather than inherited: discovery and availability at
  QoS 1, state at QoS 0, exactly as before. `go-hamqtt` moves to 0.34.0
  and `go-mqtt` is at 1.5.1.
- Discovery stays **one retained config per entity**; see "This bridge
  deliberately publishes no Home Assistant device bundle" above for why
  the bundled form was measured and then withheld.

# Version 1.1.0 (2026-08-16)

A dependency release: the MQTT client library go-mqtt moves from 1.2.0
to 1.3.0, an audit release that fixed 42 findings from a full-codebase
adversarial review. No bridge code changed — everything below arrives
through the library.

## Reconnects are damped when the broker flaps

A connection that dies within ten seconds of coming up now counts as
flapping and reconnects with an exponentially growing delay instead of
redialling immediately — the pattern two instances fighting over one
ClientID (or a draining broker) produce, which previously turned into
a full-speed reconnect storm. A connection that was stable and then
drops still reconnects instantly, and an intentional shutdown no
longer risks a spurious reconnect racing the broker's own socket
close.

## The circuit breaker only trips on real broker trouble

Client-side validation errors (an invalid topic, a QoS the broker does
not allow) no longer count toward opening the circuit, so one bad
topic cannot block every healthy publish for the recovery window. The
breaker also discards outcomes of publishes that started before a
state change, and `unifi2mqtt.mqtt_breaker_state` transitions are now
delivered in order — the logged state always reflects broker health.

## Hardened wire handling

The client validates inbound frames strictly per MQTT 5.0 (malformed
broker traffic tears the connection down cleanly instead of being
carried along), QoS 2 exchanges recover when broker and client
disagree about an identifier, and payload buffers handed to Publish
may now be reused immediately — the library copies what it must keep
for a retransmit.

# Version 1.0.1 (2026-08-14)

A fix release for two things a German Home Assistant install surfaced,
plus the cleanup that makes stale entities disappear on their own.

## Entity ids stay English

Discovery seeded the entity_id with `object_id` alone. Home Assistant
Core deprecated that key in 2025.10 and removed it in 2026.4, so on a
current release nothing seeded the id and HA derived it from the
display name — which is translated. A `de` install ended up with
`sensor.cpu_auslastung`.

Both `object_id` and `default_entity_id` are published now, because
neither works everywhere on its own: the first is gone in current
releases, the second is not honoured reliably in older ones. The seed
is also readable rather than a MAC —
`sensor.unifi_sw_har_cpu_utilization`, not
`sensor.unifi_f492bf8394ba_cpu_utilization` — and slugs the way Home
Assistant itself does, so an umlaut loses its diaeresis (`Süd` → `sud`)
instead of expanding to `sued` and disagreeing with the id HA would
derive for the same name.

`unique_id` is unchanged, so the update orphans nothing. It also means
entities that already exist keep the ids they were given: Home
Assistant keys them by `unique_id`, so no update can rename them.
Delete the affected entities under Settings → Devices & Services →
MQTT and restart to have them recreated with English ids.

## Orphaned entities are removed

Until now the daemon could only clear entities it had seen appear and
disappear within one run. A discovery config left behind by an earlier
version, by a device removed while the daemon was stopped, or by a
filter that no longer matches, stayed retained on the broker — so Home
Assistant recreated the entity on every start and it sat there
unavailable forever, with nothing to say where it came from.

On start the daemon now reads the retained configs under the discovery
prefix and clears the ones it owns but no longer publishes. Ownership
requires two independent signals to agree: the `unique_id` has to be in
this project's namespace **and** the payload has to name this bridge's
availability topic. A second instance bridging another console to the
same broker under its own `MQTT_TOPIC` is therefore correctly seen as
somebody else's, and another integration's entities are never touched.

The sweep waits for each source to report before it will remove
anything of that kind. An empty announced set means "not polled yet"
until the device, client, WLAN or health poll says otherwise —
publishing nothing because a poll failed must never read as "these
entities are gone". A source that is switched off is the exception, and
deliberately so: turning `CLIENTS.ENABLE` off is a decision that those
entities should disappear.

`HASS_CLEANUP: false` (add-on: **Remove orphaned entities**) turns it
off.

## Add-on options are labelled

The add-on configuration page rendered every option as its raw
identifier — `controls_port_power_cycle` with no hint of what it does —
because `config.yaml` carries no labels and no translation files
existed. All 40 options now have a name and a description in English
and German.

# Version 1.0.0 (2026-08-14)

First release. A pure-Go daemon bridging a local UniFi Network
installation to MQTT, with Home Assistant auto-discovery.

Verified end to end against UniFi Network 10.5.67 on a 12-device site
with 121 clients.

## What it does

- **Devices** — state, reachability, uptime, CPU, memory, uplink rates,
  firmware and update-available, per-port link/speed/PoE, per-radio
  channel and TX retries.
- **Clients** — presence as `device_tracker`, IP, network and VLAN.
  Filtered by connection type, network, VLAN, SSID and MAC lists.
- **Site health** — WAN status, WAN IP, latency, throughput and client
  counts.
- **Controls** — restart a device, power-cycle a PoE port, authorize a
  guest, toggle the locate LED, block a client, switch an SSID.
- **Home Assistant discovery** — entities appear on their own, wired
  into the real topology: `via_device` links client → AP → switch →
  gateway.
- **Diagnostic web UI** — read-only status page, doubling as the
  add-on's Ingress panel.

Ships as a static binary, a distroless Docker image and a Home Assistant
add-on.

## Design decisions worth knowing

- **The official API comes first.** Everything runs on the documented
  Network Integration API (`X-API-KEY`, Network 10.5+). The undocumented
  classic API is opt-in and fills only the gaps it must: site health,
  per-client SSID and signal, PoE wattage, client blocking, WLAN
  toggles. If it fails, those capabilities switch off and the daemon
  keeps running — the difference between "site health is missing" and
  "the bridge is down".
- **Safe by default.** Clients, controls and the web UI are all off
  until you turn them on. A read-only UniFi admin is enough for the API
  key unless you enable controls.
- **The MAC is the identity.** Topics and Home Assistant `unique_id`s
  are keyed on the normalised MAC, never the API's UUIDs — those change
  on re-adopt or a controller restore and would orphan every entity
  along with its history.
- **Language changes nothing but labels.** `LANGUAGE: de` renames what
  you see; `entity_id`, `unique_id` and every topic stay English, so
  switching never re-creates an entity or loses history. Both
  `object_id` and `default_entity_id` are published, because Home
  Assistant removed the first in 2026.4 and does not honour the second
  reliably before that — with only one, some release derives the
  entity_id from the translated name.
- **Entity ids read like the network.** The seed is
  `<device>_<key>`, so an automation references
  `sensor.unifi_sw_har_cpu_utilization` rather than a MAC address.
- **Presence has a grace period.** A client stays `home` until absent
  for `AWAY_TIMEOUT` (default 300 s). Wireless clients vanish for a
  cycle while roaming between access points; flipping immediately makes
  every presence automation flap.
- **No optimistic state.** After a command the affected object is
  re-polled and the published state comes from the console, so a failed
  command snaps the entity back instead of lying.
- **Retained commands are ignored.** A stale `mosquitto_pub -r` would
  otherwise power-cycle a port every time the daemon starts.
- **Only changed values are published**, with a per-topic forced
  republish (`FORCE_REPUBLISH`, default 600 s). Measured on the
  reference site: 24 messages across three poll cycles instead of 1089.

## Requirements

- UniFi OS console or software controller, **Network 10.5+**.
- An MQTT broker.
- For the optional classic layer: a **local** UniFi admin account —
  not a Ubiquiti SSO login, and 2FA must be off.

## Notes for operators

- `unifi2mqtt --once` prints the full site inventory including each
  client's VLAN, without touching the broker. Use it to check filters
  before enabling client publication.
- `VERIFY_TLS` defaults to off because consoles serve a self-signed
  certificate on their LAN address. If you reach yours through a
  hostname with a trusted certificate, turn it on; `CA_FILE` is the
  other way to keep verification.
- Enabling controls means anyone who can publish to your broker can
  restart your network hardware. Use a broker ACL.
- Clients with no IP — about 14% on the reference site, mostly wired
  devices the console has not seen an address for — cannot match a VLAN
  filter and are skipped when one is set.

## Documentation

- [`README.md`](README.md) — quickstart, topic layout, security notes.
- [`config-template.yaml`](config-template.yaml) — every setting,
  documented inline.
- [`addon/DOCS.md`](addon/DOCS.md) — the Home Assistant add-on. Its
  configuration page is fully labelled in English and German.
- [`CONCEPT.md`](CONCEPT.md) — the design rationale, including why the
  API surface is split the way it is.
