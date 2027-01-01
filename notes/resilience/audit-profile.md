# Resilience profile

What a resilience audit of this bridge starts from. It is the input of the
owner's `resilience-audit` method, which several repositories share and which
is kept outside this one. The page describes structure, promises and
decisions. It never names an open finding.

go-unifi2mqtt is one process between one site of a UniFi console and one MQTT
broker. It runs as a Home Assistant add-on, a container or a plain binary; the
repository has no installer for a service. The profiles of go-mqtt, go-hamqtt
and go-bridgeui (`notes/resilience/audit-profile.md` in each) cover what the
libraries keep and promise; this page does not repeat it. "Not stated" means
that neither the documentation nor the code answers the question. Read at
v3.8.0.

## What a user would lose

1. **A true picture of who is at home.** Presence drives automations.
2. **Entities and their history**, when an id changes or a config is removed.
3. **Live values and control** of devices, ports and wireless networks. The
   network itself goes on without the bridge.
4. **Diagnostic reports**, the only thing the bridge itself writes to disk.

## State

| State | Where it is kept | Written when | Can it be recreated | Version mark | Code |
| --- | --- | --- | --- | --- | --- |
| Configuration, API key, classic login | add-on: options of the Supervisor, passed as environment; else `config.yaml` (container: under `/config`) or environment | by the user, never by the bridge | by the user | none | `internal/config`, `script/run.sh` |
| CA files | add-on: `/ssl` or `/share`, read only; else a path of the user | by the user | by the user | none | `CA_FILE`, `MQTT_TLS_CA` |
| Diagnostic reports | `diagreports` under `UNIFI_DATA_DIR` (add-on: `/data`), else under the user's state directory, else memory | when a report is kept | no | `diagreport/v1` | `diag.Dir` |
| Known clients, missing devices, wireless networks, open configs and removals, pauses after a refusal | memory | while running | from the console; who was at home and which device was online is read back from the broker | none | `internal/coordinator` |
| Session of the classic login | memory | at the login | by a new login | none | `internal/unifi/classic` |
| One discovery config per entity, status items, `connected`, `info`, `maintenance/…` | broker, retained | on a change and after every connect | yes, for what the console lists | ids of the entities | `internal/coordinator`, `internal/hass` |

## Supported upgrades

The bridge has no file of its own with a format, apart from the reports (since
3.4.0). What an upgrade meets are options and retained topics. An update may start
from any release (`README.md`).

| From | To | Way back | Where it is promised |
| --- | --- | --- | --- |
| 1.x topics | 2.0.0: mqtt-smarthome 2.0, each item a status object. Each start clears the old topics of this site; `CONCEPT.md` §5.7 plans the end of this step | not stated | changelog; `internal/coordinator/migrate.go` |
| 1.x and 2.0.0 discovery configs | 2.0.1: configs of absent clients are pointed to the new topics and say `not_home`; those of objects that are gone are removed | not stated | changelog; `internal/coordinator/repoint.go` |
| 1.3.0 and later | ids, entity ids and config topics are the same | not stated | changelog; the frozen list in `internal/coordinator/testdata` |
| before 3.0.0 | `MQTT_SSL*` became `MQTT_TLS*`; the old key stops the start. `MQTT_SERVER` is a host only | not stated | changelog; `refuseRenamedKeys` |
| before 3.2.0 | birth topic `homeassistant/status` whatever the prefix; `HASS_BIRTH_TOPIC` changes it | not stated | changelog |
| before 3.3.0 on 32-bit ARM | no image | not stated | changelog |
| before 3.5.0 | port 1883 with TLS is used as it is set | not stated | changelog |
| before 3.6.0 | the page by host name needs `WEB_ALLOWED_HOSTS` or a login; user and password only together | not stated | changelog |
| before 3.7.0 | `CA_FILE` turns the check of the certificate on; new meaning of `CLIENTS.MAX`; a rule for devices that are gone | not stated | changelog |

`FORCE_REPUBLISH` is ignored since 2.0.0. Configs on the broker that an earlier
run published and this one does not are named in the log and not cleared.

## Decided by the owner

Decided on 2027-01-01. Where a table on this page says "not stated" on one of these
points, the documentation does not state it yet and this decision counts.

- **Upgrade:** from every release. Versions may be skipped. A step by hand is allowed
  where the documentation names it, for example a renamed option.
- **Way back:** only with a copy made before the update. An older release must not
  silently damage newer data. Ways back that are already documented stay valid.
