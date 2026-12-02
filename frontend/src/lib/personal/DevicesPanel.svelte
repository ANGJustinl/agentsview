<script lang="ts">
  import { onMount } from "svelte";
  import {
    Button,
    Checkbox,
    Chip,
    EmptyState,
    StatusDot,
    Table,
    TextInput,
    showFlash,
  } from "@kenn-io/kit-ui";
  import { formatDateTime, m } from "../i18n/index.js";
  import { orvalFetch } from "../api/runtime.js";
  import {
    getApiV1FleetDevices,
    putApiV1FleetDevicesByIdCollection,
  } from "../api/generated/fleet/fleet.js";
  import type { FleetCollection, FleetDevice, FleetProvider } from "../api/generated/models/index.js";
  import { settings } from "../stores/settings.svelte.js";
  import { failureMessage } from "../utils/failure.js";
  import LoadError from "../components/shared/LoadError.svelte";
  import LoadingState from "../components/shared/LoadingState.svelte";
  import RefreshControl from "../components/shared/RefreshControl.svelte";
  import StateNotice from "../components/shared/StateNotice.svelte";

  type Batch = { id: string; version: string; devices: Record<string, string> };
  type Contact = { kind: "recent" | "stale" | "never"; at: number | null };
  type BatchTone = "success" | "danger" | "info" | "muted" | "neutral";

  const STALE_AFTER_MS = 30 * 60_000;
  const VERSION = /^v\d+\.\d+\.\d+$/;

  let devices = $state<FleetDevice[]>([]);
  let providers = $state<FleetProvider[]>([]);
  let editing = $state<string | null>(null);
  let batches = $state<Batch[]>([]);
  let chosen = $state<string[]>([]);
  let version = $state("");
  let loaded = $state(false);
  let loadError = $state("");
  let refreshing = $state(false);
  let busy = $state(false);
  let updatedAt = $state<number | null>(null);
  let controlWritable = $state<boolean | undefined>(undefined);
  const readOnly = $derived(!(controlWritable ?? !settings.readOnly));
  // Idempotency key for a queued update: reused when the same version and
  // devices are retried, so a lost response does not queue twice.
  let submission = "";

  const abort = new AbortController();
  const read = <T,>(path: string) => orvalFetch<T>("/api/v1/" + path, { signal: abort.signal });

  async function fleet() {
    const [rows, jobs] = await Promise.all([
      getApiV1FleetDevices({ signal: abort.signal }),
      read<{ batches: Batch[] }>("fleet/batches"),
    ]);
    devices = rows.devices ?? [];
    providers = rows.providers ?? [];
    controlWritable = rows.control_writable;
    batches = jobs.batches ?? [];
    const known = new Set(devices.map((device) => device.id));
    chosen = chosen.filter((id) => known.has(id));
    updatedAt = Date.now();
    loaded = true;
  }

  async function refresh() {
    if (refreshing) return;
    refreshing = true;
    try {
      await fleet();
      loadError = "";
    } catch (err) {
      if (!abort.signal.aborted) loadError = failureMessage(err);
    } finally {
      refreshing = false;
    }
  }

  onMount(() => {
    void refresh();
    return () => abort.abort();
  });

  function contactOf(device: FleetDevice): Contact {
    const last = Date.parse(device.last_seen_at);
    if (!Number.isFinite(last) || last <= 0) return { kind: "never", at: null };
    return { kind: Date.now() - last > STALE_AFTER_MS ? "stale" : "recent", at: last };
  }

  function contactLabel(contact: Contact) {
    if (contact.kind === "never") return m.personal_never();
    return contact.kind === "stale" ? m.personal_stale() : m.personal_recent();
  }

  function contactDot(contact: Contact) {
    if (contact.kind === "never") return "quiet" as const;
    return contact.kind === "stale" ? ("stale" as const) : ("working" as const);
  }

  function uptime(seconds: number) {
    const minutes = Math.max(0, Math.floor((Number(seconds) || 0) / 60));
    const days = Math.floor(minutes / 1440);
    const hours = Math.floor((minutes % 1440) / 60);
    if (days > 0) return m.personal_uptime_days({ days, hours });
    if (hours > 0) return m.personal_uptime_hours({ hours, minutes: minutes % 60 });
    return m.personal_uptime_minutes({ minutes });
  }

  function batchTone(status: string): BatchTone {
    const value = status.toLowerCase();
    if (/fail|error|reject|abort|cancel/.test(value)) return "danger";
    if (/done|success|succeed|complete|installed|applied/.test(value)) return "success";
    if (/progress|running|download|install|apply|updating/.test(value)) return "info";
    if (/pending|queued|wait|schedul/.test(value)) return "muted";
    return "neutral";
  }

  function updateStatus(status: string) {
    switch (status) {
      case "queued": return m.personal_fleet_queued();
      case "issued": return m.personal_fleet_issued();
      case "succeeded": return m.personal_fleet_updated();
      case "failed": return m.personal_fleet_failed();
      case "rolled_back": return m.personal_fleet_rolled_back();
      default: return status;
    }
  }

  function collectionStatus(device: FleetDevice) {
    if (device.sync_status === "syncing") return m.personal_fleet_collecting();
    if (device.sync_status === "unknown") return m.personal_fleet_sync_unknown();
    switch (device.last_sync_status) {
      case "succeeded": return m.personal_fleet_upload_ok();
      case "failed": return m.personal_fleet_failed();
      case "skipped": return m.personal_fleet_sync_skipped();
      default: return "—";
    }
  }

  function hubImportStatus(status: string) {
    switch (status) {
      case "accepted": return m.personal_fleet_import_accepted();
      case "processing": return m.personal_fleet_import_processing();
      case "queued": return m.personal_fleet_import_queued();
      case "awaiting_parent": return m.personal_fleet_import_awaiting_parent();
      case "retrying": return m.personal_fleet_import_retrying();
      case "failed": return m.personal_fleet_import_failed();
      case "indexed": return m.personal_fleet_import_indexed();
      default: return null;
    }
  }

  async function setCollection(device: FleetDevice, collection: FleetCollection) {
    if (busy || refreshing || readOnly) return;
    busy = true;
    try {
      await putApiV1FleetDevicesByIdCollection({ id: device.id }, collection, { signal: abort.signal });
      await refresh();
      showFlash(m.personal_fleet_saved(), { tone: "success" });
    } catch (err) {
      if (!abort.signal.aborted) showFlash(failureMessage(err), { tone: "danger" });
    } finally {
      busy = false;
    }
  }

  const deviceName = (id: string) => devices.find((device) => device.id === id)?.name ?? id;

  const allChosen = $derived(devices.length > 0 && chosen.length === devices.length);
  const someChosen = $derived(chosen.length > 0 && !allChosen);
  const versionValid = $derived(VERSION.test(version));
  const versionInvalid = $derived(version !== "" && !versionValid);
  const canAct = $derived(chosen.length > 0 && !busy && !readOnly);
  const recentBatches = $derived(batches.slice(-10).reverse());

  function choose(id: string, on: boolean) {
    const rest = chosen.filter((item) => item !== id);
    chosen = on ? [...rest, id] : rest;
  }

  function chooseAll(on: boolean) {
    chosen = on ? devices.map((device) => device.id) : [];
  }

  async function requestReport() {
    if (!canAct) return;
    busy = true;
    try {
      await orvalFetch("/api/v1/fleet/report-requests", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ devices: chosen }),
      });
      showFlash(m.personal_report_requested(), { tone: "success" });
      await refresh();
    } catch (err) {
      showFlash(failureMessage(err), { tone: "danger" });
    } finally {
      busy = false;
    }
  }

  async function queue() {
    if (!canAct || !versionValid) return;
    busy = true;
    const target = version;
    const key = JSON.stringify([target, [...chosen].sort()]);
    if (!submission.startsWith(key + "|")) submission = key + "|" + crypto.randomUUID();
    try {
      await orvalFetch("/api/v1/fleet/batches", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: submission.slice(key.length + 1), devices: chosen, version: target }),
      });
      chosen = [];
      submission = "";
      showFlash(m.personal_update_queued({ version: target }), { tone: "success" });
      await refresh();
    } catch (err) {
      showFlash(failureMessage(err), { tone: "danger" });
    } finally {
      busy = false;
    }
  }
