import { mount, tick, unmount } from "svelte";
import { afterEach, expect, it, vi } from "vite-plus/test";
import DeskPage from "./DeskPage.svelte";
import { router } from "../../stores/router.svelte.js";
import { ui } from "../../stores/ui.svelte.js";
import * as api from "../../api/runtime.js";

afterEach(() => {
  vi.restoreAllMocks();
  router.navigate("sessions");
  document.body.replaceChildren();
});

it("reuses A's verified window after B without fetching usage or timing", async () => {
  const reads: string[] = [];
  vi.spyOn(api, "orvalFetch").mockImplementation(async (path: string) => {
    reads.push(path);
    if (path.includes("/messages?")) {
      const session = path.split("/")[4]!;
      return {
        transcript_revision: "1",
        messages: [
          {
            ...transcriptMessage(0, "assistant", "verified " + session),
            id: session === "A" ? 101 : 102,
            session_id: session,
          },
        ],
      };
    }
    return { transcript_revision: "1" };
  });
  router.navigate("desk", { session: "A" });
  const view = mount(DeskPage, { target: document.body });
  try {
    const visible = (session: string) =>
      vi.waitFor(() => expect(document.body.textContent).toContain("verified " + session));
    await visible("A");
    router.navigate("desk", { session: "B" });
    await tick();
    await visible("B");
    router.navigate("desk", { session: "A" });
    await tick();
    await visible("A");
    expect(reads.filter((url) => url.includes("/A/messages?"))).toHaveLength(1);
    expect(reads.filter((url) => /usage|timing/.test(url))).toEqual([]);
  } finally {
    await unmount(view);
  }
});

const hour = 60 * 60 * 1000;
const sessions = [
  {
    id: "A",
    display_name: "Alpha",
    project: "p1",
    agent: "claude",
    machine: "m1",
    message_count: 3,
    started_at: new Date(Date.now() - 1 * hour).toISOString(),
  },
  {
    id: "B",
    display_name: "Beta",
    project: "p2",
    agent: "codex",
    machine: "m2",
    message_count: 3,
    started_at: new Date(Date.now() - 2 * hour).toISOString(),
  },
  {
    id: "C",
    display_name: "Gamma",
    project: "p2",
    agent: "codex",
    machine: "m2",
    message_count: 3,
    started_at: new Date(Date.now() - 3 * hour).toISOString(),
  },
];
type Messages = (qs: URLSearchParams) => unknown[];
// Answers the desk's three levels: provider counts, one provider's projects, one project's sessions.
function serve(devices: unknown[] = [], messages: Messages = () => []) {
  const reads: string[] = [];
  vi.spyOn(api, "orvalFetch").mockImplementation(async (path: string) => {
    reads.push(path);
    const qs = new URLSearchParams(path.split("?")[1] ?? "");
    if (path.includes("/fleet/devices")) return { devices };
    if (path.includes("/desk/facets")) {
      const agent = qs.get("agent");
      const pool = agent ? sessions.filter((s) => s.agent === agent) : sessions;
      const count = (key: "agent" | "machine" | "project") =>
        [...new Set(pool.map((s) => s[key]))].map((name) => ({
          name,
          session_count: pool.filter((s) => s[key] === name).length,
        }));
      return {
        agents: count("agent"),
        machines: count("machine"),
        projects: agent ? count("project") : [],
      };
    }
    if (path.includes("/messages?")) return { transcript_revision: "1", messages: messages(qs) };
    if (path.includes("/sessions?") && !qs.get("agent")) return { sessions };
    if (path.includes("/sessions?"))
      return {
        sessions: sessions.filter(
          (s) => s.agent === qs.get("agent") && s.project === qs.get("project"),
        ),
      };
    const detail = path.match(/\/sessions\/([^/?]+)$/);
    if (detail)
      return {
        ...sessions.find((s) => s.id === decodeURIComponent(detail[1]!)),
        transcript_revision: "1",
      };
    return { transcript_revision: "1" };
  });
  return reads;
}
// The pinned "Recent" section opens on its own preference, so only the provider tree counts here.
const openSummaries = () =>
  [...document.querySelectorAll("nav.desk-nav details")]
    .filter((d) => (d as HTMLDetailsElement).open && !d.closest(".recent"))
    .map((d) => d.querySelector("summary")!.textContent ?? "");

