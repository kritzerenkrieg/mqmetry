# mqmetry

How the system is built. `DECISIONS.md` overrules this file wherever they disagree. Cite decision codes (`B2`) instead of restating the choice or its reason. Update this file at the end of every phase so it describes the system as built.

Status: Phases B, C and D are built and tried locally against a throwaway broker, including accounts, roles, dashboards, settings in SQLite, configurable tiers and `/api/stats`; not yet run against the real broker. The chart page (E) is built. Devices and payload mapping (F) are built.

```mermaid
flowchart LR
    Broker["Mosquitto broker"] -- MQTT QoS 1 --> mqmetry["mqmetry (one Go binary)"]
    mqmetry --> DB[("mqmetry.db (SQLite, WAL)")]
    Browser["Browser"] -- "HTTP: /api/..." --> mqmetry
```

## A. Purpose and scope

Records numeric MQTT readings and charts them, history and live, from one binary and one database file (A1).

**Goals**
- Keep every numeric reading the broker delivers, through restarts (B4, B5).
- Answer any time range quickly by switching between raw data and rollups (C2, C3).

**Non-goals**
- Alerting, dashboards editing, device management, Home Assistant integration (all were in the dropped platform, A2).
- Fine-grained permissions: three fixed roles only (C10, C12).
- Extra services: no Prometheus, Grafana, Postgres or Node at runtime (A1).

## B. Context

| Actor / external system | Direction | Interface |
|---|---|---|
| Mosquitto broker (B1) | in | MQTT 3.1.1, persistent session, QoS 1 subscriptions to the configured filters (B6) |
| Browser | both | the chart page, HTTP JSON and Server-Sent Events (C1, C4, E1) |
| Reverse proxy (optional) | in | HTTP to the listen address; mqmetry's own accounts are optional (C5, C10) |

## C. Components

```mermaid
flowchart LR
    Sub["Subscriber<br/>ingest.go"] -- "chan Reading<br/>(blocking)" --> W["Writer<br/>store.go"]
    W -- "batched tx" --> DB[("SQLite")]
    W -- "after commit" --> Hub["SSE hub<br/>api.go"]
    M["Maintenance<br/>tiers.go"] -- "rollups, retention" --> DB
    CLI["mqmetry config / user"] -- "settings, accounts" --> DB
    API["HTTP handlers<br/>api.go"] -- "read pool" --> DB
    Hub --> API
```

| Component | Responsibility | Depends on | Owns (data/state) |
|---|---|---|---|
| Subscriber | Connects with a fixed client id and `CleanSession=false` without blocking startup (the HTTP side comes up while the broker is down), resubscribes on every connect, skips retained and excluded messages (B6, B7), keeps the newest message of each shape per topic (F3), turns each message on a topic with device types into records of the first type whose conditions hold (F1, F8, F10) and all others into readings (B8), stamped with the payload's own timestamp when it has a trusted one (keys configured per topic filter first, then the defaults: B12, B13), receipt time otherwise (B9). | broker | MQTT session |
| Writer | Batches readings and device records (B11, F2), assigns topic ids (B3, B10), commits one transaction per batch, retries on failure, drains on shutdown (B5). Late readings behind a tier's watermark also update that tier's bucket in the same transaction, for every tier concerned (B14); late records behind the event watermark update their hour's aggregates the same way (F9). | Store | `readings`, `topics`, `events`, `devices`, late-bucket patches |
| Maintenance | Every 30 s advances each tier: the finest from raw readings up to its last closed bucket, each coarser one from the tier below up to that tier's watermark; every 10 min applies retention per level, never past what the next level has rolled up (D1, D2, C9). Also rolls closed hours of records into `event_agg`, deletes records past `retain_events` in whole hours (F9), and saves changed payload samples (F3). | Store | `rollups`, `event_agg`, `samples`, `meta` watermarks |
| Settings | Loads every non-secret setting from SQLite at start (A10, A11); `mqmetry config` edits them; tiers no longer configured are dropped and new ones rebuilt from the finest data kept (C9). Old environment variables for these settings are ignored with a warning. | Store | `config`, `subscriptions`, `exclusions`, `timestamp_fields`, `tiers` |
| HTTP handlers | Under `/api/` (C4): `topics`, `history`, `stats` (C8), `live` (C1-C3), `dashboards` (C15), `samples`, `mappings` and `devices` (F3-F5), and with accounts on `login`, `logout`, `me/password`, `users` (C10, C13); errors as JSON; `/healthz` at the root. Each route names the lowest role it needs (C12); guests reach only topics on public dashboards, also on `/live`. `/healthz` and the page are always open. | Store, Hub, Authenticator | none |
| Authenticator | Checks passwords (PBKDF2), caches successful basic-auth checks by the hash they matched, limits failed attempts, one limit shared by all clients (C13, C16). | Store | cache, failure counts |
| Chart page | `web/app.js`: dashboards of user-chosen charts (E2), topic search, range buttons, drag to zoom (E3), live ring buffer per chart from `/api/live`, login and password dialogs (E5). `web/devices.js`: device list and page, the payloads list grouped per pattern (H4), the mapping dialog with live preview (F4, F5), and the widgets stat, gauge, bars by label, records table, status and device lines (F6); the device list filters by status, type and location, and a device-list widget keeps such a filter (G2, G3); device widgets reload every 30 s in live mode (G4). Plain JS, no build step; uPlot embedded (E4). | HTTP API | browser state only |
| SSE hub | Fans committed batches out to `/live` clients, filtered by topic; disconnects a client that falls behind. | Writer | client list |
| Store | Two pools on one file: a single-connection writer and a read-only pool (WAL lets them run together). Keeps the topic list and last values in memory. | SQLite | in-memory topic map |

