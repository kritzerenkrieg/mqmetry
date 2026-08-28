"""WebSocket endpoint for real-time event streaming to the Web UI."""
from __future__ import annotations

from datetime import datetime, timezone
from typing import List

from fastapi import APIRouter, WebSocket, WebSocketDisconnect

from app.events.bus import event_bus

router = APIRouter()


class ConnectionManager:
    def __init__(self):
        self.active_connections: List[WebSocket] = []

    async def connect(self, websocket: WebSocket):
        await websocket.accept()
        self.active_connections.append(websocket)

    def disconnect(self, websocket: WebSocket):
        if websocket in self.active_connections:
            self.active_connections.remove(websocket)

    async def broadcast(self, message: dict):
        for connection in self.active_connections[:]:
            try:
                await connection.send_json(message)
            except Exception:
                self.disconnect(connection)


manager = ConnectionManager()


@router.websocket("/ws/events")
async def websocket_events(websocket: WebSocket):
    await manager.connect(websocket)
    try:
        while True:
            await websocket.receive_text()
    except WebSocketDisconnect:
        manager.disconnect(websocket)


async def event_forwarder(event_type: str, payload: dict):
    """Forward internal events to all WebSocket clients."""
    message = dict(payload or {})
    if not message.get("created_at"):
        message["created_at"] = datetime.now(timezone.utc).isoformat()
    await manager.broadcast({"type": event_type, "payload": payload, "created_at": message["created_at"]})


def setup_event_forwarding():
    """Subscribe the event bus to forward events to WebSocket clients."""
    event_bus.subscribe_all(event_forwarder)