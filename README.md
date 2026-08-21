# IoT Management Platform

Configuration-driven, device-agnostic IoT management platform between generic MQTT devices and external consumers (initially Home Assistant).

## Core Principle

The device publishes telemetry; the platform defines what that telemetry means, how state/status are derived, and how it is exposed externally.

**Device firmware must know only:**
- MQTT
- Its `client_id`
- Its telemetry topic: `{DEVICE_TOPIC_PREFIX}/{client_id}` (default: `iotdevice/{client_id}`)
- Its JSON telemetry format

**Device firmware must NOT know:**
- Home Assistant, HA Discovery, entity definitions/types, status rules, HA metadata, dashboards, integrations, or backend/database structure

## Canonical Device Identity

**Canonical external device ID = MQTT client_id.**

No second identifier is required for normal operation. A DB-internal UUID is allowed only as an implementation detail and never replaces `client_id`.

## Device MQTT Protocol — Exactly Two Rules

1. **Topic:** Every device publishes telemetry to `{DEVICE_TOPIC_PREFIX}/{client_id}` (default: `iotdevice/{client_id}`)
2. **Payload:** Payload must be JSON, e.g. `{"value":5}`, `{"temperature":28.4,"humidity":72.1}`

The device does not define field semantics; architecture configuration does.

## Architecture Configuration

Central `architecture.yaml` defines device definitions, telemetry schemas, field types, status rules, and HA integration mappings. Runtime telemetry never silently rewrites this configuration.

```yaml
devices:
  ESP32-DUMMY1:
    name: "ESP32 Dummy 1"
    telemetry:
      value:
        type: integer
        entity_type: sensor
        name: "Value"
        unit: null
        required: true
        min: 0
        max: 9
    status:
      enabled: true
      method: mqtt_activity
      timeout: 30
    integrations:
      home_assistant:
        enabled: true
        device:
          name: "ESP32 Dummy 1"
          manufacturer: "Inovasi"
          model: "ESP32 MQTT Device"
```

## Architecture

```
MQTT Client ID
    ↓
iotdevice/{client_id}
    ↓
JSON telemetry
    ↓
IoT Management Platform
    ↓
Architecture Configuration
    ↓
Device / Field / State / Status Model
    ↓
Integration Adapters
    ├── Home Assistant
    ├── Web UI
    ├── REST API
    └── Future integrations
```

## Technology Stack

- **Backend:** Python, FastAPI, Paho MQTT, SQLAlchemy, Pydantic, Alembic, PostgreSQL
- **Frontend:** React, TypeScript, Vite
- **Deployment:** Docker, Docker Compose

## Project Structure

```
iot-management/
├── backend/
│   ├── app/
│   │   ├── api/          # REST API + WebSocket
│   │   ├── config/       # Env settings + architecture config
│   │   ├── devices/      # Device registry, discovery, configuration
│   │   ├── mqtt/         # MQTT worker
│   │   ├── state/        # Runtime state management
│   │   ├── status/       # Device status engine
│   │   ├── integrations/
│   │   │   └── homeassistant/  # HA adapter
│   │   ├── database/     # SQLAlchemy models + session
│   │   ├── events/       # Internal event system
│   │   └── main.py       # FastAPI app entry
│   ├── tests/            # pytest tests
│   └── Dockerfile
├── frontend/
│   ├── src/              # React + TypeScript UI
│   └── Dockerfile
├── migrations/           # Alembic migrations
├── docker-compose.yml
├── .env.example
└── README.md
```

## Deployment

### Docker Compose

```bash
cp .env.example .env
# Edit .env with your MQTT broker, DB, HA settings
docker compose up -d
```

Services:
- `iot-management` — FastAPI backend on port 8000
- `postgres` — PostgreSQL database
- `frontend` — React UI on port 8080

### Local Development

