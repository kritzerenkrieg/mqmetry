"""Home Assistant discovery publishing service.

Centralises publishing of MQTT Discovery config topics when a device
configuration is saved.  Prefers the running HA adapter when it is
connected; otherwise opens a short-lived broker connection so retained
config updates still reach Home Assistant immediately.
"""
from __future__ import annotations

import json
import logging

import paho.mqtt.client as mqtt

from app.config.architecture import ArchitectureConfig
from app.config.settings import Settings

logger = logging.getLogger(__name__)


class HomeAssistantDiscoveryService:
    """Publishes HA discovery/config topics for a device."""

    def __init__(self, settings: Settings):
        self.settings = settings

    def publish(self, architecture: ArchitectureConfig, client_id: str) -> None:
        """Publish discovery for ``client_id`` from the given architecture."""
        adapter = self._import_adapter(architecture)
        if adapter is not None and adapter.client is not None and getattr(adapter, "_connected", False):
            adapter.publish_discovery(client_id)
        else:
            self._publish_with_temp_connection(architecture, client_id)

    def _import_adapter(self, architecture: ArchitectureConfig):
        """Return the currently running HA adapter if one is registered."""
        try:
            from app.integrations.homeassistant.adapter import HomeAssistantAdapter

            from app.main import app_state

            candidate = app_state.get("ha_adapter")
            if isinstance(candidate, HomeAssistantAdapter) and candidate.architecture is architecture:
                return candidate
        except Exception:
            logger.debug("Running HA adapter unavailable; using temp connection")
        return None

    def _publish_with_temp_connection(self, architecture: ArchitectureConfig, client_id: str) -> None:
        """Publish discovery payloads via a short-lived MQTT connection."""
        from app.integrations.homeassistant.adapter import HomeAssistantAdapter

        adapter = HomeAssistantAdapter(self.settings, architecture)
        device_conf = architecture.devices.get(client_id)
        if device_conf is None:
            return
        ha_cfg = device_conf.integrations.home_assistant
        if ha_cfg is None or not ha_cfg.enabled:
            return

        payloads = []
        for field_name, field_config in device_conf.telemetry.items():
            platform = field_config.ha_platform or field_config.entity_type.value
            topic = adapter._discovery_topic(platform, client_id, field_name)
            payload = adapter._build_discovery_payload(client_id, field_name, field_config, ha_cfg)
            payloads.append((topic, json.dumps(payload)))

        if not payloads:
            return

        client = mqtt.Client(client_id="iot-management-ha-publisher")
        if self.settings.mqtt_username:
            client.username_pw_set(self.settings.mqtt_username, self.settings.mqtt_password)
        try:
            client.connect(
                self.settings.mqtt_host,
                self.settings.mqtt_port,
                self.settings.mqtt_keepalive,
            )
        except Exception:
            logger.exception("Failed to connect to MQTT for HA discovery publish")
            return
        client.loop_start()
        try:
            for topic, payload in payloads:
                client.publish(topic, payload, retain=True)
                logger.info("Published HA discovery for %s on %s", client_id, topic)
        finally:
            client.loop_stop()
            client.disconnect()