// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vite-plus/test";
import { mount, tick, unmount } from "svelte";
import { DataService, FleetService } from "../../api/generated/index.js";
import ArchiveMaintenance from "./ArchiveMaintenance.svelte";

vi.mock("../../api/generated/index.js", () => ({
  DataService: {
    getApiV1DataMaintenance: vi.fn(),
    getApiV1DataMaintenanceJobsById: vi.fn(),
    postApiV1DataMaintenanceCompact: vi.fn(),
  },
  FleetService: { getApiV1FleetDevices: vi.fn() },
}));

afterEach(() => {
  vi.useRealTimers();
  vi.resetAllMocks();
});

it("recovers a running compaction on page load and renders its result", async () => {
  vi.useFakeTimers();
  const job = {
    id: "bcef1964-8719-41f6-9773-dcdd34c600ec",
    status: "running" as const,
    phase: "building",
    started_at: "2026-12-03T00:00:00Z",
    bytes: 1024,
    total_bytes: 2048,
    reclaimed_bytes: 0,
    paused_millis: 0,
    recovery_required: false,
    writes_paused: true,
  };
  const finished = {
    ...job,
    status: "succeeded" as const,
    phase: "resumed",
    reclaimed_bytes: 4096,
    writes_paused: false,
    finished_at: "2026-12-03T00:00:30Z",
    paused_millis: 29200,
  };
  const overview = {
    archive: {
      database_bytes: 16384,
      freelist_bytes: 4096,
      wal_bytes: 0,
      shm_bytes: 0,
      total_bytes: 16384,
      page_size: 4096,
      page_count: 4,
      freelist_count: 1,
      estimated_database_bytes: 12288,
      estimated_reclaim_bytes: 4096,
      staging_required_bytes: 40960,
    },
    available_bytes: 65536,
    can_start: true,
    upgrade_pending: false,
    queue_count: 0,
    writes_paused: true,
  };
  vi.mocked(DataService.getApiV1DataMaintenance)
    .mockResolvedValueOnce({ ...overview, job })
    .mockResolvedValue({ ...overview, writes_paused: false, job: finished });
  vi.mocked(DataService.getApiV1DataMaintenanceJobsById).mockResolvedValue(finished);
  vi.mocked(FleetService.getApiV1FleetDevices).mockResolvedValue({ devices: [], providers: [] });
  const view = mount(ArchiveMaintenance, { target: document.body });
  try {
    await vi.advanceTimersByTimeAsync(0);
    await tick();
    expect(document.querySelector("progress")?.value).toBe(1024);
    expect(document.body.textContent).toContain("Archive writes paused");
    await vi.advanceTimersByTimeAsync(2000);
    await tick();
    expect(document.body.textContent).toContain("Recovered 4 KiB");
    expect(document.body.textContent).toContain("Writes paused for 29.2 s");
    expect(DataService.postApiV1DataMaintenanceCompact).not.toHaveBeenCalled();
  } finally {
    await unmount(view);
  }
});

it("makes the preview confirmation usable without waiting for Fleet status", async () => {
  const estimate = {
    database_bytes: 16384,
    freelist_bytes: 4096,
    wal_bytes: 0,
    shm_bytes: 0,
    total_bytes: 16384,
    page_size: 4096,
    page_count: 4,
    freelist_count: 1,
    estimated_database_bytes: 12288,
    estimated_reclaim_bytes: 4096,
    staging_required_bytes: 40960,
  };
  vi.mocked(DataService.getApiV1DataMaintenance).mockResolvedValue({
    archive: estimate,
    available_bytes: 65536,
    can_start: true,
    upgrade_pending: false,
    queue_count: 0,
    writes_paused: false,
  });
  vi.mocked(FleetService.getApiV1FleetDevices)
    .mockResolvedValueOnce({ devices: [], providers: [] })
    .mockImplementation(() => new Promise(() => {}));
  const view = mount(ArchiveMaintenance, { target: document.body });
  try {
    const button = (name: string) =>
      [...document.querySelectorAll("button")].find((b) => b.textContent?.trim() === name);
    await vi.waitFor(() => expect(button("Preview compaction")?.disabled).toBe(false));
    button("Preview compaction")?.click();
    await vi.waitFor(() => expect(button("Compact archive")).toBeDefined());
    button("Compact archive")?.click();
    expect(DataService.postApiV1DataMaintenanceCompact).toHaveBeenCalledOnce();
    expect(FleetService.getApiV1FleetDevices).toHaveBeenCalledOnce();
  } finally {
    await unmount(view);
  }
});