- **Power cut, full disk, missing peer:** what was confirmed stays, files stay
  readable, and the service goes on without a person or a restart. If the broker
  or the device is missing at start, the bridge waits for it.

## Dependencies

| Needs | If it is gone at start | If it goes while running | Code |
| --- | --- | --- | --- |
| Valid configuration, readable CA file | the process ends with exit 1 | read at start only | `internal/config`, `unifi.NewTransport` |
| Console | the page and the broker connection run meanwhile, `connected` is 1; the request is tried again `HTTP_RETRIES` times (3) with a growing wait, then the start tries again, at most every minute; refused credentials and an unknown site end it | `connected` is 1 after a failed device poll; the loops try again after 1 min, growing to their interval; presence does not run out meanwhile | `connectWaiting` in `cmd/unifi2mqtt/main.go`, `internal/unifi/transport.go` |
| API key and role | 401 or 403 ends the process | the bridge goes on and asks less often, every 15 min at most | `internal/coordinator` |
| Classic login | its functions are off until a retry succeeds; the official interface goes on | tried again after 1 min, growing to 30 min; a refused login after 15 min, growing to 6 h | `CONCEPT.md` §8.4 |
| MQTT broker | tried again after 1 s, growing to 30 s, without end | go-mqtt reconnects; then `connected`, `info`, status items, configs and open removals go out again; what is refused on a standing connection after 2 s, growing to 30 s | `connectBroker`, `internal/coordinator/outage.go` |
| Home Assistant | nothing waits for it | after its birth message and `HASS_BIRTH_GRACETIME` (15 s) the configs go out again | `internal/coordinator` |
| Free web port | the bridge runs without its page and tries the port again, every 30 s at most | does not apply | `internal/web` |
| Supervisor or Docker | the add-on manifest names no watchdog; the image has no health check | the Supervisor's watchdog switch is off by default and starts a stopped add-on again when it is on | `addon/DOCS.md`, `Dockerfile` |

On a stop the loops and the commands end first, and open reports are finished (2 s).
Then `connected` 0 goes out and the broker connection ends (3 s together). The web
page ends beside that within 5 s. The time the Supervisor allows is not stated.

The add-on runs without a `USER` line; `/ssl` and `/share` are read only. The
container runs as `nonroot`.

## Promises

| Event | What the documentation promises | Where |
| --- | --- | --- |
| Console away | no reason to stop: retry with a growing wait; entities are unavailable until it answers | `CONCEPT.md` §1, §8.4, §9 |
| Key refused | at start the bridge ends; while running it goes on | `CONCEPT.md` §8.4 |
| Broker loses its store | everything is published again after the reconnect | `CONCEPT.md` §6.5, §8.3 |
| Empty device list | removes nothing | `CONCEPT.md` §6.5 |
| Client left while the bridge was stopped | `not_home` after `AWAY_TIMEOUT` | `CONCEPT.md` §6.4; `adoptClients` |
| Device left while the bridge was stopped | `online` false, entities stay | `README.md`; `adoptDevices` |
| Site health without an answer | cleared after 10 min | `CONCEPT.md` §9; `clearHealth` |
| Command that waited | dropped after 2 min | `README.md`; `commandKeeps` |
| Client away | the entity stays and says `not_home` after `AWAY_TIMEOUT` (300 s) | `CONCEPT.md` §6.4; `expireAbsent` |
| Restart command | accepted only where something starts the bridge again; refused in the add-on | `README.md`, `addon/DOCS.md` |
| `/api/health` | says that the process lives, not that the console answers | `internal/web` |
| Backup and way back | the configuration is all there is to keep | `README.md`, `addon/DOCS.md` |
| Full disk | reports stay in memory; nothing else is written | go-bridgeui |
| Months of running | not stated | |

## Growth

| What grows with time or use | Limit | Code |
| --- | --- | --- |
| Known clients of one run | 500, or twice `CLIENTS.MAX` if that is more; the oldest goes | `KnownLimit`, `makeRoom` |
| Devices that are gone | removed after three polls without them that cover two intervals | `internal/coordinator/device.go` |
| Wireless networks of one run | removed after three static polls without them that cover two intervals; their ids stay in memory for the 1.x sweep | `goneWLANsLocked` |
| One answer of the console | 8 MiB, lists 64 MiB | `internal/unifi` |
| Retained configs of earlier runs | not stated; the log names them | `internal/coordinator` |
| Reports | 20 per kind | go-bridgeui |