## D. Key flows

**Ingest**
1. Broker → Subscriber: a message arrives; retained/excluded ones are dropped (B6, B7).
2. Subscriber: the payload becomes 0..64 readings, stamped with the payload's timestamp or the receive time (B8, B9, B12); each is sent on the writer channel, blocking if full.
3. Writer → SQLite: every 1 s or 1000 readings, one transaction inserts them and updates `topics.last_*` (B2, B11).
4. Writer → Hub: after the commit, the batch goes to live clients.

**History query**
1. Browser → `/api/history?topic=..&from=..&to=..&res=auto`; `from`/`to` in any format of C4 (e).
2. Handler picks raw up to 1 h, else the finest tier giving at most about 3000 buckets (C2, C9), or the tier named in `res`.
3. Store reads the tier's stored buckets up to its watermark and aggregates the part after it from the next finer level, down to raw data, merging buckets in Go.

**Range statistics** (`/api/stats`, C8)
1. The range is split into whole buckets of the coarsest tier that fits, with finer tiers for the partial edges and raw readings for the finest edges.
2. Where a raw edge is past raw retention, the finest tier's bucket covering it is used whole and the result is marked `approximate`.

**Shutdown (SIGTERM)**
1. Subscriber disconnects (the broker queues further QoS 1 messages for the session).
2. Hub and HTTP server close.
3. Writer drains its channel, commits, returns; the WAL is checkpointed into the main file.

## E. Data

