import { useEffect, useState } from "react";
import { useParams } from "react-router-dom";
import { api } from "../api";
import type { DeviceDetail as DeviceDetailType, DeviceState, DeviceEvent, DeviceConfiguration } from "../api";

const CONFIG_TEMPLATE = `{
  "name": "My Device",
  "telemetry": {
    "value": {
      "type": "integer",
      "name": "Value",
      "unit": null,
      "required": true,
      "min": 0,
      "max": 100
    }
  },
  "status": {
    "enabled": true,
    "method": "mqtt_activity",
    "timeout": 60
  },
  "integrations": {
    "home_assistant": {
      "enabled": true,
      "device": {
        "name": "My Device",
        "manufacturer": "My Manufacturer",
        "model": "My Model"
      }
    }
  }
}`;

function formatEventDate(value?: string | null) {
  if (!value) return "—";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString();
}

export function DeviceDetail() {
  const { clientId = "" } = useParams();
  const [device, setDevice] = useState<DeviceDetailType | null>(null);
  const [state, setState] = useState<DeviceState | null>(null);
  const [events, setEvents] = useState<DeviceEvent[]>([]);
  const [config, setConfig] = useState<Record<string, unknown> | null>(null);
  const [configSource, setConfigSource] = useState<string | null>(null);
  const [editing, setEditing] = useState(false);
  const [configText, setConfigText] = useState("");
  const [saveMsg, setSaveMsg] = useState("");

  const refreshDevice = () => {
    api.getDevice(clientId).then(setDevice).catch(console.error);
    api.getDeviceState(clientId).then(setState).catch(console.error);
    api.getDeviceEvents(clientId).then(setEvents).catch(console.error);
    api.getDeviceConfiguration(clientId)
      .then((cfg: DeviceConfiguration) => {
        setConfig(cfg.config);
        setConfigSource(cfg.source);
      })
      .catch(() => {
        setConfig(null);
        setConfigSource(null);
      });
  };

  useEffect(() => {
    refreshDevice();

    const protocol = window.location.protocol === "https:" ? "wss" : "ws";
    const ws = new WebSocket(`${protocol}://${window.location.host}/ws/events`);

    ws.onmessage = (msg) => {
      try {
        const data = JSON.parse(msg.data);
        const eventClientId = data.payload?.client_id;
        if (
          (data.type === "state.updated" || data.type === "device.online" || data.type === "device.offline")
          && eventClientId === clientId
        ) {
          refreshDevice();
        }
      } catch {
        // ignore
      }
    };

    return () => ws.close();
  }, [clientId]);

  const startEdit = () => {
    setConfigText(config ? JSON.stringify(config, null, 2) : CONFIG_TEMPLATE);
    setEditing(true);
  };

  const saveConfig = async () => {
    try {
      const parsed = JSON.parse(configText);
      await api.putDeviceConfiguration(clientId, parsed);
      setConfig(parsed);
      setConfigSource("database");
      setEditing(false);
      setSaveMsg("Configuration saved");
      setTimeout(() => setSaveMsg(""), 3000);
    } catch (e) {
      setSaveMsg(`Error: ${(e as Error).message}`);
    }
  };

  if (!device) return <div className="loading">Loading device...</div>;

  return (
    <div className="device-detail">
      <h1>{device.name || device.client_id}</h1>
      <div className="device-meta">
        <span className={`badge ${device.state?.online ? "badge-online" : "badge-offline"}`}>
          {device.state?.online ? "ONLINE" : "OFFLINE"}
        </span>
        <span className={`badge ${device.configured ? "badge-online" : "badge-warning"}`}>
          {device.configured ? "CONFIGURED" : "UNCONFIGURED"}
        </span>
        <span className="client-id">Client ID: {device.client_id}</span>
      </div>

      <div className="detail-grid">
        <div className="detail-card">
          <h2>Current State</h2>
          {state && (
            <table className="state-table">
              <tbody>
                {Object.entries(state.values).map(([k, v]) => (
                  <tr key={k}>
                    <td>{k}</td>
                    <td>{String(v)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          {state?.last_seen && (
            <p className="last-seen">Last seen: {new Date(state.last_seen).toLocaleString()}</p>
          )}
        </div>

        <div className="detail-card">
          <h2>Configuration</h2>
          <p className="config-help">
            Define how this device's telemetry is interpreted and exposed (e.g. to Home Assistant).
            This maps the raw JSON fields the device publishes to typed entities, status rules, and integrations.
          </p>
          {config ? (
            <>
              <p className="config-source">
                Source: <span className="config-source-badge">{configSource === "architecture.yaml" ? "architecture.yaml (read-only)" : "database (editable)"}</span>
              </p>
              <pre className="config-view">{JSON.stringify(config, null, 2)}</pre>
            </>
          ) : (
            <p className="unconfigured-note">
              No configuration defined yet. Click "Edit Configuration" to define how this device's
              telemetry should be interpreted and exposed.
            </p>
          )}
          {!editing ? (
            <button onClick={startEdit} className="btn">Edit Configuration</button>
          ) : (
            <div className="config-editor">
              <textarea
                value={configText}
                onChange={(e) => setConfigText(e.target.value)}
                rows={15}
                className="config-textarea"
              />
              <div className="btn-row">
                <button onClick={saveConfig} className="btn btn-primary">Save</button>
                <button onClick={() => setEditing(false)} className="btn">Cancel</button>
              </div>
            </div>
          )}
          {saveMsg && <p className="save-msg">{saveMsg}</p>}
        </div>
      </div>

      <div className="detail-card">
        <h2>Events</h2>
        {events.length === 0 ? (
          <p className="empty-state">No events recorded yet.</p>
        ) : (
          <table className="events-table">
            <thead>
              <tr>
                <th>Time</th>
                <th>Type</th>
                <th>Payload</th>
              </tr>
            </thead>
            <tbody>
              {events.map((e, i) => (
                <tr key={i}>
                  <td>{formatEventDate(e.created_at)}</td>
                  <td>{e.event_type}</td>
                  <td>{JSON.stringify(e.payload)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </div>
  );
}