</script>

<div class="devices-settings">
  {#if !loaded}
    {#if loadError}
      <LoadError message={loadError} onRetry={() => void refresh()} />
    {:else}
      <LoadingState label={m.personal_devices_loading()} />
    {/if}
  {:else}
    {#if loadError}
      <LoadError message={loadError} onRetry={() => void refresh()} />
    {/if}
    {#if readOnly}
      <StateNotice role="note" description={m.personal_read_only()} />
    {/if}

    <section class="group" aria-labelledby="fleet-devices-title">
      <div class="group-head">
        <h3 id="fleet-devices-title" class="group-title">{m.personal_devices_section()}</h3>
        <RefreshControl
          size="sm"
          lastUpdatedAt={updatedAt}
          busy={refreshing}
          onRefresh={() => void refresh()}
        />
      </div>

      {#if devices.length === 0}
        <EmptyState
          role="status"
          title={m.personal_devices_empty()}
          description={m.personal_devices_empty_hint()}
        />
      {:else}
        <Table
          ariaLabel={m.personal_devices_section()}
          unsorted
          scroll="page"
          stickyHeader={false}
          zebra={false}
        >
          {#snippet header()}
            <th scope="col" class="col-select">
              <Checkbox
                checked={allChosen}
                indeterminate={someChosen}
                disabled={busy}
                ariaLabel={m.personal_select_all()}
                onchange={chooseAll}
              />
            </th>
            <th scope="col">{m.personal_col_device()}</th>
            <th scope="col">{m.personal_col_version()}</th>
            <th scope="col">{m.personal_col_contact()}</th>
            <th scope="col">{m.personal_fleet_collection()}</th>
            <th scope="col">{m.personal_col_sync()}</th>
            <th scope="col" class="num">{m.personal_uptime()}</th>
          {/snippet}
          {#each devices as device (device.id)}
            {@const contact = contactOf(device)}
            {@const collection = device.collection}
            <tr>
              <td class="col-select">
                <Checkbox
                  checked={chosen.includes(device.id)}
                  disabled={busy}
                  ariaLabel={m.personal_select_device({ name: device.name })}
                  onchange={(on) => choose(device.id, on)}
                />
              </td>
              <td>
                <span class="device-cell">
                  <span class="device-name">{device.name}</span>
                  {#if device.report_requested_at}
                    <Chip size="xs" tone="info">{m.personal_waiting()}</Chip>
                  {/if}
                </span>
              </td>
              <td><span class="mono">{device.version}</span></td>
              <td>
                <span class="contact">
                  <StatusDot status={contactDot(contact)} label={contactLabel(contact)} />
                  <span>{contactLabel(contact)}</span>
                  {#if contact.at !== null}
                    <span class="muted">
                      {formatDateTime(contact.at, { dateStyle: "short", timeStyle: "short" })}
                    </span>
                  {/if}
                </span>
              </td>
              <td>
                {#if collection}
                  <div class="collection-cell">
                    <Button
                      size="sm"
                      ariaExpanded={editing === device.id}
                      onclick={() => (editing = editing === device.id ? null : device.id)}
                    >
                      {collection.enabled
                        ? m.personal_fleet_source_count({ count: device.policy?.providers.length ?? 0 })
                        : m.personal_fleet_paused()}
                    </Button>
                    <span class="muted">
                      {device.image_projection_upgrade
                        ? m.personal_fleet_image_upgrade()
                        : device.applied_policy && device.applied_policy === device.policy?.revision
                          ? m.personal_fleet_applied()
                          : m.personal_waiting()}
                    </span>
                  </div>
                {/if}
              </td>
              <td>
                <div class="collection-cell">
                  <span>{collectionStatus(device)}</span>
                  {#if device.last_sync_at}
                    <span class="muted">
                      {formatDateTime(device.last_sync_at, { dateStyle: "short", timeStyle: "short" })}
                    </span>
                  {/if}
                  {#each Object.entries(device.ingestion ?? {}) as [provider, entry] (provider)}
                    {@const status = hubImportStatus(entry.status)}
                    {#if status}
                      <span class="muted">{providers.find((item) => item.id === provider)?.name ?? provider} · {status}</span>
                    {/if}
                  {/each}
                </div>
              </td>
              <td class="num">{contact.at === null ? "—" : uptime(device.uptime_seconds)}</td>
            </tr>
            {#if editing === device.id && collection}
              <tr>
                <td colspan="7">
                  <div class="collection-settings">
                    <label class="provider-choice">
                      <Checkbox
                        checked={collection.enabled}
                        disabled={busy || refreshing || readOnly}
                        ariaLabel={m.personal_fleet_enable()}
                        onchange={(enabled) => setCollection(device, { ...collection, enabled })}
                      />
                      {m.personal_fleet_enable()}
                    </label>
                    {#if !device.managed_collection && contact.at !== null}
                      <p class="muted">{m.personal_fleet_upgrade_required()}</p>
                    {/if}
                    <div class="provider-grid">
                      {#each providers as provider (provider.id)}
                        {@const selected = collection.providers.includes(provider.id)}
                        {@const available = !device.managed_collection || device.supported_providers?.includes(provider.id)}
                        <label class="provider-choice">
                          <Checkbox
                            checked={selected}
                            ariaLabel={provider.name}
                            disabled={busy || refreshing || readOnly || !provider.remote || (!selected && (!provider.enabled || !available))}
                            onchange={(on) => setCollection(device, {
                              ...collection,
                              providers: on
                                ? [...collection.providers, provider.id]
                                : collection.providers.filter((id) => id !== provider.id),
                            })}
                          />
                          <span>
                            {provider.name}
                            {#if !provider.remote}
                              <small>{m.personal_fleet_local_only()}</small>
                            {:else if !provider.enabled}
                              <small>{m.personal_fleet_globally_disabled()}</small>
                            {:else if !available}
                              <small>{m.personal_fleet_worker_unsupported()}</small>
                            {/if}
                          </span>
                        </label>
                      {/each}
                    </div>
                  </div>
                </td>
              </tr>
            {/if}
          {/each}
        </Table>

        <div class="fleet-actions">
          <span class="selected-count" aria-live="polite">
            {m.personal_selected_count({ count: chosen.length })}
          </span>
          <Button disabled={!canAct} onclick={requestReport}>{m.personal_report()}</Button>
          <span class="divider" aria-hidden="true"></span>
          <label class="field-label" for="fleet-version">{m.personal_version()}</label>
          <TextInput
            id="fleet-version"
            class="version-input"
            size="md"
            bind:value={version}
            placeholder="v1.0.0"
            invalid={versionInvalid}
            disabled={readOnly}
            ariaDescribedby="fleet-version-hint"
          />
          <Button
            tone="info"
            surface="solid"
            disabled={!canAct || !versionValid}
            onclick={queue}
          >
            {m.personal_update()}
          </Button>
        </div>
        <p id="fleet-version-hint" class="hint" class:invalid={versionInvalid}>
          {m.personal_version_hint()}
        </p>
      {/if}
    </section>

    <section class="group" aria-labelledby="fleet-batches-title">
      <h3 id="fleet-batches-title" class="group-title">{m.personal_batches()}</h3>
      {#if recentBatches.length === 0}
        <p class="empty-note">{m.personal_batches_empty()}</p>
      {:else}
        <ul class="batch-list">
          {#each recentBatches as batch (batch.id)}
            <li class="batch-row">
              <div class="batch-head">
                <span class="batch-version mono">{batch.version}</span>
                <span class="batch-id mono" title={batch.id}>{batch.id}</span>
              </div>
              <div class="batch-devices">
                {#each Object.entries(batch.devices ?? {}) as [id, status] (id)}
                  <Chip size="xs" tone={batchTone(status)} title={status}>
                    {deviceName(id)} · {updateStatus(status)}
                  </Chip>
                {/each}
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}
</div>

<style>
  .devices-settings {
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

  .group + .group {
    padding-top: var(--space-5);
    border-top: 1px solid var(--border-muted);
  }

  .group-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
  }

  .group-title {
    margin: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--text-primary);
  }

  .col-select {
    width: 32px;
  }

  .num {
    text-align: end;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }

  .device-cell {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }

  .device-name {
    color: var(--text-primary);
    font-weight: 500;
  }

  .mono {
    font-family: var(--font-mono, monospace);
    font-size: 11px;
  }

  .contact {
    display: inline-flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }

  .muted {
    color: var(--text-muted);
  }

  .collection-cell,
  .collection-settings {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-2);
  }

  .collection-settings {
    padding: var(--space-3);
  }

  .collection-settings p {
    margin: 0;
  }

  .provider-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 13rem), 1fr));
    gap: var(--space-2) var(--space-4);
    width: 100%;
    max-height: 16rem;
    overflow: auto;
  }

  .provider-choice {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }

  .provider-choice small {
    display: block;
    color: var(--text-muted);
  }

  .fleet-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
  }

  .selected-count {
    margin-right: auto;
    font-size: 12px;
    color: var(--text-secondary);
    font-variant-numeric: tabular-nums;
  }

  .divider {
    align-self: stretch;
    width: 1px;
    margin-inline: var(--space-2);
    background: var(--border-muted);
  }

  .field-label {
    font-size: 12px;
    font-weight: 500;
    color: var(--text-secondary);
  }

  :global(.version-input.kit-text-input) {
    width: 9rem;
    font-family: var(--font-mono, monospace);
  }

  .hint {
    margin: 0;
    font-size: 11px;
    color: var(--text-muted);
    text-align: end;
  }

  .hint.invalid {
    color: var(--accent-red, #ef4444);
  }

  .empty-note {
    margin: 0;
    font-size: 12px;
    color: var(--text-muted);
  }

  .batch-list {
    display: flex;
    flex-direction: column;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .batch-row {
    display: grid;
    grid-template-columns: minmax(0, 12rem) minmax(0, 1fr);
    align-items: start;
    gap: 12px;
    padding: var(--space-3) 0;
    border-bottom: 1px solid var(--border-muted);
  }

  .batch-head {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }

  .batch-version {
    color: var(--text-primary);
    font-size: 12px;
    font-weight: 500;
  }

  .batch-id {
    overflow: hidden;
    color: var(--text-muted);
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .batch-devices {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }

  @media (max-width: 640px) {
    .batch-row {
      grid-template-columns: minmax(0, 1fr);
    }

    .selected-count {
      flex-basis: 100%;
    }

    .divider {
      display: none;
    }
  }
</style>
