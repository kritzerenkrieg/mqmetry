"""Home Assistant integration adapter.

HA is an output adapter. It reads architecture configuration, generates MQTT
Discovery for each configured telemetry field, and forwards raw telemetry JSON
to Home Assistant. Telemetry is forwarded as-is: each field becomes a generic
``sensor`` entity reading ``value_json.<field_name>``.
"""
from __future__ import annotations

import asyncio
import json
import logging
from typing import Any, Dict, Optional

import paho.mqtt.client as mqtt

from app.config.architecture import (
    ArchitectureConfig,
    FieldConfig,
    HomeAssistantIntegrationConfig,
)
from app.config.settings import Settings
from app.events.bus import event_bus, publish_event_sync

logger = logging.getLogger(__name__)


class HomeAssistantAdapter:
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
        return self.client is not None and self._connected

    def _state_topic(self, client_id: str, field_name: str, platform: str = "sensor") -> str:
        return (
            f"{self.settings.ha_discovery_prefix}/{platform}/"
            f"{client_id}/{field_name}/state"
        )

    def _discovery_topic(self, client_id: str, field_name: str, platform: str = "sensor") -> str:
        return f"{self.settings.ha_discovery_prefix}/{platform}/{client_id}/{field_name}/config"

    def _availability_topic(self, client_id: str, field_name: str, platform: str = "sensor") -> str:
        return (
            f"{self.settings.ha_discovery_prefix}/{platform}/"
            f"{client_id}/{field_name}/availability"
        )

    def _unique_id(self, client_id: str, field_name: str) -> str:
        return f"{client_id}_{field_name}".lower().replace("-", "_")

    @staticmethod
    def _entity_config(ha_config: HomeAssistantIntegrationConfig, field_name: str) -> Dict[str, Any]:
        return ha_config.entities.get(field_name) or {}

    def _build_discovery_payload(
        self,
        client_id: str,
        field_name: str,
        ha_config: HomeAssistantIntegrationConfig,
        field_config: Optional[FieldConfig] = None,
    ) -> Dict[str, Any]:
        device = ha_config.device
        entity = self._entity_config(ha_config, field_name)

        platform = entity.get("platform") or "sensor"
        name = entity.get("name") or field_config.name if field_config is not None else field_name
        value_template = entity.get("value_template") or f"{{{{ value_json.{field_name} }}}}"

        payload: Dict[str, Any] = {
            "name": name,
            "unique_id": self._unique_id(client_id, field_name),
            "state_topic": self._state_topic(client_id, field_name, platform),
            "value_template": value_template,
            "device": {
                "identifiers": [client_id],
                "name": device.name or client_id,
                "manufacturer": device.manufacturer,
                "model": device.model or client_id,
            },
        }

        if field_config and field_config.unit:
            payload["unit_of_measurement"] = field_config.unit

        for key, ha_key in (
            ("device_class", "device_class"),
            ("state_class", "state_class"),
            ("unit_of_measurement", "unit_of_measurement"),
            ("icon", "icon"),
        ):
            if entity.get(key):
                payload[ha_key] = entity[key]

        status_config = self.architecture.devices[client_id].status
        if status_config.enabled:
            payload["availability_topic"] = self._availability_topic(client_id, field_name, platform)
            payload["payload_available"] = "online"
            payload["payload_not_available"] = "offline"

        return payload

    def _platform(self, ha_config: HomeAssistantIntegrationConfig, field_name: str) -> str:
        return (self._entity_config(ha_config, field_name).get("platform")) or "sensor"

    def _publish_discovery_payloads(self, client_id: str) -> None:
        ha_config = self._ha_config_for_device(client_id)
        if ha_config is None:
            return

        device_config = self.architecture.devices[client_id]
        for field_name, field_cfg in device_config.telemetry.items():
            platform = self._platform(ha_config, field_name)
            topic = self._discovery_topic(client_id, field_name, platform)
            payload = self._build_discovery_payload(client_id, field_name, ha_config, field_cfg)
            self.client.publish(topic, json.dumps(payload), retain=True)
            logger.info("Published HA discovery for %s/%s", client_id, field_name)

    def publish_discovery(self, client_id: str) -> None:
        if self.client is None or not self._connected:
            return
        self._publish_discovery_payloads(client_id)

    def publish_state(self, client_id: str, values: Dict[str, Any]) -> None:
        if not self._state_forwarding_enabled():
            return
        if not values:
            return

        ha_config = self._ha_config_for_device(client_id)
        if ha_config is None:
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None:
            return

        normalized = dict(values)
        telemetry_keys = {field_name.lower(): field_name for field_name in device_config.telemetry}
        for key, value in list(normalized.items()):
            if not isinstance(key, str):
                continue
            target = telemetry_keys.get(key.lower())
            if target is not None and target != key:
                normalized[target] = value
                normalized.pop(key, None)

        if not normalized:
            return

        payload = json.dumps(normalized)
        for field_name in device_config.telemetry:
            platform = self._platform(ha_config, field_name)
            self.client.publish(self._state_topic(client_id, field_name, platform), payload, retain=True)
            logger.debug("Published HA state for %s on %s", client_id, field_name)

    def publish_availability(self, client_id: str, online: bool) -> None:
        if not self._state_forwarding_enabled():
            return

        device_config = self.architecture.devices.get(client_id)
        if device_config is None or not device_config.status.enabled:
            return

        ha_config = self._ha_config_for_device(client_id)
        for field_name in device_config.telemetry:
            platform = self._platform(ha_config, field_name)
            topic = self._availability_topic(client_id, field_name, platform)
            self.client.publish(topic, "online" if online else "offline", retain=True)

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
        # state.updated was removed as redundant noise. HA still needs a live
        # state stream, so it should subscribe to the canonical state change and
        # telemetry receipt events.
        event_bus.subscribe("state.changed", self._on_state_updated)
        event_bus.subscribe("telemetry.received", self._on_state_updated)
        event_bus.subscribe("device.online", self._on_device_online)
        event_bus.subscribe("device.offline", self._on_device_offline)

    def start(self) -> None:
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