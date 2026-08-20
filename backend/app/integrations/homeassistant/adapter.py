"""Home Assistant integration adapter.

HA is an output adapter, never the internal device model or registry.
The adapter reads architecture configuration and generates MQTT Discovery.
Devices never publish homeassistant/... topics.
"""
from __future__ import annotations

import asyncio
import json
import logging
from typing import Any, Dict, Optional

import paho.mqtt.client as mqtt

from app.config.architecture import (
    ArchitectureConfig,
    DeviceConfig,
    FieldConfig,
    HomeAssistantIntegrationConfig,
)
from app.config.settings import Settings
from app.events.bus import event_bus

logger = logging.getLogger(__name__)


class HomeAssistantAdapter:
    """Generates HA Discovery and publishes state to HA MQTT topics."""

    def __init__(self, settings: Settings, architecture: ArchitectureConfig):
        self.settings = settings
        self.architecture = architecture
        self.client: Optional[mqtt.Client] = None
        self._connected = False
        self._loop: Optional[asyncio.AbstractEventLoop] = None

    def _ha_enabled(self) -> bool:
        return self.settings.ha_discovery_enabled

    def _ha_config_for_device(self, client_id: str) -> Optional[HomeAssistantIntegrationConfig]:
        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return None
        ha = device_config.integrations.home_assistant
        if ha is None or not ha.enabled:
            return None
        return ha

    def _state_topic(self, client_id: str, field_name: str) -> str:
        return f"{self.settings.device_topic_prefix}/{client_id}"

    def _availability_topic(self, client_id: str) -> str:
        return f"{self.settings.device_topic_prefix}/{client_id}/availability"

    def _unique_id(self, client_id: str, field_name: str) -> str:
        return f"iot_{client_id}_{field_name}"

    def _discovery_topic(self, platform: str, client_id: str, field_name: str) -> str:
        return f"{self.settings.ha_discovery_prefix}/{platform}/{client_id}/{field_name}/config"

    def _build_discovery_payload(
        self,
        client_id: str,
        field_name: str,
        field_config: FieldConfig,
        ha_config: HomeAssistantIntegrationConfig,
    ) -> Dict[str, Any]:
        """Build the HA Discovery config payload for a field."""
        platform = field_config.ha_platform or field_config.entity_type.value
        device = ha_config.device

        payload: Dict[str, Any] = {
            "name": field_config.ha_name or field_config.name,
            "unique_id": self._unique_id(client_id, field_name),
            "state_topic": self._state_topic(client_id, field_name),
            "device": {
                "identifiers": device.identifiers or [f"iot_{client_id}"],
                "name": device.name or ha_config.device.name or client_id,
                "manufacturer": device.manufacturer,
                "model": device.model,
            },
        }

        if field_config.ha_device_class:
            payload["device_class"] = field_config.ha_device_class
        if field_config.ha_state_class:
            payload["state_class"] = field_config.ha_state_class
        if field_config.ha_unit or field_config.unit:
            payload["unit_of_measurement"] = field_config.ha_unit or field_config.unit
        if field_config.ha_icon:
            payload["icon"] = field_config.ha_icon
        # value_template extracts the field from the device's JSON telemetry.
        # Default to {{ value_json.<field_name> }} unless explicitly overridden.
        value_template = field_config.ha_value_template or (
            f"{{{{ value_json.{field_name} }}}}"
        )
        payload["value_template"] = value_template

        # Availability
        status_config = self.architecture.devices[client_id].status
        if status_config.enabled:
            payload["availability_topic"] = self._availability_topic(client_id)
            payload["payload_available"] = "online"
            payload["payload_not_available"] = "offline"

        return payload

    def publish_discovery(self, client_id: str) -> None:
        """Publish HA Discovery config for all configured entities of a device."""
        if not self._ha_enabled() or self.client is None or not self._connected:
            return

        ha_config = self._ha_config_for_device(client_id)
        if ha_config is None:
            return

        device_config = self.architecture.devices[client_id]

        for field_name, field_config in device_config.telemetry.items():
            platform = field_config.ha_platform or field_config.entity_type.value
            topic = self._discovery_topic(platform, client_id, field_name)
            payload = self._build_discovery_payload(
                client_id, field_name, field_config, ha_config
            )
            self.client.publish(topic, json.dumps(payload), retain=True)
            logger.info("Published HA discovery for %s/%s", client_id, field_name)

    def publish_availability(self, client_id: str, online: bool) -> None:
        """Publish device availability to HA."""
        if not self._ha_enabled() or self.client is None or not self._connected:
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None or not device_config.status.enabled:
            return

        topic = self._availability_topic(client_id)
        self.client.publish(topic, "online" if online else "offline", retain=True)

    def on_connect(self, client, userdata, flags, rc):
        if rc == 0:
            self._connected = True
            logger.info("HA adapter MQTT connected")
            self._publish_event("integration.connected", {"name": "home_assistant"})
            # Publish discovery for all configured devices
            for client_id in self.architecture.devices:
                self.publish_discovery(client_id)
        else:
            self._connected = False
            logger.error("HA adapter MQTT connection failed rc=%s", rc)
            self._publish_event("integration.disconnected", {"name": "homeassistant", "rc": rc})

    def on_disconnect(self, client, userdata, rc):
        self._connected = False
        logger.warning("HA adapter MQTT disconnected rc=%s", rc)
        self._publish_event("integration.disconnected", {"name": "homeassistant", "rc": rc})

    def _publish_event(self, event_type: str, payload: Dict[str, Any]):
        loop = self._loop or asyncio.get_event_loop()
        try:
            loop.create_task(event_bus.publish(event_type, payload))
        except RuntimeError:
            asyncio.run(event_bus.publish(event_type, payload))

    def start(self) -> None:
        """Start the HA adapter (blocking)."""
        if not self._ha_enabled():
            logger.info("HA Discovery disabled, adapter not started")
            return

        self._loop = asyncio.new_event_loop()
        asyncio.set_event_loop(self._loop)

        client = mqtt.Client(
            client_id="iot-management-ha",
            protocol=mqtt.MQTTv311,
        )
        if self.settings.mqtt_username:
            client.username_pw_set(
                self.settings.mqtt_username, self.settings.mqtt_password
            )
        client.on_connect = self.on_connect
        client.on_disconnect = self.on_disconnect
        client.reconnect_delay_set(1, 30)

        self.client = client
        client.connect(self.settings.mqtt_host, self.settings.mqtt_port, self.settings.mqtt_keepalive)
        client.loop_forever()

    def stop(self) -> None:
        if self.client:
            self.client.disconnect()