# CLAUDE.md — AI Assistant Guide for go-unifi2mqtt

## Project Overview

**go-unifi2mqtt** is a pure-Go daemon that bridges a **local UniFi Network
installation** (UDM / UDM-Pro / UDR / UCG / UX / UniFi OS Server, or a
standalone software controller) to an **MQTT broker**, with optional
**Home Assistant** MQTT auto-discovery.

It polls the console's **official Network Integration API**
(`/proxy/network/integration/v1`, API-key authenticated) for sites,
devices, per-device statistics and clients, and — where that API has
gaps — an optional **classic controller API** client
(`/proxy/network/api/s/<site>/`, cookie session) for site health, client
blocking and WLAN toggles. Values are published as MQTT topics plus HA
discovery payloads; inbound HA commands (restart device, power-cycle a
PoE port, block a client, …) are written back to the console.

**Read [`CONCEPT.md`](./CONCEPT.md) before touching anything** — it is
the design reference: API strategy, package layout, MQTT topic
tree, HA entity model, client filtering and polling design. The daemon
polls the console, publishes devices, ports, radios, the WLAN catalogue, filtered
clients with presence detection and — with the optional classic layer —
site health, per-client SSID/signal and PoE wattage, announces all of it
to Home Assistant, accepts write-back commands, and serves a diagnostic
web UI.

## Key Characteristics

- **Language**: Go 1.27+ (see `go.mod` / CI `GO_VERSION`).
- **Module path**: `github.com/SukramJ/go-unifi2mqtt`.
- **License: MIT.** Every Go source file starts with:
  ```go
  // SPDX-License-Identifier: MIT
  // Copyright (C) 2026 The go-unifi2mqtt Authors.
  ```
  A file with a portion of another project names it on the second line;
  [`docs/provenance.md`](./docs/provenance.md) has the rules and
  `script/headercheck` checks them with the tests.
- **Deployment**: one static binary (`CGO_ENABLED=0`), the `unifi2mqtt`
  daemon. Also ships as a Docker image (distroless runtime) and a Home
  Assistant add-on (`addon/`).
- **Dependencies are deliberately minimal**: `golang.org/x/sync`
  (errgroup), `gopkg.in/yaml.v3`, `sukramj.dev/go-mqtt`
  (the shared MQTT client, MIT — MQTT 5.0 by default, 3.1.1 selectable
  via `TCPConfig.ProtocolVersion`), `sukramj.dev/go-hamqtt` with
  `sukramj.dev/go-ha-catalog` (publishing planes and Home Assistant's
  vocabulary) and `github.com/SukramJ/go-bridgeui`
  (the dashboard every go-*2mqtt bridge embeds). The UniFi API clients are
  hand-rolled on `net/http` — no third-party UniFi SDK.
- **Config**: YAML (`config-template.yaml` is the annotated reference),
  overridable per-key via `UNIFI_<KEY>` env vars. Loaded from
  `--config`, then `$XDG_CONFIG_HOME/unifi2mqtt/config.yaml` (or
  `$APPDATA` on Windows), then `~/.config/unifi2mqtt/config.yaml`.

## Repository Structure

```
cmd/unifi2mqtt/          daemon entry point (main.go)
internal/config/         YAML loader + UNIFI_* env overlay + validation
internal/unifi/          shared HTTP transport: TLS, auth, retry, rate limiting
internal/unifi/integration/  official Network Integration API v1 client
internal/unifi/classic/  classic controller API client (cookie session + CSRF)
internal/model/          API-neutral domain types (Site, Device, Client, Health)
internal/coordinator/    orchestration: poll loops, command queue, reconcile
internal/hass/           Home Assistant discovery payload builder
internal/diag/           diagnostic reports: codes, guided steps, classifier, environment
internal/state/          thread-safe live-value cache shared with the web UI
internal/web/            go-bridgeui adapter: the store as the shared dashboard's contract (read-only), layout + labels (i18n/)
internal/version/        build-info package (Version/Commit/BuildDate, ldflags)
addon/                   Home Assistant add-on packaging (Dockerfile, config.yaml, DOCS.md)
script/                  run.sh (add-on entrypoint), capture-fixtures.sh, extract-release-notes.sh, headercheck/ (heads, notices, labels)
docs/provenance.md       how files name their origin; where facts about UniFi come from
config-template.yaml     annotated reference config
CONCEPT.md               design reference — the code cites its sections
.github/workflows/       ci.yml, docker-build-push.yml, addon-image.yml, release-on-tag.yml, codeql.yml, dependabot-auto-merge.yml, issue-guard.yml
```

