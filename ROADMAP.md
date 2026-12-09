# Roadmap

Planned work, in order. `DECISIONS.md` overrules this file wherever they disagree. Phases are lettered (Phase A, Phase B, and so on; after Z comes AA, AB ...) and match decision codes. A phase starts only when its decisions are Decided.

```mermaid
flowchart LR
    A["Phase A<br/>Decisions and spikes"] --> B["Phase B<br/>Ingest and store"] --> C["Phase C<br/>HTTP API"] --> D["Phase D<br/>Rollups, retention, service"] --> E["Phase E<br/>Chart page"] --> F["Phase F<br/>Devices and payload mapping"] --> G["Phase G<br/>Device query"] --> H["Phase H<br/>Devices named by their topic"] --> R
    subgraph R["Cycle"]
        direction LR
        Fe["Feature"] --> M["Maintenance"] --> Fe
    end
```

Keep the diagram in sync with the headings below: one node per phase, in order, then the cycle.

**Task format:** `- [ ] <task> (<codes>). Done when: <check>`
- Codes are the decisions the task depends on.
- The check is something the agent can run or observe: a command, a test, a visible behavior.
- A task fits one session and one reviewable diff. If it doesn't, split it.
- Every phase ends with an `ARCHITECTURE.md` update task. The phase isn't complete until it is ticked.
- Tasks run top to bottom. `[P]` after the checkbox marks a task that can run in parallel with its neighbors because it touches different files.

Note: per the brief, open questions do not block milestones 1 and 2, so the B and C code below was written before its Question rows were triaged. Ticked items passed their checks; they still follow whatever the triage decides.

## Phase A: Decisions and spikes

**Goal:** settle what blocks the later phases.
**Exit:** every row in `DECISIONS.md` is Decided.

- [x] Sample the broker's traffic to see topics and payload shapes (B6, B7, B8). Done when: findings are recorded in the B6-B8 rows.
- [x] Triage the first A, B and C Question rows (A5, A6, A7, A8, B1, B3, B5, B6, B7, B8, B9, B10, B11, C3, C4, C5). Done when: none of them is a Question.
- [x] Remove the old `.env` from every commit and force-push `master` (A8). Done when: `git log --all -S` for the old password finds nothing and GitHub's `master` has no `.env`.
- [x] Triage A9, B12 and C6 (A9, B12, C6). Done when: none of them is a Question.
- [x] Triage B13, C7 and C8 (B13, C7, C8). Done when: none of them is a Question.
- [x] Triage A11 and B14 (A11, B14). Done when: neither is a Question.
- [x] Triage C10 and C11 (C10, C11). Done when: neither is a Question.
- [x] Triage C12 to C15 (C12, C13, C14, C15). Done when: none of them is a Question.
- [x] Triage C16 (C16). Done when: it is not a Question.
- [x] One shared login limit and the 4096/65536 topic cap (B10, C16). Done when: `go test -run TestBasicAuthAndRateLimit .` shows the limit refusing another client, and `-max-topics 70000` refuses to start.
- [x] Discuss C4 (C4). Done when: it is Decided.
- [x] Triage C17 (C17). Done when: it is not a Question.
- [x] API under `/api/`, JSON errors, one forgiving time parser (C4, B12). Done when: `go test -run 'TestParseAbsTime|TestParseTimeParam|TestPayloadTimeFormats|TestAPIRoutesAndErrors' .` passes.
- [x] Discuss the E rows (E2, E3, E4). Done when: each is Decided.

## Phase B: Ingest and store (milestone 1)

**Goal:** a headless Go subscriber stores every numeric reading from Mosquitto in SQLite.
**Exit:** it runs headless for a day against the real broker with no data loss (B4).
**Out of scope:** HTTP, charts.

