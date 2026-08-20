"""Device status engine.

Status is an architectural concern, not firmware behavior.
Extensible methods: mqtt_activity, mqtt_lwt, heartbeat, custom, disabled.
"""
from __future__ import annotations

import asyncio
import logging
from datetime import datetime, timedelta, timezone
from typing import Optional

from sqlalchemy.orm import Session

from app.config.architecture import StatusConfig, StatusMethod
from app.database.models import Device, DeviceState
from app.devices.registry import DeviceRegistry
from app.events.bus import event_bus

logger = logging.getLogger(__name__)


class StatusEngine:
    """Evaluates device online/offline status based on configured rules."""

    def __init__(self, db: Session, registry: DeviceRegistry):
        self.db = db
        self.registry = registry
        self._check_interval = 5  # seconds

    async def run(self) -> None:
        """Background task that periodically evaluates device status."""
        while True:
            try:
                self._evaluate_all()
            except Exception:
                logger.exception("Status evaluation failed")
            await asyncio.sleep(self._check_interval)

    def _evaluate_all(self) -> None:
        for device in self.registry.list_devices():
            config = self.registry.get_configuration(device.client_id)
            if config is None or not config.status.enabled:
                continue
            self._evaluate_device(device, config.status)

    def _evaluate_device(self, device: Device, status_config: StatusConfig) -> None:
        state = self.registry.get_state(device.client_id)
        if state is None:
            return

        now = datetime.now(timezone.utc)
        online = False

        # Normalize last_seen to timezone-aware (SQLite stores naive datetimes)
        last_seen = state.last_seen
        if last_seen is not None and last_seen.tzinfo is None:
            last_seen = last_seen.replace(tzinfo=timezone.utc)

        if status_config.method == StatusMethod.MQTT_ACTIVITY:
            if last_seen is not None:
                timeout = timedelta(seconds=status_config.timeout)
                online = (now - last_seen) <= timeout
        elif status_config.method == StatusMethod.MQTT_LWT:
            # LWT handled by MQTT worker via will messages
            online = state.online
        elif status_config.method == StatusMethod.HEARTBEAT:
            if last_seen is not None:
                timeout = timedelta(seconds=status_config.timeout)
                online = (now - last_seen) <= timeout
        elif status_config.method == StatusMethod.CUSTOM:
            online = state.online
        elif status_config.method == StatusMethod.DISABLED:
            online = state.online

        if state.online != online:
            state.online = online
            self.db.commit()
            import asyncio

            asyncio.get_event_loop().create_task(
                event_bus.publish(
                    "device.online" if online else "device.offline",
                    {"client_id": device.client_id},
                )
            )
            logger.info(
                "Device %s is now %s", device.client_id, "ONLINE" if online else "OFFLINE"
            )

    def mark_online(self, client_id: str) -> None:
        """Mark a device online (e.g. on telemetry receipt)."""
        state = self.registry.ensure_state(client_id)
        if not state.online:
            state.online = True
            self.db.commit()
            import asyncio

            asyncio.get_event_loop().create_task(
                event_bus.publish("device.online", {"client_id": client_id})
            )

    def mark_offline(self, client_id: str) -> None:
        """Mark a device offline (e.g. on LWT)."""
        state = self.registry.ensure_state(client_id)
        if state.online:
            state.online = False
            self.db.commit()
            import asyncio

            asyncio.get_event_loop().create_task(
                event_bus.publish("device.offline", {"client_id": client_id})
            )