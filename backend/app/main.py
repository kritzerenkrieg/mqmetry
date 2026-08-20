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
from app.config.architecture import ArchitectureConfig, load_architecture_config
from app.config.settings import get_settings
from app.database.session import Base, engine
from app.devices.registry import DeviceRegistry
from app.events.bus import event_bus
from app.integrations.homeassistant.adapter import HomeAssistantAdapter
from app.mqtt.worker import MQTTWorker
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


@asynccontextmanager
async def lifespan(app: FastAPI):
    """Application lifespan: initialize DB, load config, start background tasks."""
    settings = get_settings()
    setup_logging(settings.log_level)

    # Create tables
    Base.metadata.create_all(bind=engine)

    # Load architecture configuration
    try:
        app_state["architecture"] = load_architecture_config(
            settings.architecture_config_path
        )
        logger.info(
            "Loaded architecture config with %d devices",
            len(app_state["architecture"].devices),
        )
    except FileNotFoundError:
        logger.warning(
            "Architecture config %s not found; using empty config",
            settings.architecture_config_path,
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
                    engine = StatusEngine(db, registry)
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