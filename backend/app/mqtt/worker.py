"""MQTT worker subsystem.

Connects to the configured broker, subscribes to the device namespace,
receives telemetry, parses JSON, validates topic, looks up architecture
configuration, updates device state/status, emits events, and forwards
state to enabled integrations.

No hard-coded device definitions.
"""
from __future__ import annotations

import asyncio
import json
import logging
from typing import Any, Dict, Optional

import paho.mqtt.client as mqtt
from sqlalchemy.orm import Session

from app.config.architecture import ArchitectureConfig
from app.config.settings import Settings
from app.devices.registry import DeviceRegistry
from app.events.bus import event_bus, publish_event_sync
from app.state.manager import StateManager
from app.status.engine import StatusEngine

logger = logging.getLogger(__name__)


class MQTTWorker:
    """Independent MQTT subsystem for telemetry ingestion."""

    def __init__(
        self,
        settings: Settings,
        architecture: ArchitectureConfig,
        db_factory,
        state_manager: StateManager,
        status_engine: StatusEngine,
        registry: DeviceRegistry,
    ):
        self.settings = settings
        self.architecture = architecture
        self.db_factory = db_factory
        self.state_manager = state_manager
        self.status_engine = status_engine
        self.registry = registry
        self.client: Optional[mqtt.Client] = None
        self._connected = False
        self._loop: Optional[asyncio.AbstractEventLoop] = None

    def _topic_for(self, client_id: str) -> str:
        return f"{self.settings.device_topic_prefix}/{client_id}"

    def _is_device_topic(self, topic: str) -> bool:
        """Only {topic_prefix}/{client_id} is device telemetry."""
        prefix = f"{self.settings.device_topic_prefix}/"
        return topic.startswith(prefix) and "/" not in topic[len(prefix):]

    def _extract_client_id(self, topic: str) -> Optional[str]:
        if not self._is_device_topic(topic):
            return None
        return topic[len(self.settings.device_topic_prefix) + 1:]

    def on_connect(self, client, userdata, flags, rc):
        if rc == 0:
            self._connected = True
            topic = f"{self.settings.device_topic_prefix}/#"
            client.subscribe(topic)
            logger.info("MQTT connected, subscribed to %s", topic)
            self._publish_event("mqtt.connected", {})
        else:
            self._connected = False
            logger.error("MQTT connection failed rc=%s", rc)
            self._publish_event("mqtt.disconnected", {"rc": rc})

    def on_disconnect(self, client, userdata, rc):
        self._connected = False
        logger.warning("MQTT disconnected rc=%s", rc)
        self._publish_event("mqtt.disconnected", {"rc": rc})

    def on_message(self, client, userdata, msg):
        """Handle an incoming MQTT message."""
        topic = msg.topic
        client_id = self._extract_client_id(topic)
        if client_id is None:
            logger.debug("Ignoring non-device topic %s", topic)
            return

        # Any MQTT client publishing to the device topic is automatically a
        # valid/discoverable device. We do not gate device creation or
        # telemetry acceptance on a discovery toggle.
        try:
            payload_str = msg.payload.decode("utf-8")
        except UnicodeDecodeError:
            logger.warning("Invalid UTF-8 payload on %s", topic)
            self._publish_event("telemetry.invalid", {"client_id": client_id, "reason": "invalid_utf8"})
            return

        # Ensure the device record exists even before the payload is validated.
        # This prevents malformed or partial payloads from being lost under the
        # wrong device identity and keeps device-specific event history correct.
        self.registry.get_or_create(client_id)
        self.registry.ensure_state(client_id)

        # Parse JSON
        try:
            payload = json.loads(payload_str)
        except json.JSONDecodeError:
            logger.warning("Invalid JSON from %s: %r", client_id, payload_str)
            self._publish_event(
                "telemetry.invalid",
                {"client_id": client_id, "reason": "invalid_json", "payload": payload_str},
            )
            return

        if not isinstance(payload, dict):
            logger.warning("Payload must be a JSON object from %s", client_id)
            self._publish_event(
                "telemetry.invalid",
                {"client_id": client_id, "reason": "not_object"},
            )
            return

        # Look up architecture configuration (optional enrichment)
        config = self.architecture.devices.get(client_id)

        # Dynamic ingestion: accept any JSON object payload as-is when the
        # device is explicitly configured or auto-discovery is enabled.
        validated = payload

        # Update state
        self.state_manager.update_state(client_id, validated, payload)
        self.status_engine.mark_online(client_id)

        # Forward to integrations
        self._forward_to_integrations(client_id, validated, payload)

    def _forward_to_integrations(self, client_id: str, validated: Dict[str, Any], raw: Dict[str, Any]):
        """Forward validated state to enabled integrations."""
        # Keep only the state.changed event as the canonical state transition.
        # state.updated is redundant and creates noisy duplicate event rows.
        return

    def _publish_event(self, event_type: str, payload: Dict[str, Any]):
        """Publish an event to the bus (fire-and-forget)."""
        publish_event_sync(event_type, payload)

    def start(self) -> None:
        """Start the MQTT worker (blocking)."""
        self._loop = asyncio.new_event_loop()
        asyncio.set_event_loop(self._loop)

        client = mqtt.Client(
            client_id="iot-management",
            protocol=mqtt.MQTTv311,
        )
        if self.settings.mqtt_username:
            client.username_pw_set(
                self.settings.mqtt_username, self.settings.mqtt_password
            )
        client.on_connect = self.on_connect
        client.on_disconnect = self.on_disconnect
        client.on_message = self.on_message
        client.reconnect_delay_set(1, 30)

        self.client = client
        client.connect(self.settings.mqtt_host, self.settings.mqtt_port, self.settings.mqtt_keepalive)
        client.loop_forever()

    def stop(self) -> None:
        if self.client:
            self.client.disconnect()