## Checks that already run

The tests named here use a simulated console and a broker in memory. No live
console is used (`CONCEPT.md` §11.3).

| Check | Covers | Does not cover |
| --- | --- | --- |
| `test` job: `TestUpgradeFrom130RepointsEveryEntity`, `TestUpgradeFrom200RepairsAbsentClients` | retained configs as 1.3.0 and 2.0.0 left them, then a second start | a way back; old options |
| `test` job: `TestHomeAssistantIdentitiesAreThoseOf130` | ids against a list frozen at 1.3.0 | releases before 1.3.0 |
| `test` job: `TestMigrationSweepClearsOnlyThisInstancesOldLayout` | old topics go, those of others stay | a real broker |
| `test` job: `TestReconcileNeverSweepsBeforeItsSourceReported`, `TestEmptyDeviceListRemovesNothing`, `TestMissingDeviceIsRemovedByTheRule` | no removal without good reason | a restart between two polls |
| `test` job: `TestReconnectRepublishesEverything` | status items after a broker lost its store | changes during the outage |
| `test` job: `TestRefusalWhileRunningDoesNotEndTheDaemon` | three hours of 401 or 403 in simulated time | a console that is missing at start: `TestStartWaitsForTheConsole` |
| `test` job: `TestKnownClientsAreBounded` | 750 clients with changing addresses in one run | what earlier runs left |
| `test` job: `internal/coordinator/outage_test.go` | outages of broker, console and classic layer in simulated time: presence, removals, configs, subscriptions, health, commands | a real broker and console |
| `test` job: `TestThePageRunsWithoutBrokerAndConsole`, `TestTheConsoleIsReadWithoutTheBroker`, `TestATakenWebPortDoesNotEndTheBridge`, `TestHandover` | the start with one side missing, a stop within 9 s | a broker that stalls during the stop |
| `test` job: `TestNoExportHidesAnError` | the add-on script stops at a failed read of an option | the Supervisor itself |
| `lint`, `build` jobs, weekly `macos` | static checks, the build, the tests on macOS | behaviour in an outage |

## Accepted by decision

| Limit | Where it is recorded |
| --- | --- |
| One discovery config per entity, no document per device | `CONCEPT.md` §6.6 |
| Only configs this run published are cleared | `CONCEPT.md` §6.5 |
| A missing device keeps its last values until it is removed, without limit while the list is empty | `CONCEPT.md` §6.5 |
| Entities of switched-off options and of `HASS_ENABLE` off stay, as do topics under a former `MQTT_TOPIC`; documented only | `README.md` |
| Entities of a device that went while the bridge was stopped stay | `CONCEPT.md` §6.5 |
| The limit of known clients holds for one run | `CONCEPT.md` §6.3 |
| One site per process | `CONCEPT.md` §13 |
| No test against a live console | `CONCEPT.md` §11.3 |

## Slices

The topic letters are those of the method's catalogue: A upgrade, B backup and
restore, C interrupted and refused writes, D start and stop, E lost
dependencies, F long runs, G locks and callbacks, H load, I notice and repair,
J delivery, L MQTT bridges. The other go-\*2mqtt bridges use the same numbers.

| # | Slice (event, process) | Files | Catalogue topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | Upgrade, downgrade or restore, with the options and retained topics of the older version | `internal/config/`, `internal/hass/`, `internal/coordinator/migrate.go`, `internal/coordinator/repoint.go`, `internal/coordinator/discovery.go`, `script/run.sh`, `addon/`, `Dockerfile` | A, B, J, L | 2027-01-01, c1f6651 |
| 2 | The broker or Home Assistant goes and comes back, at start or while running | `cmd/unifi2mqtt/main.go`, `internal/coordinator/` | E, I, L | 2027-01-01, c1f6651 |
| 3 | The console goes, refuses or comes back, at start or while running, with commands in between | `cmd/unifi2mqtt/main.go`, `internal/unifi/`, `internal/coordinator/` | E, H, I | 2027-01-01, c1f6651 |
| 4 | The bridge starts, stops, crashes or cannot write | `cmd/unifi2mqtt/main.go`, `internal/coordinator/coordinator.go`, `internal/diag/`, `script/run.sh`, `addon/` | C, D, I, J | 2027-01-01, c1f6651 |
| 5 | Months of running, with clients, devices and networks that come and go | `internal/coordinator/`, `internal/state/`, `internal/web/` | F, G, H, L | 2027-01-01, c1f6651 |