```bash
# Backend
cd backend
pip install -r requirements.txt
uvicorn app.main:app --reload

# Frontend
cd frontend
npm install
npm run dev
```

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `MQTT_HOST` | `localhost` | MQTT broker host |
| `MQTT_PORT` | `1883` | MQTT broker port |
| `MQTT_USERNAME` | | MQTT username |
| `MQTT_PASSWORD` | | MQTT password |
| `DATABASE_URL` | | PostgreSQL connection string |
| `API_HOST` | `0.0.0.0` | API bind host |
| `API_PORT` | `8000` | API port |
| `HA_DISCOVERY_PREFIX` | `homeassistant` | HA Discovery topic prefix |
| `DEVICE_TOPIC_PREFIX` | `iotdevice` | Device telemetry topic prefix |
| `DEVICE_STATUS_TIMEOUT` | `60` | Default status timeout (seconds) |
| `LOG_LEVEL` | `INFO` | Logging level |

## REST API

```
GET  /api/devices
GET  /api/devices/{client_id}
GET  /api/devices/{client_id}/configuration
PUT  /api/devices/{client_id}/configuration
GET  /api/devices/{client_id}/state
GET  /api/devices/{client_id}/events
GET  /api/integrations
GET  /api/integrations/home-assistant
GET  /api/events
```

## WebSocket

```
WS /ws/events
```

Streams internal events in real-time: `device.discovered`, `device.online`, `device.offline`, `telemetry.received`, `state.changed`, `telemetry.invalid`, `mqtt.connected`, `mqtt.disconnected`, `integration.connected`, `integration.disconnected`.

## Device Status

Status is an architectural concern, not firmware behavior. Extensible methods:

- `mqtt_activity` — telemetry received → `last_seen` updated → ONLINE; `last_seen + timeout` exceeded → OFFLINE
- `mqtt_lwt` — MQTT Last Will and Testament
- `heartbeat` — periodic heartbeat
- `custom` — custom logic
- `disabled` — status tracking disabled

## Home Assistant Integration

HA is an **output adapter**, never the internal device model or registry. The platform's HA adapter reads architecture configuration and generates MQTT Discovery.

Devices never publish `homeassistant/...` topics.

For a configured `ESP32-DUMMY1/value`, the adapter publishes:
```
homeassistant/sensor/ESP32-DUMMY1/value/config
```

### State forwarding flow

1. Device publishes JSON telemetry to `iotdevice/{client_id}`
2. MQTT Worker receives it, updates state, and emits a `state.updated` event
3. HA Adapter (subscribed to the event bus) publishes the full JSON payload (retained) to `iotdevice/{client_id}/state`
4. HA receives the state message and applies the entity's `value_template` (default: `{{ value_json.<field_name> }}`) to extract the value

The state topic (`iotdevice/{client_id}/state`) is a **separate subtopic** from the device telemetry topic (`iotdevice/{client_id}`) to avoid feedback loops — the MQTT Worker only processes the latter.

### HA entity mapping

Per-field HA attributes are configured directly on the telemetry field, not in a separate `entities` block:

| YAML key | Purpose | Default |
|----------|---------|---------|
| `entity_type` | HA platform (sensor, binary_sensor, switch, …) | `sensor` |
| `ha_platform` | Override HA platform | `entity_type` |
| `ha_name` | Entity name in HA | field `name` |
| `ha_device_class` | e.g. temperature, humidity, battery | — |
| `ha_state_class` | e.g. measurement, total | — |
| `ha_unit` | Unit shown in HA | field `unit` |
| `ha_icon` | e.g. `mdi:thermometer` | — |
| `ha_value_template` | Jinja2 template to extract value | `{{ value_json.<field_name> }}` |

## Tests

```bash
cd backend
pytest
```

Tests cover:
- Client ID → canonical ID
- Topic → device identification
- JSON parsing
- Invalid JSON handling
- Configuration-driven field definitions
- Status methods/timeouts
- HA Discovery generation
- Environment-based settings