- [x] Payload parser and MQTT filter matching (B6, B7, B8). Done when: `go test -run 'TestParsePayload|TestTopicMatches' .` passes.
- [x] Schema and batched WAL writer that retries failed commits and drains its queue on shutdown (B2, B3, B10, B11). Done when: `go test -run 'TestWriterRollupHistory|TestTopicLimit' .` passes, every queued reading is counted after shutdown and the topic cap holds.
- [x] Subscriber: persistent session, QoS 1, resubscribe on reconnect, back-pressure instead of dropping (B1, B5). Done when: `go build ./...` passes.
- [x] Use the payload's own timestamp when it has one, receipt time otherwise (B9, B12). Done when: parser tests cover each accepted field and format, a bad or far-future timestamp falling back to receipt time, and the timestamp field not being stored as a reading. Also `TestLateReadingPatchesRollups`: late readings leave rollups identical to on-time arrival.
- [x] Configuration in SQLite: `config` table, `mqmetry config` subcommands, settings read from the database at start (A10, A11). Done when: tests show defaults for unset keys, a set value used at the next start, and no non-credential setting read from the environment.
- [x] Per-topic timestamp field (B12, B13, A11). Done when: tests show a configured field used for matching topics, the default keys for the rest, and receipt time when the configured field is missing.
- [ ] Run against the real broker (B1). Done when: after 10 minutes `/topics` lists the broker's numeric topics and `readings` grows.
- [ ] Day-long headless run (B4). Done when: after 24 h the log shows no failed flush, and a count of messages published by a test client on a dedicated topic at QoS 1 (including some sent during a restart) equals the stored row count for that topic.
- [ ] Update `ARCHITECTURE.md` to match what was built (B codes). Done when: diagram and sections B to J match the code, and B codes are cited.

## Phase C: HTTP API (milestone 2)

**Goal:** stored readings can be listed, queried over a time range and followed live.
**Exit:** `curl` against a running instance returns topics, history at each resolution and a live event stream.
**Out of scope:** the chart page.

- [x] Raw and bucketed history queries, with the rolled-up part and the not-yet-rolled-up tail merged (C2, C3). Done when: `go test -run TestWriterRollupHistory .` shows 1m buckets identical before and after rollup and correct 1h aggregates.
- [x] Handlers for `/topics`, `/history`, `/live` and the SSE hub (C1, C2, C3, C4, C5). Done when: `go vet ./...` and `go build ./...` pass.
- [x] Configurable rollup tiers (C6, C7, C9, C11). Done when: tests with a non-default tier list show rollups, retention and `res=auto` following it, and a changed tier list rebuilt from the data kept.
- [x] Range statistics query (C6, C8, C9). Done when: tests show `/stats` equal to aggregating the raw data directly for ranges that cut through buckets, and `approximate` set when edge raw data is past retention.
- [x] Replace the single basic-auth pair with accounts and roles, off unless `MQMETRY_AUTH_MODE=on` (C5, C10, C12, C13, C14). Done when: tests cover auth off, the default admin created only on an empty table and forced to change its password, each role allowed and refused on each route, session login and logout, basic auth on the API, and `/healthz` open.
- [x] Auth mode switchable on and off between restarts (C10). Done when: `go test -run TestAuthModeSwitch .` covers off, on (default admin), off with an old cookie, and on again with accounts, sessions and dashboards intact.
- [x] Dashboards stored in SQLite, public ones readable by guests (C10, C12, C15). Done when: tests show a guest reading a public dashboard and its topics' data, and refused on a private dashboard, on other topics and on `/topics`.
- [x] `httptest` tests for the handlers (C1, C2, C3, C4). Done when: tests cover `/topics`, `res=auto` choosing the resolution by span, bad parameters returning 400, and a `/live` client receiving a broadcast batch filtered by topic.
- [x] Update `ARCHITECTURE.md` to match what was built (C codes). Done when: diagram and sections B to J match the code, and C codes are cited.

## Phase D: Rollups, retention, service (milestone 4)

**Goal:** the database stays bounded and mqmetry runs as a service that survives restarts.
**Exit:** after `systemctl restart`, data keeps flowing and the rollup watermarks resume where they stopped.
**Out of scope:** the chart page.