it("expands only the selected session's provider and project", async () => {
  const reads = serve();
  router.navigate("desk", { session: "B" });
  const view = mount(DeskPage, { target: document.body });
  try {
    await vi.waitFor(() =>
      expect(document.querySelector("nav.desk-nav")!.textContent).toContain("Gamma"),
    );
    const open = openSummaries();
    expect(open).toHaveLength(2);
    expect(open[1]).toContain("p2");
    // Collapsed providers fetch nothing, so Claude's session never loads.
    const tree = [...document.querySelectorAll("nav.desk-nav .tree details")]
      .filter((d) => !d.closest(".recent"))
      .map((d) => d.textContent)
      .join(" ");
    expect(tree).not.toContain("Alpha");
    expect(reads.filter((url) => url.includes("agent=claude"))).toEqual([]);
  } finally {
    await unmount(view);
  }
});

it("marks a project whose device has not synced for over an hour", async () => {
  serve([
    {
      id: "d1",
      name: "m1",
      machine_ids: [],
      last_seen_at: new Date(Date.now() - 3 * hour - 60_000).toISOString(),
      sync_status: "ok",
      uptime_seconds: 0,
      version: "",
    },
    {
      id: "d2",
      name: "m2",
      machine_ids: [],
      last_seen_at: new Date().toISOString(),
      sync_status: "ok",
      uptime_seconds: 0,
      version: "",
    },
  ]);
  router.navigate("desk", { session: "A" });
  const view = mount(DeskPage, { target: document.body });
  try {
    await vi.waitFor(() =>
      expect(document.querySelectorAll("nav.desk-nav .stale")).toHaveLength(1),
    );
    const stale = document.querySelector("nav.desk-nav .stale")!;
    expect(stale.closest("summary")!.textContent).toContain("p1");
    expect(stale.textContent).toContain("3");
  } finally {
    await unmount(view);
  }
});

it("sends the last sidebar entry to the instance settings panel", async () => {
  serve();
  router.navigate("desk");
  const view = mount(DeskPage, { target: document.body });
  try {
    const enable = await vi.waitFor(() => {
      const found = document.querySelector<HTMLButtonElement>("nav.desk-nav .enable");
      expect(found).not.toBeNull();
      return found!;
    });
    enable.click();
    await tick();
    expect(router.params.panel).toBe("personal");
  } finally {
    await unmount(view);
  }
});

it("opens at the latest messages and prepends older ones above them", async () => {
  const message = (ordinal: number) => ({
    id: ordinal,
    ordinal,
    session_id: "A",
    role: "user",
    content: "msg " + ordinal,
    content_length: 6,
    timestamp: new Date(Date.now() - (100 - ordinal) * 60_000).toISOString(),
    has_tool_use: false,
    has_thinking: false,
    is_system: false,
    thinking_text: "",
    model: "",
    tool_calls: [],
  });
  const range = (from: number, to: number) =>
    Array.from({ length: to - from + 1 }, (_, i) => message(from + i));
  const reads = serve([], (qs) =>
    qs.get("from") === "49" ? range(0, 49).reverse() : range(50, 79).reverse(),
  );
  router.navigate("desk", { session: "A" });
  const view = mount(DeskPage, { target: document.body });
  try {
    await vi.waitFor(() =>
      expect(document.querySelector("section")!.textContent).toContain("msg 10"),
    );
    const text = document.querySelector("section")!.textContent!;
    expect(text.indexOf("msg 10")).toBeLessThan(text.indexOf("msg 60"));
    const pages = reads.filter((url) => url.includes("/messages?"));
    expect(pages[0]).toContain("direction=desc");
    expect(pages[1]).toContain("from=49");
    // History starts at ordinal 0, so paging stops there.
    expect(pages).toHaveLength(2);
  } finally {
    await unmount(view);
  }
});

function transcriptMessage(ordinal: number, role: string, content: string) {
  return {
    id: ordinal + 1000,
    ordinal,
    session_id: "B",
    role,
    content,
    content_length: content.length,
    timestamp: new Date(Date.UTC(2026, 0, 1, 0, 0, ordinal)).toISOString(),
    has_thinking: false,
    has_tool_use: false,
    is_system: false,
    thinking_text: "",
    model: "",
  };
}

