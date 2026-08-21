"""Internal event system.

Events are published to an in-process pub/sub bus and can be consumed by
integrations, the WebSocket API, and future adapters.
"""
from __future__ import annotations

import asyncio
import logging
from collections import defaultdict
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any, Awaitable, Callable, Dict, List, Optional

logger = logging.getLogger(__name__)

EventHandler = Callable[[str, Dict[str, Any]], Awaitable[None]]


@dataclass
class Event:
    type: str
    payload: Dict[str, Any]
    created_at: datetime = field(default_factory=lambda: datetime.now(timezone.utc))


class EventBus:
    """Async pub/sub event bus."""

    def __init__(self) -> None:
        self._subscribers: Dict[str, List[EventHandler]] = defaultdict(list)
        self._history: List[Event] = []
        self._history_limit = 1000

    def subscribe(self, event_type: str, handler: EventHandler) -> None:
        self._subscribers[event_type].append(handler)

    def subscribe_all(self, handler: EventHandler) -> None:
        """Subscribe to all events."""
        self._subscribers["*"].append(handler)

    async def publish(self, event_type: str, payload: Dict[str, Any]) -> None:
        event = Event(type=event_type, payload=payload)
        self._history.append(event)
        if len(self._history) > self._history_limit:
            self._history = self._history[-self._history_limit:]

        handlers = list(self._subscribers.get(event_type, []))
        handlers += list(self._subscribers.get("*", []))
        for handler in handlers:
            try:
                await handler(event_type, payload)
            except Exception:
                logger.exception("Event handler failed for %s", event_type)

    def recent_events(self, limit: int = 100) -> List[Event]:
        return self._history[-limit:]


def publish_event_sync(event_type: str, payload: Dict[str, Any]) -> None:
    """Publish an event from a synchronous (blocking) context.

    In async contexts a running event loop exists, so the coroutine is
    scheduled as a fire-and-forget task.  In blocking threads (e.g. the
    MQTT worker's ``client.loop_forever()`` call) there is no running
    loop, so the coroutine is executed to completion via ``asyncio.run()``.
    Without this, tasks created with ``loop.create_task()`` are scheduled
    on a loop that never starts and the handler never fires.
    """
    try:
        asyncio.get_running_loop()
        # We are inside an asyncio task — schedule fire-and-forget.
        asyncio.create_task(event_bus.publish(event_type, payload))
    except RuntimeError:
        # No running loop (blocking thread) — execute synchronously.
        asyncio.run(event_bus.publish(event_type, payload))


# Global event bus instance
event_bus = EventBus()