- [x] Rollup ticker with resumable watermarks and per-tier retention that never deletes unrolled raw rows (D1, D2). Done when: `go test -run TestWriterRollupHistory .` covers the watermarks, the 1h aggregates and the retention cut.
- [x] systemd unit and env file example under `deploy/` (D3, D4). Done when: `systemd-analyze verify deploy/mqmetry.service` reports no errors.
- [x] Restart test, local (B5, D3). Done when: with a test client publishing at QoS 1 every 100 ms, `systemctl restart` loses no message and the rollup watermarks keep advancing. (Run locally with a throwaway broker and a user unit: 600 sent, 600 stored, two restarts.)
- [ ] Restart test with the installed service (B5, D3). Done when: the same check passes with the installed service and the real broker.
- [x] Update `ARCHITECTURE.md` to match what was built (D codes). Done when: diagram and sections B to J match the code, and D codes are cited.

## Phase E: Chart page (milestone 3)

**Goal:** a browser page charts history and live data.
**Exit:** opening the page shows the user's charts moving with live data, and dragging a range loads history.
**Out of scope:** alerts, account management in the page (the `user` CLI does it).

- [x] Embedded page with uPlot: dashboards of user-chosen charts, topic search, range buttons (E1, E2, E4, E5, C15). Done when: `/` serves the page from the binary and a saved dashboard's charts show `/api/history` for its range (checked with a headless browser on synthetic data, light and dark, user and guest).
- [x] Ring buffer per chart appended from `/api/live` (E1). Done when: points arrive without a reload, rows older than the window are dropped, and the buffer is capped.
- [x] Drag to zoom with a way back to live (E1, E3). Done when: a drag loads that range on every chart and pauses live updates until "Back to live".
- [x] Login form and forced password change (C13, C14, E5). Done when: a guest sees only public dashboards and a Log in button, and an account that must change its password is asked first.
- [ ] Check with real data (E1). Done when: live charts move for an hour, and the tab's memory stays flat.
- [x] Update `ARCHITECTURE.md` to match what was built (E codes). Done when: diagram and sections B to J match the code, and E codes are cited.

## Phase F: Devices and payload mapping

**Goal:** payloads with records (like `data.imp[]`) become devices with events, configured in a dialog and shown with dashboard widgets.
**Exit:** a camera payload with a list of records per message, mapped in the dialog, shows its device in the device list, with records, counts per category and averages over any range.
**Out of scope:** re-applying a changed mapping to old data (F3).

- [x] Last payload per topic kept, `GET /api/samples?topic=` (F3). Done when: tests show the newest payload per topic survives a restart.
- [x] Mappings stored in SQLite, applied at ingest; mapped topics skip flattening (F1, F8). Done when: tests map a camera sample into records with the right device, time (zone applied), labels and measures, and no `imp/0/...` readings.
- [x] Events table, retention and hourly aggregates (F2, F9). Done when: tests show group-by counts and averages per label equal to brute force, and ranges past retention answered from the aggregates.
- [x] Mapping and device API with permissions (F4, F5, C12). Done when: tests show users creating mappings, only the creator or an admin editing them, and guests refused.
- [x] Mapping dialog with tree, roles, zone and live preview; delete old series button (F4, F7). Done when: checked in a browser with a camera sample.
- [x] Keep one example per kind of message, and count messages without records as "seen" (F3, F5). Done when: `TestSamplesPerShapeSurviveRestart` and `TestHeartbeatMarksDeviceSeen` pass, and the dialog switches between a records message and a heartbeat in a browser.
- [x] Offline time per device, the device type's as default (F5). Done when: `TestDeviceOfflineAfter` and `TestDevicesTableUpgrade` pass and the device page sets and resets it in a browser.
- [x] Several device types on one topic, told apart by conditions (F10). Done when: `TestDeviceTypesOnOneTopic` passes and the dialog makes a camera and a counter type on one topic in a browser.
- [x] Triage F11 (F11). Done when: it is not a Question.
- [x] The example picker shows which device type takes each kind of message (F11). Done when: checked in a browser on a topic with two types.
- [ ] Check on the host with a real device (F1, F5). Done when: a real topic with records, mapped in the dialog, shows its device with records arriving and the right local times.
- [x] Device list and device page (F5). Done when: the list shows last seen and online/offline, and a device page shows its widgets.
- [x] Widgets: stat tile, bar by label, records table, gauge and status (F6). Done when: each renders on synthetic data in light and dark, and can be added to a dashboard.
- [x] Update `ARCHITECTURE.md` to match what was built (F codes). Done when: diagram and sections B to J match the code, and F codes are cited.

