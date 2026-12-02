import { afterEach, expect, it, vi } from "vite-plus/test";
import { sync } from "./sync.svelte.js";

afterEach(() => {
  sync.stopPolling();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

it("does not stack status polls while one response is slow", async () => {
  vi.useFakeTimers();
  vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  const load = vi.spyOn(sync, "loadStatus").mockReturnValue(pending);
  sync.startPolling();
  await vi.advanceTimersByTimeAsync(30_000);
  expect(load).toHaveBeenCalledTimes(1);
  release();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(load).toHaveBeenCalledTimes(2);
});
