"""Device registry: discovery, configuration, and lookup.

Canonical external device ID = MQTT client_id.
No second identifier is required for normal operation.
"""
from __future__ import annotations

import logging
from typing import Optional

from sqlalchemy.orm import Session

from app.config.architecture import ArchitectureConfig, DeviceConfig
from app.database.models import Device, DeviceConfiguration, DeviceState
from app.events.bus import event_bus

logger = logging.getLogger(__name__)


class DeviceRegistry:
    """Manages device records, discovery, and configuration."""

    def __init__(self, db: Session, architecture: ArchitectureConfig):
        self.db = db
        self.architecture = architecture

    def get_or_create(self, client_id: str) -> Device:
        """Get a device by client_id, creating it if unknown (discovery)."""
        device = (
            self.db.query(Device).filter(Device.client_id == client_id).first()
        )
        if device is None:
            device = Device(
                client_id=client_id,
                discovered=True,
                configured=client_id in self.architecture.devices,
            )
            self.db.add(device)
            self.db.commit()
            self.db.refresh(device)
            logger.info("Discovered device %s", client_id)
            # Fire-and-forget event publish (sync wrapper)
            import asyncio

            asyncio.get_event_loop().create_task(
                event_bus.publish(
                    "device.discovered", {"client_id": client_id}
                )
            )
        return device

    def get(self, client_id: str) -> Optional[Device]:
        return self.db.query(Device).filter(Device.client_id == client_id).first()

    def list_devices(self) -> list[Device]:
        return self.db.query(Device).order_by(Device.client_id).all()

    def get_configuration(self, client_id: str) -> Optional[DeviceConfig]:
        """Get architecture config for a device, if configured."""
        return self.architecture.devices.get(client_id)

    def save_configuration(self, client_id: str, config: DeviceConfig) -> Device:
        """Persist architecture configuration for a device."""
        device = self.get_or_create(client_id)
        existing = (
            self.db.query(DeviceConfiguration)
            .filter(DeviceConfiguration.device_id == device.id)
            .first()
        )
        if existing:
            existing.config_json = config.model_dump()
        else:
            self.db.add(
                DeviceConfiguration(
                    device_id=device.id, config_json=config.model_dump()
                )
            )
        device.configured = True
        device.name = config.name
        self.db.commit()
        self.db.refresh(device)

        import asyncio

        asyncio.get_event_loop().create_task(
            event_bus.publish("device.configured", {"client_id": client_id})
        )
        return device

    def get_state(self, client_id: str) -> Optional[DeviceState]:
        device = self.get(client_id)
        if device is None:
            return None
        return self.db.query(DeviceState).filter(
            DeviceState.device_id == device.id
        ).first()

    def ensure_state(self, client_id: str) -> DeviceState:
        """Get or create the runtime state row for a device."""
        device = self.get_or_create(client_id)
        state = (
            self.db.query(DeviceState)
            .filter(DeviceState.device_id == device.id)
            .first()
        )
        if state is None:
            state = DeviceState(device_id=device.id)
            self.db.add(state)
            self.db.commit()
            self.db.refresh(state)
        return state