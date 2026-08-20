"""Test environment-based configuration."""
import os

import pytest

from app.config.settings import Settings


def test_mqtt_settings_from_env(monkeypatch):
    """MQTT settings change without source modification."""
    monkeypatch.setenv("MQTT_HOST", "broker.example.com")
    monkeypatch.setenv("MQTT_PORT", "8883")
    monkeypatch.setenv("MQTT_USERNAME", "user")
    monkeypatch.setenv("MQTT_PASSWORD", "pass")

    settings = Settings()
    assert settings.mqtt_host == "broker.example.com"
    assert settings.mqtt_port == 8883
    assert settings.mqtt_username == "user"
    assert settings.mqtt_password == "pass"


def test_database_url_from_env(monkeypatch):
    """DATABASE_URL changes without source modification."""
    monkeypatch.setenv("DATABASE_URL", "postgresql://other:pass@db:5432/otherdb")
    settings = Settings()
    assert settings.database_url == "postgresql://other:pass@db:5432/otherdb"


def test_ha_settings_from_env(monkeypatch):
    """HA settings change without source modification."""
    monkeypatch.setenv("HA_DISCOVERY_ENABLED", "false")
    monkeypatch.setenv("HA_DISCOVERY_PREFIX", "custom_prefix")
    settings = Settings()
    assert settings.ha_discovery_enabled is False
    assert settings.ha_discovery_prefix == "custom_prefix"


def test_device_topic_prefix_from_env(monkeypatch):
    """DEVICE_TOPIC_PREFIX is configurable."""
    monkeypatch.setenv("DEVICE_TOPIC_PREFIX", "devices")
    settings = Settings()
    assert settings.device_topic_prefix == "devices"


def test_defaults():
    """Defaults are used when env vars are absent."""
    settings = Settings()
    assert settings.device_topic_prefix == "iotdevice"
    assert settings.mqtt_host == "localhost"
    assert settings.mqtt_port == 1883