The MQTT transport is not part of this tree: it comes from the external
`sukramj.dev/go-mqtt` module as a regular `go.mod` dependency,
not an `internal/` package.

## Development Commands

All defined in the `Makefile` (`make help` lists them):

```sh
make build          # build the daemon into bin/
make run            # build then run against ./config.yaml
make test           # go test -race -count=1 -timeout=60s ./... (CGO_ENABLED=1 for race detector)
make test-cover     # tests + coverage report (coverage.out)
make vet            # go vet ./...
make fmt            # gofumpt -w . && goimports -w -local <module> .
make fmt-check      # fail if gofumpt would rewrite anything (CI gate)
make lint           # golangci-lint run ./...
make vuln           # govulncheck ./...
make licenses       # go-licenses check, forbids GPL/AGPL/LGPL(reciprocal)/MPL deps
make check          # vet + fmt-check + lint + test — the local gate (no hook runs it)
make docker         # build a tagged container image
make release        # cross-compile linux/amd64, linux/arm64, darwin/arm64 archives into dist/
make setup          # install gofumpt/goimports/golangci-lint/govulncheck/go-licenses + git hooks
make tidy           # go mod tidy
make clean          # remove bin/, dist/, coverage.out
```

Run a single package's tests directly with `go test ./internal/unifi/...`
etc. — no special test runner beyond `go test`.

## Code Conventions

- **License header** on every `.go` file: `SPDX-License-Identifier: MIT`
  + `Copyright (C) 2026 The go-unifi2mqtt Authors.` (`AUTHORS`).
- **No CGo** in the default build (`CGO_ENABLED=0`); CGo is only
  re-enabled transiently in CI/Makefile to get the race detector during
  `make test`.
- **`golangci-lint` v2** config (`.golangci.yaml`) enables: `bodyclose`,
  `contextcheck`, `copyloopvar`, `errcheck`, `errorlint`, `exhaustive`,
  `gocritic`, `gosec`, `govet`, `intrange`, `makezero`, `nilerr`,
  `noctx`, `prealloc`, `reassign`, `revive`, `sloglint`, `staticcheck`,
  `thelper`, `tparallel`, `unconvert`, `unparam`, `unused`,
  `usestdlibvars`, `wastedassign`.
- **Formatting**: `gofumpt` (stricter gofmt) + `goimports -local
  github.com/SukramJ/go-unifi2mqtt` for import grouping.
- **Structured logging**: `log/slog` (enforced by `sloglint`).
- **Package layout mirrors the data flow**: config → unifi → model →
  coordinator → mqtt/hass/web, each as its own `internal/` package with
  colocated `_test.go` files.
- **Never log secrets.** The API key, the classic password and the MQTT
  password must not reach a log line, an error message, the web UI or an
  MQTT payload. Redact them in any `String()`/diagnostic output.
- **HTTP correctness is tested against golden fixtures**: UniFi API
  responses live as JSON under `internal/unifi/integration/testdata/`
  and are replayed via `httptest.Server`, so the decoders are anchored
  without a live console. `script/capture-fixtures.sh` captures the same
  responses, redacted, from a real console to compare with; the testdata
  README says how the fixtures were written.
- **Dependency licensing is enforced by tooling**, not just policy —
  `make licenses` (`go-licenses check --disallowed_types=forbidden,
  restricted,reciprocal`) blocks GPL/AGPL/LGPL/MPL-style dependencies
  from entering the tree.
- **Git hooks**: `make setup` (or `make hooks`) points `core.hooksPath`
  at `.githooks/`, which blocks direct commits on `main`/`master`.
- **Commit style**: Conventional Commits with a scope, e.g.
  `feat(unifi): add integration API device client`, `fix(addon): ...`,
  `chore(deps): ...`.
