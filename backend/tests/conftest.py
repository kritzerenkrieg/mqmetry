"""Test fixtures."""
import os
import sys
from pathlib import Path

import pytest

# Ensure backend is importable
sys.path.insert(0, str(Path(__file__).parent.parent))

os.environ.setdefault("DATABASE_URL", "sqlite:///:memory:")
os.environ.setdefault("MQTT_HOST", "localhost")
os.environ.setdefault("MQTT_PORT", "1883")
os.environ.setdefault("DEVICE_TOPIC_PREFIX", "iotdevice")
os.environ.setdefault("HA_DISCOVERY_ENABLED", "false")
os.environ.setdefault("ARCHITECTURE_CONFIG_PATH", "architecture.yaml")


@pytest.fixture
def architecture_config():
    from app.config.architecture import ArchitectureConfig, DeviceConfig, FieldConfig, FieldType, StatusConfig, StatusMethod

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


@pytest.fixture
def db_session():
    from sqlalchemy import create_engine
    from sqlalchemy.orm import sessionmaker
    from app.database.session import Base

    engine = create_engine("sqlite:///:memory:", connect_args={"check_same_thread": False})
    Base.metadata.create_all(engine)
    TestingSession = sessionmaker(bind=engine)
    session = TestingSession()
    yield session
    session.close()