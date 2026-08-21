"""IoT Management Platform - FastAPI application entry point."""
from __future__ import annotations

import asyncio
import logging
import threading
from contextlib import asynccontextmanager
from typing import Optional

from fastapi import FastAPI
from fastapi.middleware.cors import CORSMiddleware

from app.api.routes import router as api_router
from app.api.websocket import router as ws_router, setup_event_forwarding
from app.config.architecture import ArchitectureConfig
from app.config.settings import get_settings
from app.database.models import Device, DeviceConfiguration
from app.database.session import Base, SessionLocal, engine
from app.devices.registry import DeviceRegistry
from app.events.bus import event_bus
from app.integrations.homeassistant.adapter import HomeAssistantAdapter
from app.mqtt.worker import MQTTWorker
from app.services.runtime import normalize_device_config
from app.state.manager import StateManager
from app.status.engine import StatusEngine

logger = logging.getLogger(__name__)

# Global app state
app_state = {
    "architecture": ArchitectureConfig(devices={}),
    "mqtt_worker": None,
    "ha_adapter": None,
    "status_engine": None,
    "registry": None,
}


def setup_logging(level: str = "INFO"):
    logging.basicConfig(
        level=getattr(logging, level.upper(), logging.INFO),
        format="%(asctime)s %(levelname)s %(name)s: %(message)s",
    )


def refresh_runtime_architecture() -> ArchitectureConfig:
    """Load the live runtime architecture from the database.

    The DB-backed config is the canonical source of truth; the in-memory
    architecture is only a working copy used by MQTT and HA adapters.
    """
    db = SessionLocal()
    try:
        devices = {}
        rows = db.query(DeviceConfiguration).all()
        for row in rows:
            device = db.query(Device).filter(Device.id == row.device_id).first()
            if device is None:
                continue
            config = normalize_device_config(row.config_json, device.client_id)
            if config is None:
                continue
            devices[device.client_id] = config
        refreshed = ArchitectureConfig(devices=devices)
        app_state["architecture"] = refreshed
        return refreshed
    finally:
        db.close()


@asynccontextmanager
async def lifespan(app: FastAPI):
    """Application lifespan: initialize DB, load config, start background tasks."""
    settings = get_settings()
    setup_logging(settings.log_level)

    # Create tables
    Base.metadata.create_all(bind=engine)

    # The runtime config is stored in Postgres as the source of truth.
    # Hydrate the in-memory architecture from the database before starting the
    # live MQTT/HA workers so they can emit the correct state payloads.
    app_state["architecture"] = refresh_runtime_architecture()
    logger.info(
        "Runtime device config loaded from Postgres: %s devices",
        len(app_state["architecture"].devices),
    )

    # Set up WebSocket event forwarding
    setup_event_forwarding()

    # Start background tasks
    tasks = []

    # Status engine background task
    async def status_loop():
        from app.database.session import SessionLocal

        while True:
            try:
                db = SessionLocal()
                try:
                    registry = DeviceRegistry(db, app_state["architecture"])
                    app_state["registry"] = registry
                    engine = StatusEngine(db, registry)
                    app_state["status_engine"] = engine
                    engine._evaluate_all()
                finally:
                    db.close()
            except Exception:
                logger.exception("Status evaluation failed")
            await asyncio.sleep(5)

    tasks.append(asyncio.create_task(status_loop()))

    # Start MQTT worker in a thread (paho is blocking)
    def run_mqtt_worker():
        from app.database.session import SessionLocal

        db = SessionLocal()
        try:
            registry = DeviceRegistry(db, app_state["architecture"])
            state_manager = StateManager(db, registry)
            status_engine = StatusEngine(db, registry)
            worker = MQTTWorker(
                settings=settings,
                architecture=app_state["architecture"],
                db_factory=SessionLocal,
                state_manager=state_manager,
                status_engine=status_engine,
                registry=registry,
            )
            app_state["registry"] = registry
            app_state["status_engine"] = status_engine
            app_state["mqtt_worker"] = worker
            worker.start()
        finally:
            db.close()

    mqtt_thread = threading.Thread(target=run_mqtt_worker, daemon=True)
    mqtt_thread.start()

    # Start HA adapter in a thread
    def run_ha_adapter():
        adapter = HomeAssistantAdapter(settings, app_state["architecture"])
        app_state["ha_adapter"] = adapter
        adapter.start()

    ha_thread = threading.Thread(target=run_ha_adapter, daemon=True)
    ha_thread.start()

    logger.info("IoT Management Platform started")
    yield

    # Shutdown
    if app_state.get("mqtt_worker"):
        app_state["mqtt_worker"].stop()
    if app_state.get("ha_adapter"):
        app_state["ha_adapter"].stop()
    for task in tasks:
        task.cancel()


app = FastAPI(
    title="IoT Management Platform",
    description="Configuration-driven, device-agnostic IoT management platform",
    version="0.1.0",
    lifespan=lifespan,
)

# CORS for frontend
app.add_middleware(
    CORSMiddleware,
    allow_origins=["*"],  # Configure in production
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

app.include_router(api_router)
app.include_router(ws_router)


@app.get("/health")
def health():
    return {"status": "ok"}