- **Release bookkeeping — five files move together.** A version bump
  touches `internal/version/version.go`, `addon/config.yaml` and the
  `BUILD_VERSION` default in `addon/Dockerfile`, and
  every `changelog.md` entry must ALWAYS be mirrored into
  `addon/CHANGELOG.md` (the file Home Assistant renders in the add-on
  UI's Changelog tab) — keep the two changelog files identical.
- **CI** (`.github/workflows/ci.yml`) runs three jobs: `lint` (go vet +
  gofumpt check), `test` (ubuntu, with the
  race detector; `macos.yml` runs it weekly on macOS), `build` (compiles the binary and checks the
  `--version` banner). Separate workflows publish the Docker image, the
  HA add-on image, and run CodeQL + Dependabot auto-merge.

## Which model does which work

Set by the owner for the go-fabric family on 2026-10-10 (go-fabric's
`CLAUDE.md`); the review split of 2026-11-08 (go-fabric #456) likewise.
Adopted here on 2026-11-08; re-cut by the owner on 2026-11-15, mirrored from
go-fabric #529 and openccu-loom #1108 ("Wichtig ist, dass die Qualität hoch
ist, aber Fable gezielt für die Dinge eingesetzt wird, die es wirklich
besser kann"). The bar is unchanged: a statement about the UniFi APIs or
Home Assistant discovery that lands in this repo is cited later as fact — a
comment that names a caller or a consumer, a docstring that states what the
other side does, a `changelog.md` line — so it comes from the strongest
model. But the strongest model does only the part that needs it: reading
the reference and judging. The writing, the mechanics and the code review
are Opus. The agents in [Sub-Agent Delegation](#sub-agent-delegation) carry
a default model each; the rows below decide when a call overrides it
(`model:` on the Agent tool). Implementation defaults to Opus.

| Work | Model |
| --- | --- |
| **Coordination** of a slice: starting agents, integrating, guards, pull requests, status | **Opus**, in a fresh session per slice (the state is in the notes and the memory, never in a long context) |
| **Planning and decisions:** the slice plan; the decision briefs for the owner; *which* guard gets built and its bite line; the verdict where the golden HTTP fixtures, the [UniFi API Notes](#unifi-api-notes) and go-hamqtt contradict each other | **Fable**, as a targeted agent |
| **Reading the reference and judging:** what the golden HTTP fixtures, the UniFi API Notes in `CLAUDE.md` or go-hamqtt at its tag show about a UniFi Network Integration API or classic controller behaviour, or a Home Assistant discovery behaviour; and what this repo's own wiring does (who consumes a value, who calls a seam) — for `CONCEPT.md`, `changelog.md`, the UniFi API Notes and every comment or docstring that names a consumer, a caller or such a behaviour; the adversarial read of the `hunt` agent | **Fable** gives the verdict with the lines as a short fact note; **Opus** writes the entry or the comment in the file's form; **Fable** reads the finished text once against its note. Every reference statement comes from Fable |
| **Implementation**, also on the paths the next section keeps out of an agent's hands (the shared HTTP transport with TLS and auth in `internal/unifi/`; the never-log-secrets rule for the API key, classic password and MQTT password in `internal/config/` and `internal/web/`; the topic layout); a device attribute or a discovery field once the pattern exists; tests on a golden fixture; `changelog.md` and docs; rebases and merge conflicts | **Opus** (the `impl` default; also what fast mode runs on) — with the Fable read of the next row before it merges where it touches one of those paths or mirrors a reference |
| **Review** of a slice's pull request | **Opus** does the code review — correctness, concurrency, error paths, tests, the fixed report shape. **Fable** reads on top, bounded: behaviour against the golden HTTP fixtures, the UniFi API Notes and go-hamqtt at its tag, the paths of the row above, and every finding of high or medium severity for confirmation before it reaches an implementer |
| **Citations** | **Opus** checks every range (the file, the lines, the construct the sentence names). **Fable** reads every citation that is the reason for behaviour ("as the controller returns", "go-hamqtt expects"), every doubtful one and a sample of the rest |
| Work a test or generator checks immediately: `make fmt`, a table case, a golden fixture update; search and first reading of a tree whose result a stronger model or the owner reads again | **Sonnet** (the `guard` default; `impl` with `model: "sonnet"`) |
| Mechanical inventories whose answer is a list the caller can re-grep: which files reference X, which links are dead, which entries lack a counterpart | **Haiku** (`sweep` default) |

Sonnet never writes a claim about a UniFi Network Integration API or classic
controller behaviour, or a Home Assistant discovery behaviour into the repo.
Opus does not either: it writes what Fable's fact note states. Haiku returns
lists, never verdicts. When in doubt whether a statement is a reference
fact, it is one.

---

## Sub-Agent Delegation

As go-fabric's and openccu-loom's rule (owner, 2026-10-10). The main
conversation coordinates: integration, guards, sub-agent steering, final
verification, and push / pull request / tag. Planning, contract and wire
decisions and guard specifications come from Fable (the planning row of
[Which model does which work](#which-model-does-which-work)) and reach the
coordinator as a plan or a fact note. It still does not own typing.

**Delegate what a gate can prove; keep what only a reader can accept.**
Delegate freely: table cases, fakes, scaffolding, fixture updates, doc and
link cleanups, version bumps across the changelog set, inventories and grep
sweeps. Never delegate to an agent: `internal/unifi/` transport and auth,
the never-log-secrets rule, the topic layout — those are implemented in the
coordinating session, and the stop conditions of `impl`
(`.claude/agents/impl.md`) keep them out; *which* guard gets built is
Fable's. Locating is delegable; reading is not.

| Agent | Default model | Use for |
|---|---|---|
| `impl` | Opus | scoped implementation with a stated acceptance command |
| `guard` | Sonnet | tests from a caller-written guard spec, plus the bite proof |
| `sweep` | Haiku | read-only inventories and grep sweeps, high fan-out |
| `hunt` | Fable | adversarial read-only defect hunt, ranked candidates |

Each default is one row of
[Which model does which work](#which-model-does-which-work); a call that
falls into another row passes `model:` on the Agent tool — `impl` with
`model: "sonnet"` for work a generator or formatter checks immediately.

**Size CPU-bound fan-out from the host, never from a constant** — the owner
works from a 4-core box and a 14-core box:

```sh
cores=$(nproc); agents=$(( (cores - 1) / share ))   # share = cores per agent
```

Check the 1-minute load first; if it is at or above the core count, run one
CPU-bound agent and queue the rest. Eight concurrent agents is a practical
ceiling whatever the core count. Every CPU-bound agent must **pin** its share
in the command it runs (`GOMAXPROCS=<share> go test -p <share> ./internal/x/...`, `golangci-lint run --concurrency=<share>`) — handing out a number without
pinning it changes nothing. Read-only agents cost no core worth counting;
6–8 is a practical ceiling there.

Two hard rules: **no sub-agent runs the full gate (`make check`) or a
repo-wide lint** — the full gate runs once, in the main conversation, at the
end of the slice — and **no two writing agents in the same package**
(disjoint file sets, or `isolation: "worktree"`).

Every brief carries five things: the files and public surface plus one style
reference; the acceptance command the agent runs itself; the invariants it
touches; **stop conditions** (new dependency, API or wire change, credential
handling, an ADR-shaped decision — a stop is a successful outcome); and a
report format ≤ 250 words, large artefacts to the scratchpad as a path.

**A report is a claim.** Read the diff, run the gate yourself. For `guard`,
the acceptance artefact is not a green test but the **bite proof**: the named
production line removed, the test observed red with its message, the line
restored, green again.

---

## Token use

Set by the owner on 2026-10-14 ("Wichtig ist mir eine effiziente Nutzung
der Token"), as go-fabric's rule of the same date. A slice costs on
the order of half a million to a million tokens per implementing agent
before the owner's review; the rules below are what keeps that from
doubling.

- **Read slices, not files.** `sed -n a,bp`, `grep -n` with a tight
  pattern and `head`; a whole file only when the task is the file. Never
  re-read what is already in context; cite the earlier read.
- **Delegate first reads.** A source tree's inventory (the UniFi API fixtures, go-hamqtt, go-mqtt, this repo)
  is a `sweep` or Sonnet read written to the scratchpad with `file:line`
  for every fact; the owner spot-checks the load-bearing lines and verifies
  every fact about the UniFi APIs or Home Assistant discovery before it enters a brief or
  `CONCEPT.md`, `changelog.md` or the UniFi API Notes — the agent's result is a map, never a citation.
- **Logs by their summary.** The gate (`make check`) runs in the
  background with a summary file (one line per gate, `FAIL`/`ok` lines
  only); read the summary, and open a log only on failure, with `grep` for
  the failure markers and the error strings — never `cat`. The same for CI:
  the job log is fetched once to a file and grepped.
- **One turn, every independent call.** Reads, checks and background
  starts that do not depend on each other go out together; a wait is a
  `Monitor` or an `until` loop in the background, not polling by hand.
- **Short artefacts.** A brief names files, decisions and the acceptance
  command, not prose; a report follows the fixed shape of
  [Sub-Agent Delegation](#sub-agent-delegation) (≤ 250 words, large
  artefacts as a scratchpad path); status messages to the owner are short,
  outcome first, in German.
- **Skip what cannot have changed.** No regeneration for a comment change;
  no second gate run for a notes-only commit — say what was skipped and
  why.
- **Edit by script.** Several replacements in several files are one
  scripted call with asserted anchors, not a chain of interactive edits;
  a generated or formatted artefact is regenerated, never patched.
- **The strongest model for the part that needs it.** Set by the owner on
  2026-11-15. Fable reads references, judges and plans (the table above);
  it does not coordinate, format, write prose or run mechanics. A Fable
  agent's brief is bounded: the lines to read, the question to answer, a
  fact note back.
- **Few turns in a long session.** A coordinator waits for several agents
  at once and integrates them together; a status message carries new
  information or is not sent; a slice starts in a fresh session.
- **The assistant says when to clear the context.** Set by the owner on
  2026-11-15. It does not wait to be asked: it proposes a fresh session
  when a slice or a pull request is merged; when the context has been
  summarised once and the work that remains is of another kind; or when
  what it still needs fits in a short hand-over and the turns are mostly
  waiting for agents or pipelines. It does NOT propose one while agents of
  the session are running or a decision of the owner is open. The proposal
  comes with the hand-over already written — the state, the open points
  with where each goes, the next step, the lessons — into the memory file
  and the notes (never only into the chat), and with the exact way to go
  on: `/clear`, the model to switch to (`/model`), and the first message
  to send, which names the files to read.
- **The pipeline's guards before the pull request, not after.** The local
  guard set is `make check` (vet, fmt-check, lint, test) plus `make build`,
  `./bin/unifi2mqtt --version` and `make version-check` — together what the
  jobs of `.github/workflows/ci.yml` run. A red pipeline costs a round of
  coordinator turns.
- **Agents read what the brief names.** An implementing agent gets the
  file list and the pinned sources in the brief, reads those, and reports
  in the fixed shape; it does not survey the tree. One agent per brief;
  two agents only on disjoint paths, at most one Opus agent at a time.
- **Push, pull request and tag are the session's own calls.** An
  implementing agent works locally — branch, commits, guards — and
  reports; the owner's session reads the diff, runs the gate, pushes,
  opens the pull request and tags the merge commit; the owner merges. A
  delegated push, pull request or tag is refused by the auto-mode
  classifier ("Create Public Surface", 2026-11-07), and the review in
  [Which model does which work](#which-model-does-which-work) sits
  between the agent's report and the push anyway.

---

## Rules That Are Easy To Break

- **List endpoints are not detail endpoints.** `GET /networks` omits the
  subnets and `GET /devices` omits `uplink`/`interfaces`. Both fan out a
  per-object detail call. Collapsing that back would compile, pass a
  naive test, and silently lose VLAN mapping and the device topology.
- **Publish `default_entity_id`.** It is the only entity_id seed Home
  Assistant still reads. Without a seed, HA derives the entity_id from
  the localised `name` — which is how German entity_ids appear in a
  de-configured install. `object_id` is *not* published: the MQTT
  discovery schemas are `extra=REMOVE_EXTRA` and accept it on 0 of 32
  platforms (HA 2026.12), so it is dropped on arrival, silently.
- **The add-on has four files that must agree** about its options:
  `config.yaml` options, `config.yaml` schema, `translations/{en,de}.yaml`
  and `script/run.sh`. Each disagreement fails differently and quietly;
  `internal/config/addon_test.go` checks all four.
- **Topics follow mqtt-smarthome 2.0** (openccu-loom ADR 0083, since
  2.0.0): `<name>/status/<site>/…` as `{"val","ts","lc"}` status objects
  through go-hamqtt's `PublishStatus`, commands on the same item path
  under `<name>/set/` through `CommandRouter.HandleSet`, `<name>/connected`
  (0 will / 1 console not answering the device poll / 2), `<name>/info`
  and `<name>/maintenance/…` through `publisher.Instance`. Publish on
  change and on reconnect only — there is no periodic republish. A site
  reference spelled like `bridge`, `alarm`, `security`, `system` or a
  function name is refused (`coordinator.CheckTopics`); the 1.x retained
  sweep in `internal/coordinator/migrate.go` depends on that.
- **Item keys are an API.** Every key in `internal/coordinator/topics.go`
  doubles as the Home Assistant entity key and the translation-table
  lookup. Renaming one orphans the entity and its history in every
  existing installation. The same goes for `unique_id` and
  `default_entity_id`
  in `internal/hass` — `TestIdentifiersAreStable` pins the exact strings,
  and `TestHomeAssistantIdentitiesAreThoseOf130` holds the whole fleet to
  the frozen 1.3.0 rendering (`testdata/frozen_v1.3.0_identity.json`).
- **The MQTT command handler must never block.** It runs on a worker of
  go-hamqtt's command router, whose queue is bounded. It parses and
  enqueues, nothing else — anything slower fills that queue, and the
  router then refuses commands. The birth handler
  (`watchHomeAssistant`) does run inline in the client's read loop.
- **Retained commands are replays, not requests.** The broker
  re-delivers the last retained message per filter on every reconnect. A
  stale `mosquitto_pub -r` would otherwise power-cycle a real port on
  every daemon start.
- **Never publish optimistic state.** After a command the affected
  object is re-polled and the state comes from the console, so a failed
  command snaps the Home Assistant entity back instead of lying.
- **A classic-layer failure must degrade, never propagate.** The facade
  switches the affected capability off and the official path keeps
  running. `internal/unifi/facade_test.go` pins this; breaking it turns
  "site health is missing" into "the bridge is down".
- **The classic API reports errors in the body, at HTTP 200.** An
  expired session arrives as `meta.rc = "error"` with a 200 status. A
  client checking only status codes decodes an empty data array and
  treats a logged-out session as "the site has no clients" — forever.
- **The web UI is go-bridgeui.** `internal/web` only maps the store
  onto its contract: the site is the one device, health and WLANs are
  entries, devices and clients are tables. The page, its relative
  references (Ingress) and its text-only rendering of console values live
  in go-bridgeui; change them there, for every bridge.
- **Never interpolate console values as HTML.** A device named
  `<img onerror=…>` is a legal UniFi name. go-bridgeui renders entry
  values and table cells as text nodes only.
- **Ownership of a retained config is recorded, not inferred.** The
  startup reconcile may retract a discovery config only if **this
  process published that exact topic since it started** — a claim list
  (`hass.Claims`) which a retraction does not undo; only a client removed for
  good (`publisher.retractConfigs`) gives its claims up. The
  payload check (`unique_id` prefix **and** the bridge availability
  topic) is only the *shape* half and never sufficient on its own: two UniFi consoles bridged to one broker emit
  byte-identical config topics, `unique_id`s, availability topics **and**
  state topics for the whole site plane, so no predicate over a payload
  can separate them and "looks like mine" deletes the neighbour's
  entities. The stated cost is that a config left by an *earlier run*
  is not cleared either; it is logged once as
  `coordinator.reconcile_unclaimed` with the remedy.
  The one exception is the 2.x migration (`internal/coordinator/repoint.go`):
  a config in the **1.x** shape whose availability is exactly this name's
  `bridge/status` and whose topics are 1.x items of the same object under
  this name **and site** is re-pointed or retracted without a claim.
  That is sound only because 2.0 made the name the instance's identity;
  it never applies to a 2.x-shaped config, and it goes with the sweep.
- **Discovery is per-entity, and that is a decision with a condition
  attached.** One retained config per entity at
  `homeassistant/<platform>/<node_id>/<object_id>/config` — *not* a
  device bundle (`RenderHamqtt`/`HamqttBundles` render one, and tests
  hold it to the published payloads): a bundle is one retained
  topic per device, so two consoles that cannot be told apart would
  replace each other's *whole entity set* rather than overwrite it key
  by key. It becomes available when this bridge has an identity that
  distinguishes two consoles without re-registering entities Home
  Assistant has already registered. Read `CONCEPT.md` §6.6 before
  reopening it — the retraction form and the new identity pull in
  opposite directions, and getting it wrong publishes a fleet with no
  entities and no error.
- **Never sweep a class whose source has not reported.** An empty
  announced set means "not polled yet", not "gone".
  `internal/coordinator/reconcile.go` gates per class and treats a
  device poll returning zero devices as *not* ready — an empty list is
  usually a permission problem, and reading it as truth deletes every
  device entity with its history. For the same reason `sweepDevices`
  ignores an empty list and removes a device only after three polls in a
  row without it.
- **Never rebuild a topic in a second place.** `internal/hass` receives
  the topic layout through the `Topics` interface rather than
  reconstructing it from config. Two copies drifting apart produce
  entities that stay "unknown" or "unavailable" with nothing visibly wrong in
  either package.

## UniFi API Notes

- **Two surfaces, one facade.** `internal/unifi/integration` is the
  officially supported client and the default path;
  `internal/unifi/classic` is opt-in (`CLASSIC_ENABLE`) and fills the
  documented gaps. The coordinator only ever sees the combined facade
  and the `internal/model` types — never a raw API DTO.
- **The classic API is undocumented** and can break on any controller
  update. Every feature it powers must degrade gracefully: if the
  classic client is disabled or failing, the daemon keeps running on the
  official surface with those entities absent, never crashing.
- **Rate limits are real.** Honour `429` + `Retry-After`, up to its cap (15
  minutes per wait, 6 hours for a refused classic login); do not fan out
  a per-device statistics call for every device on every tick without a
  bounded worker pool.
- **`_id` vs MAC.** The Integration API keys objects by UUID, the
  classic API by MongoDB `_id`, and both carry the MAC. The MAC is the
  stable cross-API identity and the basis of MQTT topics and HA
  `unique_id`s — see `CONCEPT.md` for the exact rule.

## Before Cutting A Release

`make release` cross-compiles, bundles and extracts the notes; run it
locally first, since CI runs the identical command. Two checks that are
easy to skip and expensive to get wrong:

- `docker build .` — the Dockerfile is not exercised by `make check`,
  so a broken one only surfaces when the release workflow runs.
- The add-on option set, `schema:` and `script/run.sh` must agree. An
  option missing from `run.sh` is silently ignored at runtime; one
  missing from `schema:` makes the Supervisor reject the config.

## When in Doubt

- [`CONCEPT.md`](./CONCEPT.md) is the design source of truth.
- [`README.md`](./README.md) documents the MQTT topic layout, config
  keys and quickstart paths (Docker, HA add-on, plain binary).
- [`changelog.md`](./changelog.md) has the release history.
- [`config-template.yaml`](./config-template.yaml) documents every
  config field inline.
- [`addon/README.md`](./addon/README.md) and
  [`addon/DOCS.md`](./addon/DOCS.md) cover the Home Assistant add-on.
- The sibling project [`go-mtec2mqtt`](https://github.com/SukramJ/go-mtec2mqtt)
  is the structural template for this repo — reuse its coordinator /
  hass / state / web patterns.
- [`docs/provenance.md`](./docs/provenance.md) says how a file names its
  origin and where a fact about UniFi comes from; read it before writing
  a comment that states one.
