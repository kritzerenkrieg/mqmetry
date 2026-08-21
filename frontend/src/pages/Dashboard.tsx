import { useEffect, useState } from "react";
import { api } from "../api";
import type { DeviceSummary, IntegrationStatus } from "../api";

function formatEventDate(value?: string | null) {
  if (!value) return "—";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "—" : date.toLocaleString();
}

export function Dashboard() {
  const [devices, setDevices] = useState<DeviceSummary[]>([]);
  const [integrations, setIntegrations] = useState<IntegrationStatus[]>([]);
  const [events, setEvents] = useState<{ type: string; payload: Record<string, unknown>; created_at?: string | null }[]>([]);
  const [wsConnected, setWsConnected] = useState(false);

  useEffect(() => {
    api.listDevices().then(setDevices).catch(console.error);
    api.listIntegrations().then(setIntegrations).catch(console.error);
    api.getEvents().then(setEvents).catch(console.error);

    // WebSocket for real-time updates
    const protocol = window.location.protocol === "https:" ? "wss" : "ws";
    const ws = new WebSocket(`${protocol}://${window.location.host}/ws/events`);
    ws.onopen = () => setWsConnected(true);
    ws.onclose = () => setWsConnected(false);
    ws.onmessage = (msg) => {
      try {
        const data = JSON.parse(msg.data);
        setEvents((prev) => [data, ...prev].slice(0, 50));
        if (data.type === "device.online" || data.type === "device.offline" || data.type === "state.changed") {
          api.listDevices().then(setDevices).catch(console.error);
        }
      } catch {
        // ignore
      }
    };
    return () => ws.close();
  }, []);

  const total = devices.length;
  const online = devices.filter((d) => d.online).length;
  const offline = devices.filter((d) => !d.online).length;
  const unconfigured = devices.filter((d) => !d.configured).length;

  return (
    <div className="dashboard">
      <h1>Dashboard</h1>
      <div className="stats">
        <div className="stat-card">
          <div className="stat-value">{total}</div>
          <div className="stat-label">Total Devices</div>
        </div>
        <div className="stat-card online">
          <div className="stat-value">{online}</div>
          <div className="stat-label">Online</div>
        </div>
        <div className="stat-card offline">
          <div className="stat-value">{offline}</div>
          <div className="stat-label">Offline</div>
        </div>
        <div className="stat-card unconfigured">
          <div className="stat-value">{unconfigured}</div>
          <div className="stat-label">Unconfigured</div>
        </div>
      </div>

      <div className="status-row">
        <div className="status-card">
          <h3>MQTT</h3>
          <span className={`badge ${wsConnected ? "badge-online" : "badge-offline"}`}>
            {wsConnected ? "Connected" : "Disconnected"}
          </span>
        </div>
        <div className="status-card">
          <h3>Database</h3>
          <span className="badge badge-online">Connected</span>
        </div>
        <div className="status-card">
          <h3>Integrations</h3>
          {integrations.map((i) => (
            <div key={i.name} className="integration-row">
              <span>{i.name}</span>
              <span className={`badge ${i.enabled ? "badge-online" : "badge-offline"}`}>
                {i.enabled ? "Enabled" : "Disabled"}
              </span>
            </div>
          ))}
        </div>
      </div>

      <div className="events-section">
        <h2>Recent Events</h2>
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
                <td>{e.type}</td>
                <td>{JSON.stringify(e.payload)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </div>
  );
}