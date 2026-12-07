import { expect, test } from "@playwright/test";

for (const width of [1440, 390]) {
  test(`desk guidance keeps the transcript in view at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 800 });
    const session = { id: "layout-session", display_name: "Reader example", agent: "codex",
      project: "Reader", machine: "fixture", started_at: "2026-01-01T12:00:00Z", message_count: 1, transcript_revision: "r1" };
    const target = { session_id: session.id, device_id: session.machine, provider: session.agent, project: session.project };
    const run = { id: "layout-run", state: "succeeded", prompt: "Show progress", actor: "operator",
      events: [{ sequence: 1, state: "succeeded", at: "2026-01-01T12:00:00Z" }], message_ordinal: 0 };
    const receipt = { id: "layout-receipt", kind: "guidance", target, run_id: run.id, run_state: run.state, message_ordinal: 0,
      created_at: "2026-01-01T12:00:00Z", pending: false, wrist: { status: "applied", short_code: "ABC123", reply: "Show progress" } };
    await page.route("**/api/v1/personal/settings", route => route.fulfill({ json: { pages: ["desk"], providers: ["codex"] } }));
    await page.route("**/api/v1/control/attention?**", route => {
      const id = new URL(route.request().url()).searchParams.get("id");
      const question = { ...receipt, kind: "question", id: "layout-question", wrist: undefined, pending: true, can_decide: true,
        approval_id: "layout-approval", question: { question: "What next?", options: [{ label: "Review changes" }] } };
      return route.fulfill({ json: { items: id ? [id === receipt.id ? receipt : question] : [], cursor: 1 } });
    });
    await page.route("**/api/v1/sessions**", route => {
      const path = new URL(route.request().url()).pathname;
      if (path.endsWith("/control")) return route.fulfill({ json: { targets: [{ ...target, online: true }], runs: [run], approvals: [], wrist_enabled: true } });
      if (path.endsWith("/messages")) return route.fulfill({ json: { transcript_revision: "r1",
        messages: [{ id: 1, session_id: session.id, ordinal: 0, role: "assistant", content: "The response is here.", content_length: 21, timestamp: receipt.created_at }] } });
      return route.fulfill({ json: path.endsWith("/sessions") ? { sessions: [session] } : session });
    });

    const link = "/desk?session=" + session.id + "&attention=";
    await page.goto(link + receipt.id);
    const pane = page.locator(".pane");
    const response = pane.getByText("The response is here.", { exact: true });
    await expect(response).toBeInViewport();
    const jump = page.getByRole("button", { name: "Open this turn in the transcript" });
    await expect(jump).toHaveCount(1);
    const fold = pane.locator(".event-strip details");
    await expect(fold).not.toHaveAttribute("open", "");
    const geometry = await pane.evaluate(el => ({
      inset: el.querySelector(".feed .turn")!.getBoundingClientRect().top - el.getBoundingClientRect().top,
      overflow: el.scrollWidth - el.clientWidth,
    }));
    expect(geometry.inset).toBeLessThan(175);
    expect(geometry.overflow).toBeLessThanOrEqual(1);
    await fold.locator("summary").click();
    await expect(fold.getByText(receipt.wrist.reply, { exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Run progress", exact: true }).click();
    await expect(page.getByRole("dialog")).toBeVisible();
    await expect(page.getByRole("dialog").getByRole("button", { name: "Open this turn in the transcript" })).toHaveCount(0);
    await page.keyboard.press("Escape");
    await jump.click();
    await expect(page).toHaveURL(/msg=0/);

    await page.goto(link + "layout-question");
    await expect(pane.getByRole("button", { name: "Review changes" })).toBeInViewport();
    await expect(pane.locator(".event-strip details")).toHaveAttribute("open", "");
  });
}

for (const width of [1440, 390]) {
  test(`personal reader at ${width}px defers metrics and reuses a visited window`, async ({
    page,
  }) => {
    const requests: string[] = [];
    await page.setViewportSize({ width, height: 800 });
    await page.route("**/api/v1/personal/settings", (route) =>
      route.fulfill({ json: { pages: ["desk"], providers: [] } }),
    );
    await page.route("**/api/v1/sessions**", (route) => {
      const path = new URL(route.request().url()).pathname;
      requests.push(path);
      if (path.endsWith("/sessions"))
        return route.fulfill({
          json: {
            sessions: ["alpha", "beta"].map((id) => ({
              id,
              project: id,
              display_name: id,
              machine: "Fixture",
            })),
          },
        });
      const id = path.split("/")[4];
      if (path.endsWith("/messages"))
        return route.fulfill({
          json: {
            messages: [{ ordinal: 0, role: "assistant", content: "verified " + id }],
            transcript_revision: "1",
          },
        });
      return route.fulfill({ json: { id, transcript_revision: "1" } });
    });
    await page.goto("/desk?session=alpha");
    await expect(page.getByText("verified alpha", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: /beta.*Fixture/ }).click();
    await expect(page.getByText("verified beta", { exact: true })).toBeVisible();
    await page.getByRole("button", { name: /alpha.*Fixture/ }).click();
    await expect(page.getByText("verified alpha", { exact: true })).toBeVisible();
    expect(requests.filter((path) => path.endsWith("/alpha/messages"))).toHaveLength(1);
    expect(requests.filter((path) => /\/(usage|timing)$/.test(path))).toEqual([]);
  });
}