| Entity | Fields that matter | Stored in | Lifetime |
|---|---|---|---|
| Topic | `id`, `name` (unique), `last_ts`, `last_value` | `topics` | forever; at most `max_topics`, 4096 by default, up to 65536 (B10) |
| Reading | `ts` (ms), `topic` (id), `value`; indexes `(topic, ts)` and `(ts)` | `readings` | 7 days by default, never before rolled up (D2) |
| Bucket | `tier` (width ms), `topic`, `ts` (bucket start), `n`, `sum`, `min`, `max`, first and last value with their offset in the bucket; about 71 B a row | `rollups` | per tier; 1m and 1h forever by default (C9, C11, D2) |
| Watermarks | `wm:<width>`: everything before it is rolled up in that tier; `cut:raw`: raw readings before it are deleted; `events:wm` and `events:cut` the same for records | `meta` | forever |
| Settings | plain settings; subscribe and exclude filters; per-topic timestamp fields; tiers with retention | `config`, `subscriptions`, `exclusions`, `timestamp_fields`, `tiers` | until changed (A11) |
| Account | `name`, `role` (admin or user), PBKDF2 hash, salt and iteration count, `must_change` | `users` | until removed; the last admin cannot be removed (C10, C14) |
| Session | sha256 of the cookie token, `user`, `expires` | `sessions` | 30 days; ended by logout or password change (C13) |
| Dashboard | `name`, `owner`, `public`, `spec` (JSON: range and charts; a chart is a line of topics or a widget, F6; responses add each chart's `resolved` topics) | `dashboards` | until removed; made with auth off or left by a removed owner, it belongs to the oldest admin (C15) |
| Sample | newest message of each shape per MQTT topic, as received (at most 64 KiB each, 4 shapes per topic, 32 MiB in all) | `payload_samples` | replaced by the next message of the same shape (F3) |
| Mapping (device type) | `name`, `filter`, `spec` (records path, device, time and zone, labels, measures, default offline time, conditions that tell types on one topic apart, F10; location field, G1; device id from a topic level, H1; no measure or label for a status-only type, H3), `owner` | `mappings` | until removed; removing it removes its devices and records (F1, F4) |
| Device | `mapping`, `key` (value of the device field), `name`, first and last seen (records, and messages without records that name the device), its own offline time or none, a location set by hand and the latest one from its messages (G1) | `devices` | until its mapping is removed (F5) |
| Record | `device`, `ts`, `labels` (JSON strings), `measures` (JSON numbers) | `events` | 90 days by default (`retain_events`), deleted in whole hours, never before aggregated (F2, F9) |
| Record aggregate | `device`, hour, label name and value (or all), measure (or count), `n`, `sum`, `min`, `max` | `event_agg` | forever (F9) |

## F. Interfaces and contracts

| Interface | Kind | Spec location |
|---|---|---|
| `GET /api/topics`, `/api/history`, `/api/stats`, `/api/live`, `GET /healthz` | HTTP / SSE | C4; handlers in `api.go`; time formats in `timefmt.go` |
| Settings | SQLite tables, `mqmetry config list/get/set/unset/add/remove` | `settings` and `runConfigCmd` in `config.go` (A11) |
| Environment | `MQMETRY_DB`, `MQTT_USERNAME`, `MQTT_PASSWORD`, `MQMETRY_AUTH_MODE` | `loadEnv` in `main.go` (A11a) |
| Service | systemd unit, env example, installer | `deploy/` (D3, D4) |
| `/api/me`, `/api/login`, `/api/logout`, `/api/me/password`, `/api/users`, `/api/dashboards` | HTTP JSON | handlers in `api.go`; README |
| `/api/samples`, `/api/sample`, `/api/mappings`, `/api/devices` | HTTP JSON | handlers in `api_devices.go`; README |
| `mqmetry user list/add/passwd/role/remove` | CLI | `runUserCmd` in `auth.go` |
| Database file | SQLite file | schemas in `store.go`, `tiers.go`, `config.go`, `auth.go`, `dashboards.go`, `devices.go` |

## G. Stack

| Need | Choice | Decision |
|---|---|---|
| Language | Go, static binary (`CGO_ENABLED=0`) | A3, A6 |
| MQTT client | `eclipse/paho.mqtt.golang` | A6 |
| Storage | SQLite via `modernc.org/sqlite`, WAL | B2, A6 |
| Chart | uPlot, embedded | E1, E4 |

## H. Quality targets

| Attribute | Target | How checked |
|---|---|---|
| Data loss | none over a 24 h headless run, including a restart | B4; Phase B and D roadmap checks |
| Data loss across restarts | none | restart test: 600 QoS 1 messages at 100 ms with two `systemctl restart`s, 600 stored (run locally) |
| History correctness | buckets equal direct aggregation of raw data, before, during and after rollup, and after a tier change | `TestWriterRollupHistory`, `TestTierBucketsAndChanges` |
| Statistics correctness | `/api/stats` equals direct aggregation for random ranges, including late readings; `approximate` only past raw retention | `TestRangeStatsExact` |
| Bounded growth | each level deleted after its retention, never before the next level has it | `TestWriterRollupHistory`, `TestTierBucketsAndChanges` |
| Record queries | counts, sums, averages, min and max per label equal direct aggregation of the records, also after old records are deleted and for late records | `TestEventQueriesAndAggregates` |
| Payload mapping | the camera payload maps to the right device, local time, labels and measures; bad mappings refused | `TestExtractCameraPayload`, `TestMappedIngestAndAPI` |

## I. Constraints

- One binary and one database file, no extra daemons (A1).
- Runs on a small host near the broker; no GPU, little RAM.
- Secrets only from the environment, never in the repo (A8).

## J. Repository layout

```
main.go          environment, subcommands, wiring, shutdown order
config.go        settings in SQLite, `config` subcommand, maintenance loop
ingest.go        MQTT subscriber, payload parsing, topic filters
timefmt.go       one timestamp parser for payloads and API parameters (C4)
store.go         schema, topics, writer
tiers.go         rollup tiers, retention, history buckets, range statistics
api.go           HTTP handlers, roles, SSE hub, embedded web/
auth.go          accounts, sessions, password checks, `user` subcommand
dashboards.go    dashboards and the public-topic list
mqmetry_test.go  tests (parser, filters, writer, rollups, retention)
auth_test.go     tests (accounts, roles, sessions, dashboards, guest access)
timefmt_test.go  tests (time formats, API routes, JSON errors, /api/live)
tiers_test.go    tests (tiers, stats against brute force, settings, per-topic timestamps)
web/             chart page (index.html, app.js, app.css) and vendored uPlot
deploy/          systemd unit, env example, install script (D3, D4)
scripts/         check_dlad.py
```
