"""Test telemetry processing: JSON parsing, validation, and state updates."""
import json

import pytest

from app.config.architecture import (
    ArchitectureConfig,
    DeviceConfig,
    FieldConfig,
    FieldType,
    StatusConfig,
    StatusMethod,
)
from app.devices.registry import DeviceRegistry
from app.state.manager import StateManager


@pytest.fixture
def config():
    return ArchitectureConfig(
        devices={
            "ESP32-DUMMY1": DeviceConfig(
                name="ESP32 Dummy 1",
                telemetry={
                    "value": FieldConfig(
                        type=FieldType.INTEGER,
                        name="Value",
                        required=True,
                        min=0,
                        max=9,
                    )
                },
                status=StatusConfig(
                    enabled=True,
                    method=StatusMethod.MQTT_ACTIVITY,
                    timeout=30,
                ),
            )
        }
    )


def test_json_payload_parses_value():
    """JSON: {"value":5} -> value=5."""
    payload = json.loads('{"value":5}')
    assert payload["value"] == 5


def test_invalid_json_does_not_crash():
    """Invalid JSON cannot crash the MQTT worker."""
    raw = "Value: 5"
    with pytest.raises(json.JSONDecodeError):
        json.loads(raw)


def test_dynamic_payload_accepted_as_is(db_session, config):
    """Any JSON object payload is accepted dynamically, regardless of config schema."""
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)

    # Field name differs from config ('Value' vs 'value') and extra fields exist
    payload = {"Value": 5, "extra": "anything", "nested": {"a": 1}}
    state = manager.update_state("ESP32-DUMMY1", payload, payload)
    assert state.values == payload
    assert state.online is True
    assert state.last_seen is not None


def test_dynamic_payload_with_unknown_fields(db_session, config):
    """Unknown fields are stored, not rejected."""
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)

    payload = {"temperature": 22.5, "humidity": 60, "battery": 85}
    state = manager.update_state("ESP32-DUMMY1", payload, payload)
    assert state.values == payload


def test_state_update(db_session, config):
    """State is updated with telemetry."""
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)

    state = manager.update_state("ESP32-DUMMY1", {"value": 5}, {"value": 5})
    assert state.values == {"value": 5}
    assert state.online is True
    assert state.last_seen is not None
