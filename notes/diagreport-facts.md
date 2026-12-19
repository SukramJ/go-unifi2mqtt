# Diagnostic reports — the signals (fact note)

Wave 5 of go-bridgeui `docs/concept-v1-diagnoseberichte.md`. What this
bridge can see when something fails, read from its own code (2026-12-19,
main `9f8dd25`); every code in `internal/diag/catalog.go` rests on one row
here. Line numbers are those of the branch `feat/diagreport`.

## Operations and their signals

| Operation | Where | Signal | Code |
| --- | --- | --- | --- |
| config load | `loadConfig` (`cmd/unifi2mqtt/main.go:733`) | `config.ErrInvalidConfig` with one issue per line | `config-invalid` |
| broker TLS | `mqttTLSConfig` (`main.go:779`) | go-mqtt `ErrInvalidCAFile` | `mqtt-tls` (step `mqtt-tls`) |
| console probe | `Client.Probe` (`internal/unifi/integration/client.go:108`) | 401/403 at once; else `unifi.ErrNoIntegrationAPI` wrapping the last prefix's error (new sentinel) | `api-key-refused`, `capability-forbidden`, `integration-api-missing`, or by the wrapped error `console-unreachable` / `console-tls` |
| site | `Client.ResolveSite` (`client.go:159`) | `unifi.ErrSiteNotFound` (new sentinel), the known references in the text | `site-not-found` |
| console version | `versionUntested` (`main.go:702`) | below 10.5: the start's finding `console-version`, warn — the start succeeds | `console-version-untested` |
| topics | `coordinator.CheckTopics` (`main.go:235`) | `ErrReservedSite`, `MQTT_TOPIC` errors | `site-reserved` |
| broker | `mqtt.ConnectWithRetry` (`main.go:440`) | retries until the context ends; a failure is the shutdown | `mqtt-*` (shared) |
| transport | `Transport.DoWithResponse` (`internal/unifi/transport.go:193`) | retries 5xx, 429 (Retry-After) and network errors `HTTP_RETRIES` times, logging `unifi.retry` at warn; then `*unifi.APIError{Status, Code, Message}` (`errors.go:97` maps 401/403/404/429 to sentinels), a `net`/TLS error, or `*unifi.DecodeError` for a 2xx body that does not decode (new, `transport.go:281`) | `console-unreachable`, `console-tls`, `rate-limited`, `console-server-error`, `console-bad-response` |
| poll loops | `loopWithNudge` (`internal/coordinator/coordinator.go:673`) | each run's error; 401/403 are fatal (`fatal`, :737) and end the daemon after the report | one connection report per loop and run (`FailAfter 1`: the transport already retried); the device poll also reports its first outcome (`start`); the health loop none (its failures are the classic layer's) |
| upstream level | `setUpstream` (:479) | `connected` 1 on the first failed device poll | same run as the device poll's report |
| classic login | `Facade.StartClassic` (`internal/unifi/facade.go:366`) → `classic.Client.loginLocked` (`internal/unifi/classic/client.go:150`) | `classic.ErrTwoFactorRequired`; `classic.ErrLoginRejected` (new, wraps the console's 401/403 or the body's `meta.msg`); `classic.ErrNoLoginEndpoint` (new, joins both layouts' errors) | `classic-2fa-required`, `classic-login-failed` (also the start's finding `classic-layer`, attribute `code`), or by the joined error `console-unreachable` |
| classic capabilities | `Facade.degrade` / `restore` (:146, :170) | a capability switched off with its error, back on with nil — through the new `FacadeConfig.Observe`, once per switch; the login's six switches are one `CapLogin` | connection reports, subject `classic`, step = capability (`FailAfter 1`, no start report) |
| command parse | `rejectCommand` (`internal/coordinator/command.go:267`) | `coordinator.command_rejected` with the reason | `command-unroutable` (`*diag.Refusal`) |
| command queue | `onCommand` (:239) | `coordinator.command_queue_full`: the 32-slot queue is full, the command dropped | `command-queue-full` |
| command run | `execute` / `dispatch` (:408, :436) | `errUnknownDevice` / `errUnknownClient` (:475, marked `diag.ErrTargetUnknown`), `unifi.ErrCapabilityUnavailable`, `*unifi.APIError` (4xx other than 401/403/429: refused) | `command-target-unknown`, `capability-unavailable`, `command-refused`, else the console's codes |
| readback | the nudged poll | the target after `commandFollow` (3 s): device state, locate LED, port and PoE state; client home/blocked/guest/authorized; SSID enabled | section "Target after the command" |

The console's error body is the console's own (`APIError.Code`/`Message`);
the bridge does not interpret it beyond its status.

## Client data (owner decision 2026-12-19)

The dashboard's one device is the site (`internal/web/adapter.go`), so the
device profile and the learn recording cover the whole site. Clients
appear in both **as counts and types only**, in both variants: by type
(`WIRED`, `WIRELESS`, `VPN`, `TELEPORT`, an unknown type as `unknown`
coverage), guests and authorized guests, by resolved VLAN (unmapped
apart), by uplink device (as its profile key), published or filtered, and
how many carry the classic layer's hostname, SSID and signal. No client's
name, MAC, address, hostname or SSID is kept for the reports
(`clientCounts`, `internal/coordinator/diag.go`);
`TestDeviceProfileOfTheSite` holds both variants to it.

Devices are keyed `<model>#<n>` (running number per model in MAC order),
a key that names the product, not the installation.

## What a report never carries

- `API_KEY`, `CLASSIC_PASSWORD`, `MQTT_PASSWORD`, `WEB_PASSWORD`
  (`diag.Secrets`, added to the redactor once the config is read). The
  keys `api_key`, `password`, `token`, `csrf`, `cookie`, `secret` are
  masked by key. The API key travels in a header, the classic login's
  body is never logged; `config.Secret` already kept them out of the
  log, so the masking is defence in depth.
- Hashed in the public variant: the console's host, the site's UUID and
  names (the stock reference `default` stays), the broker, the account
  names (`diag.Identifiers`), and the devices' MACs, UUIDs, names and
  addresses (`deviceIdentifiers`); addresses and URLs in free text by
  pattern.

## Log subjects

The capture finds a report's log by the subject attribute: the console's
transport and Integration client log `subject=console`, the classic
transport, client and facade `subject=classic`, a command's records its
target (`subject=<MAC>` or the id).

## Learn recording

`Onboarding.Watch` only listens to the polls (no extra request): devices'
state, firmware, update flag, locate LED, uplink, ports (state, speed,
PoE) and radios (channel, width), the site health, the enabled SSIDs and
the client counts. Statistics (CPU, memory, rates, uptime) change at every
poll and are left out. Its resolution is `REFRESH_DEVICES`.

## Storage and install

`UNIFI_DATA_DIR` (the add-on's `script/run.sh` sets `/data`) →
`<dir>/diagreports`, else `$XDG_STATE_HOME/unifi2mqtt` or
`~/.local/state/unifi2mqtt`. `--once` keeps no reports.

## Not in this wave

`maintenance/set/report` and `diagnostics/last` over MQTT (needs a
go-hamqtt hook, as in the other bridges); the go-hamqtt discovery hooks
(`discovery` kind).