## Phase G: Device query

**Goal:** find devices by status, type and location, on the Devices page, over the API and in a dashboard widget.
**Exit:** a location from the messages or set by hand narrows the device list, and a public device-list widget shows offline devices to guests as they go offline.
**Out of scope:** maps and coordinates; a location is text.

- [x] Location from a device type's field, overridden by hand (G1). Done when: `TestDeviceLocationAndQuery` passes and the device page sets and clears a location in a browser.
- [x] `GET /api/devices` filters and the Devices page filter row (G2). Done when: `TestDeviceLocationAndQuery` passes and the filters combine in a browser.
- [x] Device-list widget, and what guests may see through it (G3). Done when: `TestDeviceLocationAndQuery` passes and the widget is added from the Devices page and edited on a dashboard in a browser.
- [x] Device widgets reload in live mode (G4). Done when: a status widget turns offline without a page reload.
- [x] Update `ARCHITECTURE.md` to match what was built (G codes). Done when: sections match the code, and G codes are cited.

## Phase H: Devices named by their topic

**Goal:** topics whose messages carry no device id, such as `<prefix>/<id>/state`, become devices like any other.
**Exit:** sensors and gateways under one wildcard filter, told apart by their payload, each show up as a device named by its topic level, including sensors whose messages hold nothing to chart.
**Out of scope:** taking part of a level (a pattern inside `gw_sensor_<id>`).

- [x] Device id from a topic level, and status-only types (H1, H3). Done when: `TestDeviceIdFromTopicLevel` passes.
- [x] Dialog: level picker, guessed level, wildcard filter and the topics it covers (H1, H2). Done when: a sensor and a gateway type on one wildcard filter are made in the dialog in a browser.
- [x] Payloads list grouped per pattern (H4). Done when: in a browser, sensors under one type show as one row and unconfigured `<prefix>/<id>/state` topics as one `<prefix>/+/state` row.
- [x] Location dropdowns (G5). Done when: `TestDeviceLocationAndQuery` passes with whole-location matching, `-` and the refusal of a location no message reports, and in a browser the filter, the widget and the device page offer only listed locations.
- [x] No orphaned device types (H5). Done when: `TestNoOrphanDeviceTypes` passes, and in a browser an orphan type gets its own row, a shadowed copy is marked, and the dialog refuses both kinds of save.
- [x] Update `ARCHITECTURE.md` to match what was built (H codes). Done when: sections match the code, and H codes are cited.

## Cycle: feature and maintenance

No end state. Once the planned phases are done, work repeats this loop. Each turn is a small phase of its own: new decisions first, then tasks.

**Feature turn**
1. Add the idea as a Question row in `DECISIONS.md`. Triage it to TBD, Inspect or Decided.
2. When its rows are Decided, add tasks here under a new lettered phase, in the usual task format.
3. Build, verify, and tick each task only when its check passes.
4. End the phase by updating `ARCHITECTURE.md` to match what was built.

**Maintenance turn** (monthly, or per release)
- [ ] Dependencies reviewed and upgraded where needed (A6). Done when: `go.mod`/`go.sum` updated with `go get -u`, and `go test ./...` passes.
- [ ] Bugs and incidents triaged. Done when: each has a task or a Decided won't-fix.
- [ ] Docs match reality. Done when: no Decided row contradicts the code or `ARCHITECTURE.md`.
- [ ] Stale rows closed or reopened. Done when: no TBD or Inspect row is older than one cycle.
