"""Test device status engine."""
from datetime import datetime, timedelta, timezone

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
from app.status.engine import StatusEngine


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


def test_mqtt_activity_status_online(db_session, config):
    """Telemetry received -> last_seen updated -> ONLINE."""
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)
    engine = StatusEngine(db_session, registry)

    manager.update_state("ESP32-DUMMY1", {"value": 5}, {"value": 5})
    engine._evaluate_all()

    state = registry.get_state("ESP32-DUMMY1")
    assert state.online is True


def test_mqtt_activity_status_offline_after_timeout(db_session, config):
    """last_seen + timeout exceeded -> OFFLINE."""
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)
    engine = StatusEngine(db_session, registry)

    manager.update_state("ESP32-DUMMY1", {"value": 5}, {"value": 5})
    state = registry.get_state("ESP32-DUMMY1")
    # Simulate old last_seen
    state.last_seen = datetime.now(timezone.utc) - timedelta(seconds=60)
    db_session.commit()

    engine._evaluate_all()

    state = registry.get_state("ESP32-DUMMY1")
    assert state.online is False


def test_status_disabled(db_session):
    """Status disabled -> device stays as-is."""
    config = ArchitectureConfig(
        devices={
            "ESP32-DUMMY1": DeviceConfig(
                name="ESP32 Dummy 1",
                telemetry={
                    "value": FieldConfig(
                        type=FieldType.INTEGER,
                        name="Value",
                        required=True,
                    )
                },
                status=StatusConfig(
                    enabled=False,
                    method=StatusMethod.DISABLED,
                    timeout=30,
                ),
            )
        }
    )
    registry = DeviceRegistry(db_session, config)
    manager = StateManager(db_session, registry)
    engine = StatusEngine(db_session, registry)

    manager.update_state("ESP32-DUMMY1", {"value": 5}, {"value": 5})
    engine._evaluate_all()

    state = registry.get_state("ESP32-DUMMY1")
    assert state.online is True