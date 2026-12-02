import { cleanup, fireEvent, render } from "@testing-library/svelte";
import { tick } from "svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import DevicesPanel from "./DevicesPanel.svelte";
import * as api from "../api/runtime.js";
import { settings } from "../stores/settings.svelte.js";

const DEVICE = {
  id: "d1",
  name: "laptop",
  version: "v0.47.0",
  last_seen_at: new Date().toISOString(),
  sync_status: "ok",
  uptime_seconds: 3 * 3600 + 5 * 60,
  collection: { enabled: false, providers: ["codex"] },
  policy: { revision: "saved", providers: [] },
  applied_policy: "previous",
  managed_collection: true,
  supported_providers: ["codex"],
};

function serve(devices: unknown[]) {
  return vi.spyOn(api, "orvalFetch").mockImplementation((async (path: string) => {
    if (path.endsWith("fleet/devices"))
      return {
        devices,
        providers: [
          { id: "codex", name: "Codex", remote: true, enabled: true },
          { id: "cursor-ide", name: "Cursor IDE", remote: false, enabled: true },
        ],
      };
    if (path.endsWith("fleet/batches")) return { batches: [] };
    return {};
  }) as typeof api.orvalFetch);
}

describe("DevicesPanel", () => {
  beforeEach(() => {
    settings.readOnly = false;
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("shows the empty state when no device has checked in", async () => {
    serve([]);
    const { findByText } = render(DevicesPanel);
    expect(await findByText("No devices yet")).toBeTruthy();
  });

  it("enables Queue update only for a selected device and a valid version", async () => {
    serve([DEVICE]);
    const { findByRole, getByRole, container } = render(DevicesPanel);
    const pick = await findByRole("checkbox", { name: "Select laptop" });
    const queue = () => getByRole("button", { name: "Queue update" }) as HTMLButtonElement;
    const input = container.querySelector<HTMLInputElement>("#fleet-version")!;

    expect(container.textContent).toContain("3h 5m");
    expect(queue().disabled).toBe(true);

    await fireEvent.click(pick);
    await fireEvent.input(input, { target: { value: "1.2" } });
    await tick();
    expect(queue().disabled).toBe(true);
    expect(container.querySelector(".hint.invalid")).not.toBeNull();

    await fireEvent.input(input, { target: { value: "v1.2.3" } });
    await tick();
    expect(queue().disabled).toBe(false);
    expect(container.querySelector(".hint.invalid")).toBeNull();
  });

  it("keeps selected providers when enabling a paused device", async () => {
    const apiCall = serve([DEVICE]);
    const { findByRole, getByRole, getByText } = render(DevicesPanel);
    await fireEvent.click(await findByRole("button", { name: "Paused" }));
    expect(getByText("Awaiting next check-in")).toBeTruthy();
    expect((getByRole("checkbox", { name: "Cursor IDE" }) as HTMLInputElement).disabled).toBe(true);
    await fireEvent.click(getByRole("checkbox", { name: "Enable collection" }));
    expect(apiCall).toHaveBeenCalledWith(
      "/api/v1/fleet/devices/d1/collection",
      expect.objectContaining({
        method: "PUT",
        body: JSON.stringify({ enabled: true, providers: ["codex"] }),
      }),
    );
  });
});
