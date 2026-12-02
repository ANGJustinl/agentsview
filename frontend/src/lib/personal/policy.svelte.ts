import { orvalFetch } from "../api/runtime.js";
import type { Route } from "../stores/router.svelte.js";

class PagePolicy {
  pages = $state<string[] | null>(null);
  providers = $state<string[]>([]);
  error = $state(false);
  private generation = 0;

  allows(route: Route) {
    return (
      route === "settings" ||
      this.pages?.includes(route === "token-usage" ? "usage" : route) === true
    );
  }

  async refresh(clear = false) {
    const generation = ++this.generation;
    if (clear) this.pages = null;
    try {
      const result = await orvalFetch<{ pages: string[]; providers: string[] }>(
        "/api/v1/personal/settings",
        {},
      );
      if (generation !== this.generation) return;
      this.pages = result.pages;
      this.providers = result.providers;
      this.error = false;
    } catch {
      if (generation !== this.generation) return;
      this.pages = null;
      this.providers = [];
      this.error = true;
    }
  }
}
export const pagePolicy = new PagePolicy();