it("keeps the goal in its own turn and displays questions between step groups", async () => {
  const previousMode = ui.transcriptMode;
  const previousOutside = ui.questionsOutsideSteps;
  ui.setTranscriptMode("normal");
  ui.questionsOutsideSteps = true;
  const goal =
    '<codex_internal_context source="user_goal">\nUser set the goal: "Finish the draft".\nUser set goal status: "active".\n</codex_internal_context>';
  const question = {
    ...transcriptMessage(4, "assistant", "[request_user_input]"),
    has_tool_use: true,
    tool_calls: [
      {
        call_index: 0,
        tool_name: "request_user_input",
        category: "Other",
        input_json:
          '{"questions":[{"id":"scope","header":"Scope","question":"How much detail?","options":[{"label":"Short (Recommended)","description":"One paragraph"},{"label":"Long","description":"Every step"}]}]}',
        result_content: '{"answers":{"scope":{"answers":["Short"]}}}',
      },
    ],
  };
  serve([], () => [
    transcriptMessage(0, "user", "Earlier prompt"),
    transcriptMessage(1, "assistant", "Earlier reply"),
    transcriptMessage(2, "user", goal),
    transcriptMessage(3, "assistant", "Before asking"),
    question,
    transcriptMessage(5, "assistant", "After asking"),
    transcriptMessage(6, "assistant", "Draft complete"),
  ]);
  router.navigate("desk", { session: "B" });
  const view = mount(DeskPage, { target: document.body });
  try {
    const card = await vi.waitFor(() => {
      const element = document.querySelector('[aria-label="Asked you"]');
      expect(element).not.toBeNull();
      return element!;
    });
    const turns = document.querySelectorAll(".feed > .turn");
    expect(turns).toHaveLength(2);
    expect(turns[0]!.textContent).toContain("Earlier reply");
    expect(turns[1]!.querySelector('[data-ordinal="2"]')!.textContent).toContain(
      "Finish the draft",
    );
    expect(turns[1]!.querySelector('[data-ordinal="2"]')!.textContent).toContain("In progress");
    expect(card.closest(".steps")).toBeNull();
    expect(card.previousElementSibling!.classList.contains("steps")).toBe(true);
    expect(card.nextElementSibling!.classList.contains("steps")).toBe(true);
    expect(card.querySelector("li.picked")!.textContent).toContain("Short");
    expect(card.textContent).toContain("Recommended");

    ui.toggleQuestionsOutsideSteps();
    await tick();
    expect(document.querySelector(".steps [aria-label='Asked you']")).not.toBeNull();
    expect(turns[1]!.querySelectorAll(".steps")).toHaveLength(1);

    ui.setTranscriptMode("focused");
    await tick();
    expect(turns[1]!.querySelectorAll(".steps")).toHaveLength(0);
    expect(turns[1]!.querySelector('[aria-label="Asked you"]')).not.toBeNull();
    expect(turns[1]!.textContent).toContain("Draft complete");
  } finally {
    await unmount(view);
    ui.questionsOutsideSteps = previousOutside;
    ui.setTranscriptMode(previousMode);
  }
});

it("fetches a transcript image only on click and restores its placeholder on return", async () => {
  const filename = "b1ff9c8ea3a780bad09b346c423d2d0e46815926879b18e841d928376a946640.png";
  const image = `![sample.png](asset://${filename} "agentsview:click-to-load")`;
  serve([], () => [transcriptMessage(0, "user", image)]);
  const fetchAsset = vi
    .fn()
    .mockResolvedValueOnce(new Response("missing", { status: 404 }))
    .mockResolvedValueOnce(new Response("image", { headers: { "Content-Type": "image/png" } }));
  const revokeObjectURL = vi.fn();
  vi.stubGlobal("fetch", fetchAsset);
  vi.stubGlobal(
    "URL",
    class extends URL {
      static override createObjectURL = () => "blob:desk-image";
      static override revokeObjectURL = revokeObjectURL;
    },
  );
  router.navigate("desk", { session: "B" });
  const view = mount(DeskPage, { target: document.body });
  try {
    const placeholder = () =>
      document.querySelector<HTMLButtonElement>(".feed button[data-asset-image]");
    await vi.waitFor(() => expect(placeholder()?.textContent).toContain("Load image"));
    expect(fetchAsset).not.toHaveBeenCalled();
    placeholder()!.click();
    await vi.waitFor(() => expect(placeholder()?.textContent).toContain("Image unavailable"));
    placeholder()!.click();
    await vi.waitFor(() =>
      expect(document.querySelector('.feed img[alt="sample.png"]')?.getAttribute("src")).toBe(
        "blob:desk-image",
      ),
    );
    expect(fetchAsset).toHaveBeenNthCalledWith(
      2,
      "/api/v1/assets/" + filename,
      expect.objectContaining({ cache: "no-store" }),
    );

    router.navigate("desk", { session: "A" });
    await vi.waitFor(() => expect(placeholder()?.textContent).toContain("Load image"));
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:desk-image");
    router.navigate("desk", { session: "B" });
    await vi.waitFor(() => expect(placeholder()?.textContent).toContain("Load image"));
    expect(fetchAsset).toHaveBeenCalledTimes(2);
  } finally {
    await unmount(view);
    vi.unstubAllGlobals();
  }
});

