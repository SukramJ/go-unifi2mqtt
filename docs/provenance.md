# Provenance: where the files and the facts come from

## Where the files come from

1. The second line of a file's head names the project's authors, those of
   [`AUTHORS`](../AUTHORS). A file with a portion of another project names it on
   the same line, with holder and licence:

   ```text
   // SPDX-License-Identifier: MIT
   // Copyright (C) 2026 The go-unifi2mqtt Authors. Portions derived from <project>, Copyright <years> <holder>, <licence>.
   ```

   A portion is about five statements, members or table rows in the source's
   order that neither a protocol nor a required behaviour fixes; in doubt it is
   one.
2. A file, or a connected part of it, that follows a source file function by
   function says so in a comment of its own:
   `// Structure: parallel to <path> (<project>) — <reason>.`
3. Comments and pages are in this project's own words. Another project is
   described, not judged. A comment or a page says what holds and why, without
   the number of a working paper.

`script/headercheck` holds this with the tests: the heads, the notices in
[THIRD-PARTY-NOTICES.md](../THIRD-PARTY-NOTICES.md), the labels, and the lists
beside it (`works.tsv`, `unheaded.tsv`, `decided.tsv`, `labelled.tsv`). It holds
what a file says, not whether it says enough: a portion without a word of it is
found by comparing with the sources, which is a read.

## Where the facts come from

A comment or a page that states what a console, a broker or Home Assistant does
can be checked against one of these:

| Fact | Source |
| --- | --- |
| Integration API: paths, fields, enum values | the OpenAPI document the console serves at `/proxy/network/integration/openapi/document.json`; versions are archived in [beezly/unifi-apis](https://github.com/beezly/unifi-apis). Read for this bridge: 10.5.67 and 10.6.90 |
| Classic controller API | undocumented. What the client expects is what its tests in `internal/unifi/classic` serve |
| Topics and payloads | [mqtt-smarthome 2.0](https://github.com/mqtt-smarthome/mqtt-smarthome/blob/master/SPEC.md), and [`CONCEPT.md`](../CONCEPT.md#5-mqtt-topic-layout) for this bridge's items |
| MQTT discovery | [Home Assistant Core](https://github.com/home-assistant/core), `homeassistant/components/mqtt`, read at 2026.12; go-ha-catalog has its vocabulary as data |

A schema is cited by path and field name, in own words and without its example
values. The fixtures in `internal/unifi/integration/testdata` follow it with
invented values; the README beside them says how. A behaviour that none of these
shows is written as not verified.
