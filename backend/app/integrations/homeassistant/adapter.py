"""Home Assistant integration adapter.

HA is an output adapter, never the internal device model or registry.
The adapter reads architecture configuration and generates MQTT Discovery.
Devices never publish homeassistant/... topics.

The adapter also forwards validated telemetry state to HA by publishing
JSON payloads to the per-device state topic.  HA entities use the
``value_template`` (defaulting to ``{{ value_json.<field_name> }}``) to
extract individual field values from that JSON.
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

    def _ha_config_for_device(self, client_id: str) -> Optional[HomeAssistantIntegrationConfig]:
        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return None
        ha = device_config.integrations.home_assistant
        if ha is None or not ha.enabled:
            return None
        return ha

    def _state_forwarding_enabled(self) -> bool:
        """JSON state forwarding is independent from discovery.

        Discovery is optional; HA receives state on the device state topic even
        when no discovery payload is published for the device.
        """
        return self.client is not None and self._connected

    def _state_topic(self, client_id: str, field_name: str, platform: Optional[str] = None) -> str:
        """Use an HA-standard entity topic, aligned with MQTT Discovery.

        The entity state is published under the same Home Assistant discovery
        namespace as the config topic so HA can resolve it without relying on a
        custom device-only topic.
        """
        entity_platform = platform or "sensor"
        return (
            f"{self.settings.ha_discovery_prefix}/{entity_platform}/"
            f"{client_id}/{field_name}/state"
        )

    

    def _unique_id(self, client_id: str, field_name: str) -> str:
        return f"{client_id}_{field_name}".lower().replace("-", "_")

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
            "name": field_config.ha_name,
            "unique_id": self._unique_id(client_id, field_name),
            "state_topic": self._state_topic(client_id, field_name, platform),
            "device": {
                "identifiers": device.identifiers or [client_id],
                "name": device.name or client_id,
                "manufacturer": device.manufacturer,
                "model": device.model,
            },
        }

        if device.sw_version:
            payload["device"]["sw_version"] = device.sw_version

        if field_config.ha_device_class:
            payload["device_class"] = field_config.ha_device_class
        if field_config.ha_state_class:
            payload["state_class"] = field_config.ha_state_class
        elif field_config.type.value in ("integer", "float"):
            payload["state_class"] = "measurement"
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

        # Availability (use per-entity availability topic so each entity can
        # show its own online/offline state under the HA discovery namespace)
        status_config = self.architecture.devices[client_id].status
        if status_config.enabled:
            payload["availability_topic"] = (
                f"{self.settings.ha_discovery_prefix}/{platform}/{client_id}/{field_name}/availability"
            )
            payload["payload_available"] = "online"
            payload["payload_not_available"] = "offline"

        return payload

    def _publish_discovery_payloads(self, client_id: str) -> None:
        """Publish HA Discovery config for all entities of a device."""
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

    def publish_discovery(self, client_id: str) -> None:
        """Publish HA Discovery config for a device.

        Discovery always runs for devices with the HA integration enabled;
        there is no global discovery toggle.
        """
        if self.client is None or not self._connected:
            return
        self._publish_discovery_payloads(client_id)

    def publish_state(self, client_id: str, values: Dict[str, Any]) -> None:
        """Publish the current telemetry payload as HA state.

        The full JSON object is published to the device's ``state_topic`` so
        that every configured HA entity can extract its value via the
        ``value_template`` defined in the discovery payload.
        """
        if not self._state_forwarding_enabled():
            return

        if not values:
            return

        # Check that the device has HA integration configured.
        if self._ha_config_for_device(client_id) is None:
            return

        normalized = dict(values)
        device_config = self.architecture.devices.get(client_id)
        if device_config is not None:
            for field_name in device_config.telemetry:
                for key, value in list(normalized.items()):
                    if key.lower() == field_name.lower() and key != field_name:
                        normalized[field_name] = value
                        normalized.pop(key, None)
                        break

        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return

        published_topics = []
        for field_name, field_config in device_config.telemetry.items():
            platform = field_config.ha_platform or field_config.entity_type.value
            topic = self._state_topic(client_id, field_name, platform)
            published_topics.append((topic, json.dumps(normalized)))

        try:
            for topic, payload in published_topics:
                self.client.publish(topic, payload, retain=True)
                logger.info("Published HA state for %s on %s: %s", client_id, topic, normalized)
        except Exception:
            logger.exception("Failed to publish HA state for %s", client_id)

    def publish_availability(self, client_id: str, online: bool) -> None:
        """Publish device availability to HA.

        Availability is a runtime signal and should not depend on discovery.
        """
        if not self._state_forwarding_enabled():
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None or not device_config.status.enabled:
            return

        # Publish availability per configured telemetry entity so HA entities
        # using per-entity availability_topic receive the update.
        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return

        for field_name, field_config in device_config.telemetry.items():
            platform = field_config.ha_platform or field_config.entity_type.value
            topic = f"{self.settings.ha_discovery_prefix}/{platform}/{client_id}/{field_name}/availability"
            self.client.publish(topic, "online" if online else "offline", retain=True)

    async def _on_state_updated(self, event_type: str, payload: Dict[str, Any]) -> None:
        """Event handler: forward telemetry state to HA."""
        client_id = payload.get("client_id")
        if not client_id:
            return
        values = payload.get("values") or payload.get("raw") or payload.get("payload")
        if not values:
            return
        self.publish_state(client_id, values)

    async def _on_device_online(self, event_type: str, payload: Dict[str, Any]) -> None:
        """Event handler: publish availability when a device comes online."""
        client_id = payload.get("client_id")
        if not client_id:
            return
        self.publish_availability(client_id, True)

    async def _on_device_offline(self, event_type: str, payload: Dict[str, Any]) -> None:
        """Event handler: publish availability when a device goes offline."""
        client_id = payload.get("client_id")
        if not client_id:
            return
        self.publish_availability(client_id, False)

    def on_connect(self, client, userdata, flags, rc):
        if rc == 0:
            self._connected = True
            logger.info("HA adapter MQTT connected")
            publish_event_sync("integration.connected", {"name": "home_assistant"})
            # Publish discovery for all configured devices
            for client_id in self.architecture.devices:
                self.publish_discovery(client_id)
                # Publish current availability
                device_config = self.architecture.devices[client_id]
                if device_config.status.enabled:
                    # Will be overwritten by real state events once telemetry flows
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
        """Subscribe the HA adapter to internal state/availability events."""
        event_bus.subscribe("state.updated", self._on_state_updated)
        event_bus.subscribe("device.online", self._on_device_online)
        event_bus.subscribe("device.offline", self._on_device_offline)

    def start(self) -> None:
        """Start the HA adapter (blocking).

        Discovery always runs for configured devices. State forwarding runs
        independently and publishes retained JSON state for external HA
        consumers.
        """
        self._loop = asyncio.new_event_loop()
        asyncio.set_event_loop(self._loop)

        # Subscribe to events *before* entering the MQTT loop so state
        # updates that arrive during or after connection are forwarded.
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
