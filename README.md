# mqmetry

Subscribe to an MQTT broker, store numeric readings in SQLite, serve them over HTTP and chart them. One Go binary, one database file, no extra daemons.

Work in progress, run with [DLAD](https://github.com/kritzerenkrieg/dlad): start with [DECISIONS.md](DECISIONS.md), then [ARCHITECTURE.md](ARCHITECTURE.md) and [ROADMAP.md](ROADMAP.md). Agent rules are in [AGENTS.md](AGENTS.md).

## Live demo

**[mqmetry.kuritzu.de](https://mqmetry.kuritzu.de)**, view only, as a guest. 100 simulated devices in ten message formats (flat readings, a list of records per message, nested fields, two device types on one topic) send a heartbeat once a minute; each minute any of them may drop out for three minutes, so some are always offline.

![A public dashboard: a camera's records by category, a count, and line charts of several devices](docs/dashboard.png)

![The device list with online and offline status](docs/devices.png)

![One camera's page: status, counts, averages, records over time by category and the latest records](docs/device.png)

## Run

```bash
CGO_ENABLED=0 go build -o mqmetry .
./mqmetry config -db mqmetry.db set broker tcp://broker:1883
./mqmetry config -db mqmetry.db list            # every setting, defaults marked
MQTT_USERNAME=... MQTT_PASSWORD=... ./mqmetry -db mqmetry.db
```

Settings live in the database and take effect at the next start (`./mqmetry config` for help): broker, client id, listen address, subscribe and exclude filters, per-topic timestamp fields, raw retention, rollup tiers, topic cap, batching. The environment holds only `MQMETRY_DB`, `MQTT_USERNAME`, `MQTT_PASSWORD` and `MQMETRY_AUTH_MODE`.

```bash
./mqmetry config add timestamp-field 'sensors/#' timestamp_ms   # payload key with the reading time
./mqmetry config add tier 1d                                   # extra tier, kept forever
./mqmetry config add tier 1m 90d                               # change a tier's retention
./mqmetry config set retain_raw 14d
```

As a service: `deploy/install.sh` (as root, after building) installs the binary, the `mqmetry` user, `/etc/mqmetry/mqmetry.env` from `deploy/mqmetry.env.example`, and the systemd unit.

## Accounts

Off by default: every request has full access. Set `MQMETRY_AUTH_MODE=on` to require login; it can be switched back and forth at any restart, keeping accounts, sessions and dashboards. On first start with no accounts, an `admin` account with password `admin` is created; it can do nothing but change its password until it does. Roles: `admin` (everything, including accounts), `user` (all data; own dashboards), and guests (not logged in: public dashboards and their topics only).

```bash
./mqmetry user -db mqmetry.db list
./mqmetry user -db mqmetry.db add <name> <admin|user>   # password read from stdin
./mqmetry user -db mqmetry.db passwd <name>             # must be changed at next login
./mqmetry user -db mqmetry.db role <name> <admin|user>
./mqmetry user -db mqmetry.db remove <name>
```

## API

All routes are under `/api/`; errors are JSON `{"error": "..."}`. Times in responses are unix milliseconds.

- `GET /api/topics`: every stored topic with its last value.
- `GET /api/history?topic=a/b&topic=c/d&from=<time>&to=<time>&res=auto|raw|1m|1h`: columnar series; `auto` is raw up to 1 h, then the finest tier giving at most about 3000 points; `res` can also name a tier (`1m`, `1h`, ...). `from`/`to` take epoch seconds, ms, µs or ns, ISO 8601 (`2026-12-08T10:00:00Z`, `2026-12-08 17:00+07:00`, `2026-12-08`), HTTP dates, or relative times (`now`, `now-1h`, `-7d`). A time without a zone is UTC.
- `GET /api/stats?topic=a/b&from=<time>&to=<time>`: per topic `count`, `min`, `max`, `avg`, `sum`, `first`/`first_ts`, `last`/`last_ts` over exactly `[from, to)`; `approximate` when part of the range is only known from whole buckets because its raw data was deleted.
- `GET /api/live?topic=<filter>`: Server-Sent Events, each a JSON array of `[ts_ms, topic, value]`.
- `GET /api/me`: who you are (`auth`, `name`, `role`, `must_change`).
- `GET /api/dashboards`, `GET|PUT|DELETE /api/dashboards/{id}`, `POST /api/dashboards`: `{"name", "public", "range_ms", "charts": [{"title", "topics": [names or MQTT filters]}]}`.
- Devices (users; guests only for devices with a widget on a public dashboard, or that a device-list widget there can show):
  - `GET /api/samples`, `GET /api/sample?topic=`: per topic the newest message of each kind (shape), whether any holds records or text, the device types whose filter matches (`mappings`) and those that take at least one of its kinds of message (`takers`). `POST /api/mappings/preview` takes `"example": <index>` to preview one of them.
  - `GET|POST /api/mappings`, `PUT|DELETE /api/mappings/{id}`, `POST /api/mappings/preview` (what a mapping makes of a topic's last payload), `POST /api/mappings/{id}/delete-old-series`. A mapping is `{"name", "filter", "spec": {"records": "data.imp[]", "device": "data.id" (or `"device_level": 2` to take the id from that level of the topic), "time": "data.imp[].timestamp", "zone": "Europe/Berlin", "labels": [...], "measures": [...], "offline_after": 300, "location": "data.site", "when": [{"path": "action", "equals": ["send_data", "device_info"]}]}}`; its creator or an admin may change it. Saving refuses a type that could never get a message: give `"topic"` (the topic it is made from) to have the filter checked against it, and a copy of another type's filter and conditions is refused. `when` tells several device types on one topic apart: a message goes to the first type whose conditions all hold (empty `equals`: the field only has to be present); types with conditions are tried first.
  - `GET /api/devices?status=online|offline&mapping=<device type id>&location=<text>` (all optional; location matches the whole location in any case, `-` for devices without one), `GET|PUT /api/devices/{id}` (`{"name"}`, `{"offline_after": seconds}` with `null` for the device type's default, and/or `{"location": "text"}`, one that some device's messages report, with `null` to go back to the location from its messages), `GET /api/devices/{id}/records?from=&to=&limit=`, `GET /api/devices/{id}/query?agg=count|sum|avg|min|max&measure=&group=<label>&bucket=auto|1h&filter=<label>:<value>&from=&to=`.
  - Dashboard charts may also be widgets: `{"type": "stat"|"gauge"|"bar"|"table"|"status", "device": id, "agg", "measure", "group", "min", "max"}`, a stat, gauge or status of one topic, or a device list `{"type": "devices", "status", "mapping", "location"}`.
- With accounts on: `POST /api/login {"user","password"}` (sets a session cookie), `POST /api/logout`, `POST /api/me/password {"old","new"}`, and for admins `GET|POST /api/users`, `PUT|DELETE /api/users/{name}`. Scripts can send HTTP basic auth instead of the cookie. Request bodies must be `application/json`.
