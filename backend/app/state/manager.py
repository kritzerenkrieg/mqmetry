"""Runtime state management.

Maintains latest validated state derived from telemetry.
Configuration and runtime state are strictly separate.
"""
from __future__ import annotations

import logging
from datetime import datetime, timezone
from typing import Any, Dict, Optional

from sqlalchemy.orm import Session

from app.database.models import DeviceState
from app.devices.registry import DeviceRegistry
from app.events.bus import event_bus

logger = logging.getLogger(__name__)


class StateManager:
    """Manages device runtime state from telemetry.

    Telemetry is ingested dynamically: any JSON object payload is accepted
    and stored as-is. Architecture config is used for enrichment (status,
    HA discovery), never to reject telemetry.
    """

    def __init__(self, db: Session, registry: DeviceRegistry):
        self.db = db
        self.registry = registry

    def update_state(
        self,
        client_id: str,
        validated: Dict[str, Any],
        raw_payload: Dict[str, Any],
    ) -> DeviceState:
        """Update device state with validated telemetry."""
        state = self.registry.ensure_state(client_id)
        now = datetime.now(timezone.utc)

        # Detect state change
        changed = False
        for k, v in validated.items():
            if state.values.get(k) != v:
                changed = True
                break

        if changed:
            state.previous_values = dict(state.values)
            state.last_state_change = now

        state.values = validated
        state.last_seen = now
        state.last_message = raw_payload
        state.online = True
        self.db.commit()
        self.db.refresh(state)

        import asyncio

        loop = asyncio.get_event_loop()
        loop.create_task(
            event_bus.publish(
                "telemetry.received",
                {"client_id": client_id, "payload": raw_payload},
            )
        )
        if changed:
            loop.create_task(
                event_bus.publish(
                    "state.changed",
                    {
                        "client_id": client_id,
                        "values": validated,
                        "previous": state.previous_values,
                    },
                )
            )

        return state