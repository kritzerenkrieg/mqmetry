export interface DeviceSummary {
  client_id: string;
  name: string | null;
  discovered: boolean;
  configured: boolean;
  online: boolean;
  last_seen: string | null;
}

export interface DeviceDetail {
  client_id: string;
  name: string | null;
  discovered: boolean;
  configured: boolean;
  configuration: Record<string, unknown> | null;
  configuration_source: string | null;
  state: {
    values: Record<string, unknown>;
    online: boolean;
    last_seen: string | null;
  } | null;
}

export interface DeviceConfiguration {
  source: string;
  config: Record<string, unknown>;
}

export interface DeviceState {
  client_id: string;
  values: Record<string, unknown>;
  previous_values: Record<string, unknown>;
  last_seen: string | null;
  last_message: Record<string, unknown> | null;
  last_state_change: string | null;
  online: boolean;
}

export interface DeviceEvent {
  event_type: string;
  payload: Record<string, unknown> | null;
  created_at: string;
}

export interface IntegrationStatus {
  name: string;
  enabled: boolean;
  connected: boolean;
}

const API_BASE = "/api";

async function get<T>(path: string): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`);
  if (!res.ok) throw new Error(`API error: ${res.status}`);
  return res.json() as Promise<T>;
}

async function put<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok) throw new Error(`API error: ${res.status}`);
  return res.json() as Promise<T>;
}

export const api = {
  listDevices: () => get<DeviceSummary[]>("/devices"),
  getDevice: (clientId: string) => get<DeviceDetail>(`/devices/${encodeURIComponent(clientId)}`),
  getDeviceState: (clientId: string) => get<DeviceState>(`/devices/${encodeURIComponent(clientId)}/state`),
  getDeviceEvents: (clientId: string) => get<DeviceEvent[]>(`/devices/${encodeURIComponent(clientId)}/events`),
  getDeviceConfiguration: (clientId: string) => get<DeviceConfiguration>(`/devices/${encodeURIComponent(clientId)}/configuration`),
  putDeviceConfiguration: (clientId: string, config: unknown) => put(`/devices/${encodeURIComponent(clientId)}/configuration`, config),
  listIntegrations: () => get<IntegrationStatus[]>("/integrations"),
  getHomeAssistant: () => get<IntegrationStatus>("/integrations/home-assistant"),
  getEvents: () => get<{ type: string; payload: Record<string, unknown>; created_at: string }[]>("/events"),
};