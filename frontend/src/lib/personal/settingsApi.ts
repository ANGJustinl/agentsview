import { orvalFetch } from "../api/runtime.js";

export const PERSONAL_SETTINGS_CHANGED = "agentsview:personal-settings-changed";

export interface PersonalPreferences {
  pages: string[];
  providers: string[];
}

export interface FleetDevice {
  id: string;
  name: string;
  version: string;
  last_seen_at: string;
  uptime_seconds: number;
  sync_status: string;
}

export interface FleetBatch {
  id: string;
  version: string;
  devices: string[];
}

const preferencesPath = "/api/v1/personal/settings";
const devicesPath = "/api/v1/fleet/devices";
const batchesPath = "/api/v1/fleet/batches";

export function loadPersonalPreferences(signal: AbortSignal) {
  return orvalFetch<PersonalPreferences>(preferencesPath, { signal });
}

export function savePersonalPreferences(preferences: PersonalPreferences) {
  return orvalFetch<void>(preferencesPath, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(preferences),
  });
}

export function loadFleetDevices(signal: AbortSignal) {
  return orvalFetch<{ devices: FleetDevice[] }>(devicesPath, { signal });
}

export function loadFleetBatches(signal: AbortSignal) {
  return orvalFetch<{ batches: FleetBatch[] }>(batchesPath, { signal });
}

export function queueFleetBatch(devices: string[], version: string) {
  return orvalFetch<void>(batchesPath, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ devices, version }),
  });
}
