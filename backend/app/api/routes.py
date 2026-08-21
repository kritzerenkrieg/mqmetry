"""REST API routes for device and integration management."""
from __future__ import annotations

from typing import List, Optional

from fastapi import APIRouter, Depends, HTTPException, Query
from pydantic import BaseModel
from sqlalchemy.orm import Session

from app.config.settings import get_settings
from app.database.models import (
    Device,
    DeviceConfiguration,
    DeviceEvent,
    DeviceState,
    Integration,
)
from app.database.session import get_db
from app.events.bus import event_bus
from app.services.runtime import RuntimeConfigService, normalize_device_config

router = APIRouter(prefix="/api")

# --- Schemas ---------------------------------------------------------------


class DeviceSummary(BaseModel):
    client_id: str
    name: Optional[str] = None
    discovered: bool
    configured: bool
    online: bool = False
    last_seen: Optional[str] = None


class DeviceDetail(BaseModel):
    client_id: str
    name: Optional[str] = None
    discovered: bool
    configured: bool
    configuration: Optional[dict] = None
    configuration_source: Optional[str] = None
    state: Optional[dict] = None


class DeviceStateResponse(BaseModel):
    client_id: str
    values: dict
    previous_values: dict
    last_seen: Optional[str] = None
    last_message: Optional[dict] = None
    last_state_change: Optional[str] = None
    online: bool


class DeviceEventResponse(BaseModel):
    event_type: str
    payload: Optional[dict] = None
    created_at: str


class IntegrationStatus(BaseModel):
    name: str
    enabled: bool
    connected: bool = False


# --- Helpers ---------------------------------------------------------------


def get_runtime_service() -> RuntimeConfigService:
    return RuntimeConfigService(get_settings())


def _get_device_or_404(db: Session, client_id: str) -> Device:
    device = db.query(Device).filter(Device.client_id == client_id).first()
    if device is None:
        raise HTTPException(status_code=404, detail="Device not found")
    return device


def _device_display_name(device: Device, config_json: Optional[dict]) -> str:
    if isinstance(config_json, dict):
        return config_json.get("name") or device.name
    return device.name


# --- Devices ---------------------------------------------------------------


@router.get("/devices", response_model=List[DeviceSummary])
def list_devices(db: Session = Depends(get_db)):
    devices = db.query(Device).order_by(Device.client_id).all()
    result = []
    for device in devices:
        state = (
            db.query(DeviceState).filter(DeviceState.device_id == device.id).first()
        )
        config = (
            db.query(DeviceConfiguration)
            .filter(DeviceConfiguration.device_id == device.id)
            .first()
        )
        result.append(
            DeviceSummary(
                client_id=device.client_id,
                name=_device_display_name(device, config.config_json if config else None),
                discovered=device.discovered,
                configured=device.configured,
                online=state.online if state else False,
                last_seen=state.last_seen.isoformat() if state and state.last_seen else None,
            )
        )
    return result


@router.get("/devices/{client_id}", response_model=DeviceDetail)
def get_device(client_id: str, db: Session = Depends(get_db)):
    device = _get_device_or_404(db, client_id)
    config = (
        db.query(DeviceConfiguration).filter(DeviceConfiguration.device_id == device.id).first()
    )
    state = (
        db.query(DeviceState).filter(DeviceState.device_id == device.id).first()
    )
    config_json = config.config_json if config else None

    return DeviceDetail(
        client_id=device.client_id,
        name=_device_display_name(device, config_json),
        discovered=device.discovered,
        configured=device.configured,
        configuration=config_json,
        configuration_source="database" if config_json else None,
        state={
            "values": state.values if state else {},
            "online": state.online if state else False,
            "last_seen": state.last_seen.isoformat() if state and state.last_seen else None,
        },
    )


