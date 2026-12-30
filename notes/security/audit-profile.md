# Security audit profile

What a security audit of this bridge starts from. It is the input of the
owner's `security-audit` method, which several repositories share and which is
kept outside this one. The page describes structure, assumptions and decisions.
It never names an open finding. Report a vulnerability privately to the owner,
not in an issue.

go-unifi2mqtt polls a UniFi Network console over HTTPS, publishes devices,
ports, networks and clients over MQTT and carries out commands.

## What is worth protecting

1. **The console's API key and the classic admin login.** Both can do far more
   than the bridge uses.
2. **Control of the network**: device restart, PoE power cycle, client block,
   WLAN switch, guest authorization.
3. **Personal data**: client names, MAC and IP addresses, presence.
4. **Credentials** of the MQTT broker and the web page.
5. **Availability.**

## Attackers

| Attacker | Has | In scope |
| --- | --- | --- |
| Device on the LAN | reaches the web page where it is bound to the network; may stand between bridge and console | yes, the reference attacker |
| Client of the bridged WLAN, guests included | chooses its own host name | yes |
| Client on the MQTT broker | may publish below the topic root | yes, for what goes beyond the enabled commands |
| Web page in the operator's browser | cross-site requests, DNS rebinding, framing | yes |
| Reader of a published report | the public form | yes |
| Other add-on or container on the host | the hassio network | yes |
| Operator | configuration | no |

## Entry points

| Entry point | Default | Protection | Code |
| --- | --- | --- | --- |
| Answers of the integration API | on | JSON decoding | `internal/unifi/integration/`, `internal/unifi/transport.go` |
| Answers of the classic API | off (`CLASSIC_ENABLE`) | the same, cookie session | `internal/unifi/classic/` |
| Names of clients, devices and WLANs | clients off (`CLIENTS`) | topic and discovery encoding | `internal/hass/`, `internal/coordinator/publish.go` |
| Command topics | off (`CONTROLS`), each kind with a switch of its own | the broker's access control | `internal/coordinator/command.go` |
| Maintenance topics | on (`MQTT_MAINTENANCE`) | the broker's access control | go-hamqtt `publisher` |
| Web page and its API, reports included | standalone off and bound to loopback; add-on on, Ingress only until a password is set | go-bridgeui: Basic auth, Host, peer and same-origin checks | `internal/web/` |
| Configuration file, `UNIFI_*` environment, add-on options | on | validation | `internal/config/`, `script/run.sh` |

## Outbound connections

| To | Trust | Code |
| --- | --- | --- |
| Console, HTTPS | certificate not verified by default (`VERIFY_TLS`), warned about at start; `CA_FILE` trusts the console's own | `buildTLSConfig` in `internal/unifi/transport.go` |
| MQTT broker | plain by default; TLS verified unless `MQTT_TLS_INSECURE` | `internal/config/` |

## Expected from libraries

| Module | Expectation |
| --- | --- |
| go-bridgeui | no route answers without the password when one is set; a foreign page cannot trigger a write; no registered secret in a report |
| go-hamqtt, go-mqtt | retained commands are not executed; packet sizes are limited |

## Checks that already run

| Check | Covers | Does not cover |
| --- | --- | --- |
| gosec through golangci-lint, CodeQL (Go), Dependabot | data flow in Go, advisories | shell scripts |
| `client_test.go` of both API clients | the known shapes of the answers | hostile answers |
| Fuzz tests | none in this repository | command payloads, decoding |

## Accepted by decision

| Decision | Where it is recorded |
| --- | --- |
| The console's certificate is not verified unless the operator turns it on | `buildTLSConfig`, `config-template.yaml` |
| Whoever may publish on the broker can use the enabled commands and the maintenance topics | `config-template.yaml` |
| Without credentials the page is open to every permitted peer, writes included | go-bridgeui's audit profile |
| Failed logins are not throttled, plain HTTP | go-bridgeui's audit profile |

## Slices

Topic letters are those of the method's catalogue: A authentication, C
browsers, D network position, E parsers, F injection, G files, H outbound
requests, I secrets, J concurrency, K supply chain, L MQTT bridges.

| # | Slice | Files | Topics | Last audit |
| --- | --- | --- | --- | --- |
| 1 | Console, credentials, commands | `internal/unifi/`, `internal/coordinator/`, `internal/model/`, `internal/hass/`, `internal/state/` | D, E, F, H, I, J, L | 2026-12-30, `efe32c3` |
| 2 | Web page, reports, configuration | `internal/web/`, `internal/diag/`, `internal/config/`, `cmd/` | A, C, F, G, I | 2026-12-30, `efe32c3` |
| 3 | Delivery | `.github/`, `script/`, `addon/`, `Dockerfile`, `Makefile` | K | 2026-12-30, `efe32c3` |
