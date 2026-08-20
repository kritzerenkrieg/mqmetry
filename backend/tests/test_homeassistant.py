"""Test Home Assistant integration adapter."""
import json

import pytest

from app.config.architecture import (
    ArchitectureConfig,
    DeviceConfig,
    FieldConfig,
    FieldType,
    HomeAssistantIntegrationConfig,
    HomeAssistantDeviceConfig,
    IntegrationsConfig,
    StatusConfig,
    StatusMethod,
)
from app.config.settings import Settings
from app.integrations.homeassistant.adapter import HomeAssistantAdapter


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
                integrations=IntegrationsConfig(
                    home_assistant=HomeAssistantIntegrationConfig(
                        enabled=True,
                        device=HomeAssistantDeviceConfig(
                            name="ESP32 Dummy 1",
                            manufacturer="Inovasi",
                            model="ESP32 MQTT Device",
                        ),
                        entities={
                            "value": {
                                "platform": "sensor",
                                "name": "Value",
                            }
                        },
                    )
                ),
            )
        }
    )


def test_ha_discovery_generated_from_config(config):
    """HA Discovery is generated from architecture config."""
    settings = Settings(
        MQTT_HOST="localhost",
        MQTT_PORT=1883,
        HA_DISCOVERY_ENABLED=True,
        HA_DISCOVERY_PREFIX="homeassistant",
        DEVICE_TOPIC_PREFIX="iotdevice",
    )
    adapter = HomeAssistantAdapter(settings, config)

    ha_config = adapter._ha_config_for_device("ESP32-DUMMY1")
    assert ha_config is not None
    assert ha_config.enabled is True

    field_config = config.devices["ESP32-DUMMY1"].telemetry["value"]
    payload = adapter._build_discovery_payload(
        "ESP32-DUMMY1", "value", field_config, ha_config
    )

    assert payload["name"] == "Value"
    assert payload["unique_id"] == "iot_ESP32-DUMMY1_value"
    assert payload["state_topic"] == "iotdevice/ESP32-DUMMY1"
    assert payload["value_template"] == "{{ value_json.value }}"
    assert payload["device"]["identifiers"] == ["iot_ESP32-DUMMY1"]
    assert payload["device"]["name"] == "ESP32 Dummy 1"
    assert payload["device"]["manufacturer"] == "Inovasi"
    assert payload["device"]["model"] == "ESP32 MQTT Device"
    assert payload["availability_topic"] == "iotdevice/ESP32-DUMMY1/availability"


def test_ha_discovery_topic(config):
    """Discovery topic is derived from config."""
    settings = Settings(
        MQTT_HOST="localhost",
        MQTT_PORT=1883,
        HA_DISCOVERY_ENABLED=True,
        HA_DISCOVERY_PREFIX="homeassistant",
        DEVICE_TOPIC_PREFIX="iotdevice",
    )
    adapter = HomeAssistantAdapter(settings, config)

    topic = adapter._discovery_topic("sensor", "ESP32-DUMMY1", "value")
    assert topic == "homeassistant/sensor/ESP32-DUMMY1/value/config"


def test_ha_disabled(config):
    """HA Discovery can be disabled via environment."""
    settings = Settings(
        MQTT_HOST="localhost",
        MQTT_PORT=1883,
        HA_DISCOVERY_ENABLED=False,
        HA_DISCOVERY_PREFIX="homeassistant",
        DEVICE_TOPIC_PREFIX="iotdevice",
    )
    adapter = HomeAssistantAdapter(settings, config)
    assert adapter._ha_enabled() is False