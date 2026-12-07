<script lang="ts">
  import AgentTokensPanel from "./AgentTokensPanel.svelte";
  import { onMount } from "svelte";
  import { Button, Toggle, showFlash } from "@kenn-io/kit-ui";
  import { m } from "../i18n/index.js";
  import { orvalFetch } from "../api/runtime.js";
  import { settings } from "../stores/settings.svelte.js";
  import { failureMessage } from "../utils/failure.js";
  import LoadError from "../components/shared/LoadError.svelte";
  import LoadingState from "../components/shared/LoadingState.svelte";
  import StateNotice from "../components/shared/StateNotice.svelte";
  import { PERSONAL_PAGES } from "./pages.js";
  import { PERSONAL_SETTINGS_CHANGED } from "./settingsApi.js";

  type Policy = { pages: string[]; providers: string[]; control_writable?: boolean };

  const PATH = "/api/v1/personal/settings";

  // Providers are managed by the upstream Session providers panel. The API
  // still takes both lists, so the server's provider list is sent back
  // unchanged and only the pages are edited here.
  let saved = $state<Policy | null>(null);
  let pages = $state<string[]>([]);
  let loadError = $state("");
  let saving = $state(false);

  const abort = new AbortController();

  function adopt(policy: Policy) {
    saved = { pages: [...policy.pages], providers: [...policy.providers], control_writable: policy.control_writable };
    pages = [...policy.pages];
  }

  async function load() {
    loadError = "";
    try {
      adopt(await orvalFetch<Policy>(PATH, { signal: abort.signal }));
    } catch (err) {
      if (!abort.signal.aborted) loadError = failureMessage(err);
    }
  }

  onMount(() => {
    void load();
    return () => abort.abort();
  });

  function sameSet(a: readonly string[], b: readonly string[]) {
    const left = new Set(a);
    const right = new Set(b);
    return left.size === right.size && [...right].every((id) => left.has(id));
  }

  function withChoice(list: readonly string[], id: string, on: boolean) {
    const rest = list.filter((item) => item !== id);
    return on ? [...rest, id] : rest;
  }

  const dirty = $derived(saved !== null && !sameSet(pages, saved.pages));
  const readOnly = $derived(!(saved?.control_writable ?? !settings.readOnly));
  const locked = $derived(saving || readOnly);

  async function apply() {
    if (!dirty || locked || !saved) return;
    saving = true;
    try {
      // Re-read the providers first, so a change made in the Session
      // providers panel since this panel loaded is not overwritten.
      const current = await orvalFetch<Policy>(PATH, { signal: abort.signal });
      const next: Policy = { pages: [...pages], providers: [...current.providers] };
      const result = await orvalFetch<Policy | undefined>(PATH, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(next),
      });
      adopt(
        result && Array.isArray(result.pages) && Array.isArray(result.providers) ? result : next,
      );
      window.dispatchEvent(new Event(PERSONAL_SETTINGS_CHANGED));
      showFlash(m.personal_saved(), { tone: "success" });
    } catch (err) {
      // Keep the edits so the user can save again.
      showFlash(failureMessage(err), { tone: "danger" });
    } finally {
      saving = false;
    }
  }

  function discard() {
    if (saved) pages = [...saved.pages];
  }
</script>

<div class="instance-settings">
  {#if saved === null}
    {#if loadError}
      <LoadError message={loadError} onRetry={() => void load()} />
    {:else}
      <LoadingState label={m.personal_loading()} />
    {/if}
  {:else}
    {#if readOnly}
      <StateNotice role="note" description={m.personal_read_only()} />
    {/if}

    <AgentTokensPanel />
    <section class="group" aria-labelledby="personal-pages-title">
      <h3 id="personal-pages-title" class="group-title">{m.personal_pages()}</h3>
      <div class="page-grid">
        {#each PERSONAL_PAGES as page (page.id)}
          <div class="page-row">
            <span class="page-name">{page.label}</span>
            <Toggle
              checked={pages.includes(page.id)}
              disabled={locked}
              ariaLabel={page.label}
              onchange={(on) => (pages = withChoice(pages, page.id, on))}
            />
          </div>
        {/each}
      </div>
    </section>

    {#if dirty}
      <div class="save-row">
        <Button
          tone="info"
          surface="solid"
          disabled={locked}
          busy={saving}
          busyLabel={m.personal_saving()}
          onclick={apply}
        >
          {m.personal_apply()}
        </Button>
        <Button disabled={saving} onclick={discard}>{m.personal_discard()}</Button>
      </div>
    {/if}
  {/if}
</div>

<style>
  .instance-settings {
    display: flex;
    flex-direction: column;
    gap: var(--space-6);
  }

  .group {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
    margin: 0;
  }

  .group-title {
    margin: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  /* AgentDirSettings' provider rows, laid out in columns. */
  .page-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
    column-gap: var(--space-6);
  }

  .page-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    min-width: 0;
    padding: var(--space-3) 0;
    border-bottom: 1px solid var(--border-muted);
  }

  .page-name {
    min-width: 0;
    color: var(--text-primary);
    font-size: 12px;
    font-weight: 500;
    line-height: 20px;
    overflow-wrap: anywhere;
  }

  .save-row {
    display: flex;
    gap: var(--space-3);
  }
</style>
