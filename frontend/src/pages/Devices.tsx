import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { api } from "../api";
import type { DeviceSummary } from "../api";

export function Devices() {
  const [devices, setDevices] = useState<DeviceSummary[]>([]);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    api.listDevices().then((d) => {
      setDevices(d);
      setLoading(false);
    }).catch(console.error);
  }, []);

  if (loading) return <div className="loading">Loading devices...</div>;

  return (
    <div className="devices-page">
      <h1>Devices</h1>
      <table className="devices-table">
        <thead>
          <tr>
            <th>Client ID</th>
            <th>Name</th>
            <th>Status</th>
            <th>Last Seen</th>
            <th>Configuration</th>
          </tr>
        </thead>
        <tbody>
          {devices.map((device) => (
            <tr key={device.client_id}>
              <td>
                <Link to={`/devices/${encodeURIComponent(device.client_id)}`}>
                  {device.client_id}
                </Link>
              </td>
              <td>{device.name || "-"}</td>
              <td>
                <span className={`badge ${device.online ? "badge-online" : "badge-offline"}`}>
                  {device.online ? "ONLINE" : "OFFLINE"}
                </span>
              </td>
              <td>{device.last_seen ? new Date(device.last_seen).toLocaleString() : "-"}</td>
              <td>
                <span className={`badge ${device.configured ? "badge-online" : "badge-warning"}`}>
                  {device.configured ? "CONFIGURED" : "UNCONFIGURED"}
                </span>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}