@router.get("/devices/{client_id}/configuration")
def get_device_configuration(client_id: str, db: Session = Depends(get_db)):
    device = _get_device_or_404(db, client_id)
    config = (
        db.query(DeviceConfiguration).filter(DeviceConfiguration.device_id == device.id).first()
    )
    if config is not None:
        return {"source": "database", "config": config.config_json}
    raise HTTPException(status_code=404, detail="Device not configured")


@router.put("/devices/{client_id}/configuration")
def put_device_configuration(
    client_id: str,
    config: dict,
    db: Session = Depends(get_db),
    runtime: RuntimeConfigService = Depends(get_runtime_service),
):
    device = db.query(Device).filter(Device.client_id == client_id).first()
    if device is None:
        device = Device(client_id=client_id, discovered=True)
        db.add(device)
        db.commit()
        db.refresh(device)

    normalized = normalize_device_config(config, client_id)
    if normalized is None:
        raise HTTPException(status_code=400, detail="Invalid device configuration")

    existing = (
        db.query(DeviceConfiguration).filter(DeviceConfiguration.device_id == device.id).first()
    )
    if existing:
        existing.config_json = normalized.model_dump()
    else:
        db.add(DeviceConfiguration(device_id=device.id, config_json=normalized.model_dump()))
    device.configured = True
    device.name = normalized.name
    db.commit()
    db.refresh(device)

    # Best-effort propagation to the live runtime; config is already persisted.
    try:
        runtime.apply_device_config(client_id, normalized.model_dump())
    except Exception:
        pass

    return {"status": "ok", "client_id": client_id}


@router.get("/devices/{client_id}/state", response_model=DeviceStateResponse)
def get_device_state(client_id: str, db: Session = Depends(get_db)):
    device = _get_device_or_404(db, client_id)
    state = (
        db.query(DeviceState).filter(DeviceState.device_id == device.id).first()
    )
    if state is None:
        return DeviceStateResponse(
            client_id=client_id,
            values={},
            previous_values={},
            online=False,
        )
    return DeviceStateResponse(
        client_id=client_id,
        values=state.values,
        previous_values=state.previous_values,
        last_seen=state.last_seen.isoformat() if state.last_seen else None,
        last_message=state.last_message,
        last_state_change=state.last_state_change.isoformat() if state.last_state_change else None,
        online=state.online,
    )


@router.get("/devices/{client_id}/events", response_model=List[DeviceEventResponse])
def get_device_events(
    client_id: str,
    limit: int = Query(default=50, ge=1, le=500),
    db: Session = Depends(get_db),
):
    device = _get_device_or_404(db, client_id)
    events = (
        db.query(DeviceEvent)
        .filter(DeviceEvent.device_id == device.id)
        .order_by(DeviceEvent.created_at.desc())
        .limit(limit)
        .all()
    )
    return [
        DeviceEventResponse(
            event_type=e.event_type,
            payload=e.payload,
            created_at=e.created_at.isoformat() if e.created_at else None,
        )
        for e in events
    ]


# --- Integrations ------------------------------------------------------------


@router.get("/integrations", response_model=List[IntegrationStatus])
def list_integrations(db: Session = Depends(get_db)):
    integrations = db.query(Integration).all()
    return [
        IntegrationStatus(
            name=i.name,
            enabled=i.enabled,
            connected=False,
        )
        for i in integrations
    ]


@router.get("/integrations/home-assistant")
def get_home_assistant_status(db: Session = Depends(get_db)):
    integration = (
        db.query(Integration).filter(Integration.name == "home_assistant").first()
    )
    if integration is None:
        return {"name": "home_assistant", "enabled": False, "config": {}}
    return {
        "name": integration.name,
        "enabled": integration.enabled,
        "config": integration.config,
    }


# --- Events ------------------------------------------------------------------


@router.get("/events")
def get_recent_events(limit: int = Query(default=100, ge=1, le=1000)):
    events = event_bus.recent_events(limit)
    return [
        {
            "type": e.type,
            "payload": e.payload,
            "created_at": e.created_at.isoformat(),
        }
        for e in events
    ]