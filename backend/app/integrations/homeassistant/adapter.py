"""Home Assistant integration adapter.

HA is an output adapter, never the internal device model or registry.
The adapter reads architecture configuration and generates MQTT Discovery.

Telemetry is forwarded as-is: every configured telemetry field becomes a
generic ``sensor`` entity whose value is extracted from the device's JSON
payload via ``value_json.<field_name>``. The platform does not reinterpret
field types or semantics for HA — what the device publishes is what HA sees.
"""
from __future__ import annotations

import asyncio
import json
import logging
from typing import Any, Dict, Optional

import paho.mqtt.client as mqtt

from app.config.architecture import (
    ArchitectureConfig,
    HomeAssistantIntegrationConfig,
)
from app.config.settings import Settings
from app.events.bus import event_bus, publish_event_sync

logger = logging.getLogger(__name__)


class HomeAssistantAdapter:
    """Generates HA Discovery and publishes state to HA MQTT topics."""

    def __init__(self, settings: Settings, architecture: ArchitectureConfig):
        self.settings = settings
        self.architecture = architecture
        self.client: Optional[mqtt.Client] = None
        self._connected = False
        self._loop: Optional[asyncio.AbstractEventLoop] = None

    # -- helpers -----------------------------------------------------------

    def _ha_config_for_device(self, client_id: str) -> Optional[HomeAssistantIntegrationConfig]:
        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return None
        ha = device_config.integrations.home_assistant
        if ha is None or not ha.enabled:
            return None
        return ha

    def _state_forwarding_enabled(self) -> bool:
        return self.client is not None and self._connected

    def _state_topic(self, client_id: str, field_name: str) -> str:
        """HA state topic per entity, aligned with the discovery namespace."""
        return (
            f"{self.settings.ha_discovery_prefix}/sensor/"
            f"{client_id}/{field_name}/state"
        )

    def _discovery_topic(self, client_id: str, field_name: str) -> str:
        return f"{self.settings.ha_discovery_prefix}/sensor/{client_id}/{field_name}/config"

    def _availability_topic(self, client_id: str, field_name: str) -> str:
        return (
            f"{self.settings.ha_discovery_prefix}/sensor/"
            f"{client_id}/{field_name}/availability"
        )

    def _unique_id(self, client_id: str, field_name: str) -> str:
        return f"{client_id}_{field_name}".lower().replace("-", "_")

    # -- discovery ---------------------------------------------------------

    def _build_discovery_payload(
        self,
        client_id: str,
        field_name: str,
        ha_config: HomeAssistantIntegrationConfig,
    ) -> Dict[str, Any]:
        """Build a generic HA Discovery config payload for a telemetry field.

        Telemetry is forwarded as-is. The entity is always a ``sensor`` and
        its value is read from ``value_json.<field_name>`` — no per-field
        type, platform, or class reinterpretation.
        """
        device = ha_config.device

        payload: Dict[str, Any] = {
            "name": f"{client_id} {field_name}",
            "unique_id": self._unique_id(client_id, field_name),
            "state_topic": self._state_topic(client_id, field_name),
            "value_template": f"{{{{ value_json.{field_name} }}}}",
            "device": {
                "identifiers": [client_id],
                "name": device.name or client_id,
                "manufacturer": device.manufacturer,
                "model": device.model,
            },
        }

        status_config = self.architecture.devices[client_id].status
        if status_config.enabled:
            payload["availability_topic"] = self._availability_topic(client_id, field_name)
            payload["payload_available"] = "online"
            payload["payload_not_available"] = "offline"

        return payload

    def _publish_discovery_payloads(self, client_id: str) -> None:
        ha_config = self._ha_config_for_device(client_id)
        if ha_config is None:
            return

        device_config = self.architecture.devices[client_id]
        for field_name in device_config.telemetry:
            topic = self._discovery_topic(client_id, field_name)
            payload = self._build_discovery_payload(client_id, field_name, ha_config)
            self.client.publish(topic, json.dumps(payload), retain=True)
            logger.info("Published HA discovery for %s/%s", client_id, field_name)

    def publish_discovery(self, client_id: str) -> None:
        """Publish HA Discovery config for a device.

        Discovery always runs for devices with the HA integration enabled;
        there is no global discovery toggle.
        """
        if self.client is None or not self._connected:
            return
        self._publish_discovery_payloads(client_id)

    # -- state / availability ------------------------------------------------

    def publish_state(self, client_id: str, values: Dict[str, Any]) -> None:
        """Forward the raw telemetry JSON to every configured entity topic.

        The full JSON object is published to each entity's ``state_topic`` so
        the entity's ``value_template`` extracts its field. No transformation
        or type reinterpretation is performed.
        """
        if not self._state_forwarding_enabled():
            return
        if not values:
            return
        if self._ha_config_for_device(client_id) is None:
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return

        payload = json.dumps(values)
        for field_name in device_config.telemetry:
            self.client.publish(self._state_topic(client_id, field_name), payload, retain=True)
            logger.debug("Published HA state for %s on %s", client_id, field_name)

    def publish_availability(self, client_id: str, online: bool) -> None:
        """Publish device availability to HA."""
        if not self._state_forwarding_enabled():
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None or not device_config.status.enabled:
            return

        for field_name in device_config.telemetry:
            topic = self._availability_topic(client_id, field_name)
            self.client.publish(topic, "online" if online else "offline", retain=True)

    # -- event handlers ------------------------------------------------------

    async def _on_state_updated(self, event_type: str, payload: Dict[str, Any]) -> None:
        client_id = payload.get("client_id")
        if not client_id:
            return
        values = payload.get("values") or payload.get("raw") or payload.get("payload")
        if not values:
            return
        self.publish_state(client_id, values)

    async def _on_device_online(self, event_type: str, payload: Dict[str, Any]) -> None:
        client_id = payload.get("client_id")
        if not client_id:
            return
        self.publish_availability(client_id, True)

    async def _on_device_offline(self, event_type: str, payload: Dict[str, Any]) -> None:
        client_id = payload.get("client_id")
        if not client_id:
            return
        self.publish_availability(client_id, False)

    # -- paho lifecycle --------------------------------------------------------

    def on_connect(self, client, userdata, flags, rc):
        if rc == 0:
            self._connected = True
            logger.info("HA adapter MQTT connected")
            publish_event_sync("integration.connected", {"name": "home_assistant"})
            for client_id in self.architecture.devices:
                self.publish_discovery(client_id)
                device_config = self.architecture.devices[client_id]
                if device_config.status.enabled:
                    self.publish_availability(client_id, True)
        else:
            self._connected = False
            logger.error("HA adapter MQTT connection failed rc=%s", rc)
            publish_event_sync("integration.disconnected", {"name": "homeassistant", "rc": rc})

    def on_disconnect(self, client, userdata, rc):
        self._connected = False
        logger.warning("HA adapter MQTT disconnected rc=%s", rc)
        publish_event_sync("integration.disconnected", {"name": "homeassistant", "rc": rc})

    def _subscribe_events(self) -> None:
        event_bus.subscribe("state.updated", self._on_state_updated)
        event_bus.subscribe("device.online", self._on_device_online)
        event_bus.subscribe("device.offline", self._on_device_offline)

    def start(self) -> None:
        """Start the HA adapter (blocking)."""
        self._loop = asyncio.new_event_loop()
        asyncio.set_event_loop(self._loop)

        self._subscribe_events()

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