it("renders status-only records and loads the assistant's original image on demand", async () => {
  const text =
    '<codex_internal_context source="user_goal">\nUser set goal status: "paused".\n</codex_internal_context>\n\n' +
    '\\<codex_internal_context source="user_goal">\\\nUser set goal status: "active".\\\n\\</codex_internal_context>\nContinue here';
  const href = "/api/v1/sessions/B/messages/1/images/0";
  serve([], () => [
    transcriptMessage(0, "user", text),
    transcriptMessage(1, "assistant", "[Map overview](" + href + ")"),
  ]);
  const previousToken = api.getAuthToken();
  api.setAuthToken("reader-fixture");
  const fetchImage = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ code: "device_not_enrolled" }, { status: 404 }))
    .mockResolvedValueOnce(Response.json({ code: "device_offline" }, { status: 503 }))
    .mockResolvedValueOnce(Response.json({ code: "image_not_found" }, { status: 404 }))
    .mockResolvedValueOnce(new Response("pixels", { headers: { "Content-Type": "image/png" } }));
  vi.stubGlobal("fetch", fetchImage);
  const revoke = vi.fn();
  vi.stubGlobal(
    "URL",
    class extends URL {
      static override createObjectURL = () => "blob:original-map";
      static override revokeObjectURL = revoke;
    },
  );
  router.navigate("desk", { session: "B" });
  const view = mount(DeskPage, { target: document.body });
  const placeholder = () =>
    document.querySelector<HTMLButtonElement>(".feed button[data-session-image]");
  try {
    await vi.waitFor(() =>
      expect(placeholder()?.textContent).toContain("Load image · Map overview · m2"),
    );
    expect([...document.querySelectorAll(".feed .goal .status")].map((s) => s.textContent)).toEqual(
      ["Paused", "In progress"],
    );
    expect(document.querySelector(".feed")?.textContent).toContain("Continue here");
    expect(document.querySelector(".feed")?.textContent).not.toContain("codex_internal_context");
    expect(document.querySelector(".feed img")).toBeNull();
    expect(fetchImage).not.toHaveBeenCalled();
    for (const label of ["not set up", "offline", "no longer exists"]) {
      placeholder()!.click();
      await vi.waitFor(() => expect(placeholder()?.textContent).toContain(label));
    }
    placeholder()!.click();
    await vi.waitFor(() =>
      expect(document.querySelector('.feed img[alt="Map overview"]')?.getAttribute("src")).toBe(
        "blob:original-map",
      ),
    );
    expect(fetchImage).toHaveBeenCalledTimes(4);
    const [url, options] = fetchImage.mock.calls[0]!;
    expect(url).toBe(href);
    expect(options?.cache).toBe("no-store");
    expect(new Headers(options?.headers).get("Authorization")).toBe("Bearer reader-fixture");
    router.navigate("desk", { session: "A" });
    await vi.waitFor(() => expect(revoke).toHaveBeenCalledWith("blob:original-map"));
    router.navigate("desk", { session: "B" });
    await vi.waitFor(() => expect(placeholder()?.hidden).toBe(false));
    expect(fetchImage).toHaveBeenCalledTimes(4);
  } finally {
    await unmount(view);
    api.setAuthToken(previousToken);
    vi.unstubAllGlobals();
  }
});
