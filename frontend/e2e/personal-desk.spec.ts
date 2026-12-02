import { expect, test } from "@playwright/test";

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
