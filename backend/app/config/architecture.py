"""Device configuration models.

These are the configuration objects used to describe device telemetry,
status rules, and integration mappings. Runtime state is sourced from the
Postgres-backed device configuration, not a YAML file.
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


class StatusMethod(str, Enum):
    MQTT_ACTIVITY = "mqtt_activity"
    MQTT_LWT = "mqtt_lwt"
    HEARTBEAT = "heartbeat"
    CUSTOM = "custom"
    DISABLED = "disabled"


class FieldConfig(BaseModel):
    """Configuration for a single telemetry field.

    Describes the telemetry data the device publishes. This is purely a
    telemetry-modeling concern and carries no integration-specific mapping:
    integrations (e.g. Home Assistant) forward the field's JSON value as-is.
    """

    type: FieldType
    name: str
    unit: Optional[str] = None
    required: bool = False
    min: Optional[float] = None
    max: Optional[float] = None


class StatusConfig(BaseModel):
    """Device status/availability rules."""

    enabled: bool = True
    method: StatusMethod = StatusMethod.MQTT_ACTIVITY
    timeout: int = Field(default=60, ge=1)
    topic: Optional[str] = None  # for mqtt_lwt / custom
    payload_online: Optional[str] = None
    payload_offline: Optional[str] = None


class HomeAssistantDeviceConfig(BaseModel):
    """HA device metadata (identity shown in Home Assistant)."""

    name: Optional[str] = None
    manufacturer: Optional[str] = None
    model: Optional[str] = None


class HomeAssistantIntegrationConfig(BaseModel):
    """HA integration configuration for a device.

    Kept intentionally minimal: the adapter forwards every telemetry field
    as a generic sensor entity. There is no per-field entity mapping, type,
    or class here — that belongs to telemetry and would only cause confusion.
    """

    enabled: bool = True
    device: HomeAssistantDeviceConfig = HomeAssistantDeviceConfig()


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