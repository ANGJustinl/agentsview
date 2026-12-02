import { cleanup, fireEvent, render } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vite-plus/test";

import InstancePanel from "./InstancePanel.svelte";
import * as api from "../api/runtime.js";
import { settings } from "../stores/settings.svelte.js";
import { PERSONAL_PAGES } from "./pages.js";

const flash = vi.hoisted(() => vi.fn());
vi.mock("@kenn-io/kit-ui", async (importOriginal) => {
  const orig = await importOriginal<typeof import("@kenn-io/kit-ui")>();
  return { ...orig, showFlash: flash };
});

const label = (id: string) => PERSONAL_PAGES.find((page) => page.id === id)!.label;

type Policy = { pages: string[]; providers: string[] };

// GET answers with `reads` in turn (the last one repeats); PUT echoes the body
// unless `put` is given.
function serve(reads: Policy[], put?: (body: Policy) => Promise<unknown>) {
  const puts: Policy[] = [];
  let read = 0;
  const spy = vi.spyOn(api, "orvalFetch").mockImplementation((async (
    _path: string,
    init?: RequestInit,
  ) => {
    if (init?.method === "PUT") {
      const body = JSON.parse(init.body as string) as Policy;
      puts.push(body);
      return put ? put(body) : body;
    }
    return reads[Math.min(read++, reads.length - 1)];
  }) as typeof api.orvalFetch);
  return { spy, puts };
}

const SAVED: Policy = { pages: ["sessions"], providers: ["codex"] };

describe("InstancePanel", () => {
  beforeEach(() => {
    flash.mockClear();
    settings.readOnly = false;
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("shows only the page switches, not providers", async () => {
    serve([SAVED]);
    const { findByRole, getAllByRole, container } = render(InstancePanel);
    await findByRole("switch", { name: label("sessions") });
    expect(getAllByRole("switch")).toHaveLength(PERSONAL_PAGES.length);
    expect(container.querySelector('input[role="searchbox"]')).toBeNull();
  });

  it("shows Apply only after a change, and Discard restores the saved state", async () => {
    serve([SAVED]);
    const { findByRole, queryByRole, getByRole } = render(InstancePanel);
    const desk = await findByRole("switch", { name: label("desk") });
    expect(queryByRole("button", { name: "Apply" })).toBeNull();

    await fireEvent.click(desk);
    expect(getByRole("button", { name: "Apply" })).toBeTruthy();

    await fireEvent.click(getByRole("button", { name: "Discard changes" }));
    expect(queryByRole("button", { name: "Apply" })).toBeNull();
    expect((getByRole("switch", { name: label("desk") }) as HTMLInputElement).checked).toBe(false);
  });

  it("saves the edited pages with the server's current providers untouched", async () => {
    // The providers changed elsewhere (Session providers panel) after load.
    const { puts } = serve([SAVED, { pages: ["sessions"], providers: ["codex", "claude"] }]);
    const { findByRole, getByRole } = render(InstancePanel);
    await fireEvent.click(await findByRole("switch", { name: label("desk") }));
    await fireEvent.click(getByRole("button", { name: "Apply" }));
    await vi.waitFor(() => expect(puts).toHaveLength(1));
    const [body] = puts;
    expect(new Set(body?.pages)).toEqual(new Set(["sessions", "desk"]));
    expect(body?.providers).toEqual(["codex", "claude"]);
    await vi.waitFor(() =>
      expect(flash).toHaveBeenCalledWith(expect.any(String), { tone: "success" }),
    );
  });

  it("disables every switch when the instance is read-only", async () => {
    settings.readOnly = true;
    serve([SAVED]);
    const { findByRole, getAllByRole, container } = render(InstancePanel);
    await findByRole("switch", { name: label("sessions") });
    expect(container.textContent).toContain("read-only");
    for (const toggle of getAllByRole("switch")) {
      expect((toggle as HTMLInputElement).disabled).toBe(true);
    }
  });

  it("flashes a failed save and keeps the edit", async () => {
    serve([SAVED], () => Promise.reject(new Error("policy store is locked")));
    const { findByRole, getByRole } = render(InstancePanel);
    await fireEvent.click(await findByRole("switch", { name: label("desk") }));
    await fireEvent.click(getByRole("button", { name: "Apply" }));
    await vi.waitFor(() =>
      expect(flash).toHaveBeenCalledWith("policy store is locked", { tone: "danger" }),
    );
    expect(getByRole("button", { name: "Apply" })).toBeTruthy();
    expect((getByRole("switch", { name: label("desk") }) as HTMLInputElement).checked).toBe(true);
  });

  it("shows the load error with retry when the first read fails", async () => {
    vi.spyOn(api, "orvalFetch").mockRejectedValue(new Error("hub unreachable"));
    const { findByText, getByRole } = render(InstancePanel);
    expect(await findByText("hub unreachable")).toBeTruthy();
    expect(getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});
