# Integration API fixtures

Golden responses for the UniFi Network Integration API v1, replayed by
`httptest.Server` in `client_test.go` so the decoders are exercised
without a live console.

## Provenance

These are **hand-written against the official OpenAPI document**, not
captured from hardware. Fields, enum values and nesting follow the
schema that Network application 10.5.67 and 10.6.90 serve — the schemas
used here are identical in the two (see `CONCEPT.md` §2.5). Values are
invented: MAC and IP addresses come from the documentation ranges (RFC
7042 / RFC 5737), the UUIDs are repeated digits, and no
identifier, name or version is one of the document's examples.

**Their shape is cross-checked against a live 10.5.67 console.** That
check is what caught the split between list and detail responses: the
schema alone reads as though `/networks` returns `ipv4Configuration` and
`/devices` returns `uplink`, but neither list does. `networks.json` and
`devices.json` therefore deliberately omit those fields, and the
`network_*.json` / `device_*.json` files carry them. Removing that
distinction would make the tests pass while the daemon silently loses
VLAN mapping and the device topology.

`script/capture-fixtures.sh` captures the same responses from a console,
with MACs, IPs, names, serials and UUIDs replaced on the way out, to
compare the shape against. The tests assert the values of the files here,
so a captured file does not replace one without its test.

## Files

| File                  | Endpoint                                                      |
| --------------------- | ------------------------------------------------------------- |
| `info.json`           | `GET /v1/info`                                                |
| `sites.json`          | `GET /v1/sites`                                               |
| `devices.json`        | `GET /v1/sites/{siteId}/devices` — no `uplink`, no `interfaces` |
| `device_gateway.json` | `GET /v1/sites/{siteId}/devices/{deviceId}` (gateway)         |
| `device_switch.json`  | `GET /v1/sites/{siteId}/devices/{deviceId}` (PoE switch)      |
| `device_ap.json`      | `GET /v1/sites/{siteId}/devices/{deviceId}` (access point)    |
| `device_stats.json`   | `GET /v1/sites/{siteId}/devices/{deviceId}/statistics/latest` |
| `clients.json`        | `GET /v1/sites/{siteId}/clients` (all four client types)      |
| `networks.json`       | `GET /v1/sites/{siteId}/networks` — no `ipv4Configuration`    |
| `network_*.json`      | `GET /v1/sites/{siteId}/networks/{networkId}` (with subnets)  |
| `wlans.json`          | `GET /v1/sites/{siteId}/wifi/broadcasts`                      |
