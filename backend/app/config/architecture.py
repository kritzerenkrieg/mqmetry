"""Device configuration models.

Describes device telemetry, status rules, and integration mappings. Runtime
state is sourced from the Postgres-backed device configuration.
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
    type: FieldType = FieldType.STRING
    name: str = ""
    unit: Optional[str] = None

    @field_validator("type", mode="before")
    @classmethod
    def normalize_type(cls, value: Any) -> FieldType:
        if value is None:
            return FieldType.STRING
        if isinstance(value, str):
            try:
                return FieldType(value.lower())
            except ValueError:
                return FieldType.STRING
        return value

    @field_validator("name", mode="before")
    @classmethod
    def normalize_name(cls, value: Any) -> str:
        if value is None:
            return ""
        return str(value)


class StatusConfig(BaseModel):
    enabled: bool = True
    method: StatusMethod = StatusMethod.MQTT_ACTIVITY
    timeout: int = Field(default=60, ge=1)


class HomeAssistantDeviceConfig(BaseModel):
    name: Optional[str] = None
    manufacturer: Optional[str] = "Inovasi"
    model: Optional[str] = "default"


class HomeAssistantIntegrationConfig(BaseModel):
    enabled: bool = True
    device: HomeAssistantDeviceConfig = HomeAssistantDeviceConfig(
        name=None,
        manufacturer="Inovasi",
        model=None,
    )
    entities: Dict[str, Dict[str, Any]] = Field(default_factory=dict)


class IntegrationsConfig(BaseModel):
    home_assistant: Optional[HomeAssistantIntegrationConfig] = None


class DeviceConfig(BaseModel):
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
        normalized: Dict[str, FieldConfig] = {}
        for key, field in v.items():
            if isinstance(field, dict):
                field = dict(field)
                if not str(field.get("name") or "").strip():
                    field["name"] = key
                if field.get("type") is None:
                    field["type"] = FieldType.STRING
            parsed = FieldConfig.model_validate(field)
            if not parsed.name.strip():
                parsed.name = key
            normalized[key] = parsed
        return normalized


class ArchitectureConfig(BaseModel):
    devices: Dict[str, DeviceConfig] = Field(default_factory=dict)


def load_architecture_config(path: str) -> ArchitectureConfig:
    with open(path, "r") as f:
        raw = yaml.safe_load(f) or {}
    return ArchitectureConfig.model_validate(raw)