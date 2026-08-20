"""Architecture configuration models and loader.

Central architecture/configuration defines device definitions, telemetry
schemas, field types, status rules, and HA integration mappings.
Runtime telemetry never silently rewrites this configuration.
"""
from __future__ import annotations

from enum import Enum
from typing import Any, Dict, Optional

import yaml
from pydantic import BaseModel, Field, field_validator


class FieldType(str, Enum):
    INTEGER = "integer"
    FLOAT = "float"
    STRING = "string"
    BOOLEAN = "boolean"


class EntityType(str, Enum):
    SENSOR = "sensor"
    BINARY_SENSOR = "binary_sensor"
    SWITCH = "switch"
    NUMBER = "number"
    TEXT = "text"
    BUTTON = "button"
    SELECT = "select"


class StatusMethod(str, Enum):
    MQTT_ACTIVITY = "mqtt_activity"
    MQTT_LWT = "mqtt_lwt"
    HEARTBEAT = "heartbeat"
    CUSTOM = "custom"
    DISABLED = "disabled"


class FieldConfig(BaseModel):
    """Configuration for a single telemetry field."""

    type: FieldType
    entity_type: EntityType = EntityType.SENSOR
    name: str
    unit: Optional[str] = None
    required: bool = False
    min: Optional[float] = None
    max: Optional[float] = None
    # HA-specific entity mapping
    ha_platform: Optional[str] = None
    ha_name: Optional[str] = None
    ha_value_template: Optional[str] = None
    ha_device_class: Optional[str] = None
    ha_state_class: Optional[str] = None
    ha_unit: Optional[str] = None
    ha_icon: Optional[str] = None


class StatusConfig(BaseModel):
    """Device status/availability rules."""

    enabled: bool = True
    method: StatusMethod = StatusMethod.MQTT_ACTIVITY
    timeout: int = Field(default=60, ge=1)
    topic: Optional[str] = None  # for mqtt_lwt / custom
    payload_online: Optional[str] = None
    payload_offline: Optional[str] = None


class HomeAssistantDeviceConfig(BaseModel):
    """HA device metadata."""

    name: Optional[str] = None
    manufacturer: Optional[str] = None
    model: Optional[str] = None
    sw_version: Optional[str] = None
    identifiers: Optional[list[str]] = None


class HomeAssistantIntegrationConfig(BaseModel):
    """HA integration configuration for a device."""

    enabled: bool = True
    device: HomeAssistantDeviceConfig = HomeAssistantDeviceConfig()
    entities: Dict[str, Dict[str, Any]] = Field(default_factory=dict)


class IntegrationsConfig(BaseModel):
    """All integration configurations for a device."""

    home_assistant: Optional[HomeAssistantIntegrationConfig] = None


class DeviceConfig(BaseModel):
    """Full architecture configuration for a single device."""

    name: str
    description: Optional[str] = None
    metadata: Dict[str, Any] = Field(default_factory=dict)
    telemetry: Dict[str, FieldConfig] = Field(default_factory=dict)
    status: StatusConfig = StatusConfig()
    integrations: IntegrationsConfig = IntegrationsConfig()

    @field_validator("telemetry")
    @classmethod
    def validate_telemetry(cls, v: Dict[str, FieldConfig]) -> Dict[str, FieldConfig]:
        if not v:
            raise ValueError("Device must define at least one telemetry field")
        return v


class ArchitectureConfig(BaseModel):
    """Top-level architecture configuration."""

    devices: Dict[str, DeviceConfig] = Field(default_factory=dict)


def load_architecture_config(path: str) -> ArchitectureConfig:
    """Load architecture configuration from a YAML file."""
    with open(path, "r") as f:
        raw = yaml.safe_load(f) or {}
    return ArchitectureConfig.model_validate(raw)