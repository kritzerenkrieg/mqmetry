"""Runtime configuration services."""
from __future__ import annotations

import logging
from typing import Optional

from app.config.architecture import ArchitectureConfig, DeviceConfig
from app.config.settings import Settings
from app.integrations.homeassistant.discovery import HomeAssistantDiscoveryService

logger = logging.getLogger(__name__)


def get_app_state():
    from app.main import app_state

    return app_state


def _unwrap_payload(payload: object, client_id: Optional[str] = None) -> Optional[dict]:
    if not isinstance(payload, dict):
        return None
    candidate = payload
    if "devices" in payload and isinstance(payload["devices"], dict):
        devices = payload["devices"]
        if client_id and client_id in devices:
            candidate = devices[client_id]
        elif devices:
            candidate = next(iter(devices.values()))
    if not isinstance(candidate, dict):
        return None
    if "telemetry" not in candidate and "name" not in candidate:
        return None
    return candidate


def normalize_device_config(payload: object, client_id: Optional[str] = None) -> Optional[DeviceConfig]:
    candidate = _unwrap_payload(payload, client_id)
    if candidate is None:
        return None
    try:
        return DeviceConfig.model_validate(candidate)
    except Exception:
        logger.warning("Invalid device config for %s", client_id)
        return None


class RuntimeConfigService:
    def __init__(self, settings: Settings):
        self.settings = settings
        self.discovery = HomeAssistantDiscoveryService(settings)

    def apply_device_config(self, client_id: str, config: dict) -> DeviceConfig:
        app_state = get_app_state()
        normalized = normalize_device_config(config, client_id)
        if normalized is None:
            raise ValueError(f"Invalid configuration for device {client_id}")

        updated = dict(app_state["architecture"].devices)
        updated[client_id] = normalized
        refreshed = ArchitectureConfig(devices=updated)
        app_state["architecture"] = refreshed

        self._propagate_architecture(refreshed)
        self._publish_discovery(refreshed, client_id)
        self._publish_availability(client_id)

        return normalized

    def _propagate_architecture(self, architecture: ArchitectureConfig) -> None:
        for runtime in (
            get_app_state().get("mqtt_worker"),
            get_app_state().get("ha_adapter"),
            get_app_state().get("registry"),
            get_app_state().get("status_engine"),
        ):
            if runtime is None:
                continue
            if hasattr(runtime, "architecture"):
                runtime.architecture = architecture
            registry = getattr(runtime, "registry", None)
            if registry is not None and hasattr(registry, "architecture"):
                registry.architecture = architecture

    def _publish_discovery(self, architecture: ArchitectureConfig, client_id: str) -> None:
        try:
            self.discovery.publish(architecture, client_id)
        except Exception:
            logger.exception("Failed to publish HA discovery for %s", client_id)

    def _publish_availability(self, client_id: str) -> None:
        ha_adapter = get_app_state().get("ha_adapter")
        if ha_adapter is None:
            return
        config = get_app_state()["architecture"].devices.get(client_id)
        if config is None or not config.status.enabled:
            return
        try:
            ha_adapter.publish_availability(client_id, True)
        except Exception:
            logger.exception("Failed to publish HA availability for %s", client_id)