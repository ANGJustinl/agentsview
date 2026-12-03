<script lang="ts">
  import { Button, Modal } from "@kenn-io/kit-ui";
  import { onMount } from "svelte";
  import { DataService, FleetService } from "../../api/generated/index.js";
  import type {
    FleetDevice, MaintenanceJob, MaintenanceOverview,
  } from "../../api/generated/index.js";
  import { ApiError, getServerUrl, SERVER_URL_CHANGE_EVENT } from "../../api/runtime.js";
  import { formatDateTime, getLocale, m } from "../../i18n/index.js";

  let target = $state("");
  let overview = $state<MaintenanceOverview>();
  let job = $state<MaintenanceJob>();
  let devices = $state<FleetDevice[]>([]);
  let busy = $state(false);
  let error = $state("");
  let confirming = $state(false);
  let keepBackup = $state(false);
  let requestId = "";
  let scope = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;

  function size(bytes: number): string {
    if (bytes === 0) return "0 B";
    const [unit, factor] = bytes >= 2 ** 30 ? ["GiB", 2 ** 30] as const :
      bytes >= 2 ** 20 ? ["MiB", 2 ** 20] as const :
      bytes >= 2 ** 10 ? ["KiB", 2 ** 10] as const : ["B", 1] as const;
    return new Intl.NumberFormat(getLocale(), { maximumFractionDigits: 2 }).format(bytes / factor) + " " + unit;
  }

  function label(code: string | undefined): string {
    switch (code) {
      case "running": return m.maintenance_running();
      case "succeeded": case "indexed": return m.maintenance_succeeded();
      case "failed": return m.maintenance_failed();
      case "interrupted": return m.maintenance_interrupted();
      case "pruning": return m.maintenance_pruning();
      case "paused": return m.maintenance_paused();
      case "building": return m.maintenance_building();
      case "verifying": case "checking": return m.maintenance_verifying();
      case "staging": return m.maintenance_staging();
      case "resumed": return m.maintenance_writable();
      case "syncing": return m.personal_fleet_collecting();
      case "accepted": return m.personal_fleet_import_accepted();
      case "processing": return m.personal_fleet_import_processing();
      case "queued": return m.personal_fleet_import_queued();
      case "awaiting_parent": return m.personal_fleet_import_awaiting_parent();
      case "retrying": return m.personal_fleet_import_retrying();
      default: return code || "—";
    }
  }

  function problem(err: unknown): string {
    if (err instanceof ApiError) {
      switch (err.status) {
        case 403: return m.maintenance_admin();
        case 409: return m.maintenance_conflict();
        case 507: return m.maintenance_no_space();
      }
    }
    return m.maintenance_request_failed();
  }

  function watch(signal: AbortSignal) {
    clearTimeout(timer);
    const id = job?.id;
    if (!id || job?.status !== "running" || signal.aborted) return;
    timer = setTimeout(async () => {
      try {
        const next = await DataService.getApiV1DataMaintenanceJobsById({ id }, { signal });
        if (signal.aborted) return;
        job = next;
        error = "";
        if (next.status !== "running") {
          await refresh(false);
          return;
        }
      } catch (err) {
        if (signal.aborted) return;
        error = problem(err);
      }
      watch(signal);
    }, 2000);
  }

  async function refresh(scan: boolean, confirm = false) {
    const { signal } = scope;
    busy = true;
    error = "";
    try {
      const result = await DataService.getApiV1DataMaintenance({ scan }, { signal });
      if (signal.aborted) return;
      overview = result;
      job = result.job;
      watch(signal);
      if (confirm) {
        if (!running && canStart) confirming = true;
        return;
      }
      const fleet = await FleetService.getApiV1FleetDevices({ signal });
      if (!signal.aborted) devices = fleet.devices ?? [];
    } catch (err) {
      if (!signal.aborted) error = problem(err);
    } finally {
      if (!signal.aborted) busy = false;
    }
  }

  async function begin() {
    if (busy || !canStart || running) return;
    const { signal } = scope;
    busy = true;
    confirming = false;
    error = "";
    requestId ||= crypto.randomUUID();
    try {
      const result = await DataService.postApiV1DataMaintenanceCompact({
        request_id: requestId,
        keep_backup: keepBackup,
      }, { signal });
      if (signal.aborted) return;
      job = result;
      requestId = "";
      watch(signal);
    } catch (err) {
      if (signal.aborted) return;
      if (err instanceof ApiError && err.status === 409) await refresh(false);
      error = problem(err);
    } finally {
      if (!signal.aborted) busy = false;
    }
  }

  onMount(() => {
    function connect() {
      scope.abort();
      clearTimeout(timer);
      scope = new AbortController();
      target = getServerUrl() || window.location.origin;
      requestId = "";
      overview = undefined;
      job = undefined;
      devices = [];
      confirming = false;
      keepBackup = false;
      void refresh(false);
    }
    connect();
    window.addEventListener(SERVER_URL_CHANGE_EVENT, connect);
    return () => {
      scope.abort();
      clearTimeout(timer);
      window.removeEventListener(SERVER_URL_CHANGE_EVENT, connect);
    };
  });

  const running = $derived(job?.status === "running");
  const canStart = $derived(
    overview?.can_start && !overview.upgrade_pending && !overview.writes_paused &&
      (overview.available_bytes === undefined ||
       Number(overview.available_bytes) >= Number(overview.archive.staging_required_bytes)),
  );
  const elapsed = $derived(job ? Math.max(0, Math.floor(
    ((job.finished_at ? Date.parse(job.finished_at) : Date.now()) - Date.parse(job.started_at)) / 1000,
  )) : 0);
  const free = $derived(Number(overview?.archive.freelist_bytes ?? 0));
  const database = $derived(Number(overview?.archive.database_bytes ?? 0));
  const wal = $derived(Number(overview?.archive.wal_bytes ?? 0));
  const activeBytes = $derived(Math.max(0, database - free));
</script>

<div class="maintenance-panel">
  <section aria-label={m.maintenance_space()}>
    <h3>{m.maintenance_space()}</h3>
    <p class="target">{target}</p>
    {#if overview}
      <div class="space-bar" aria-hidden="true">
        <span class="used" style:flex-grow={activeBytes}></span>
        <span class="free" style:flex-grow={free}></span>
        <span class="wal" style:flex-grow={wal}></span>
      </div>
      <dl class="stats">
        <dt>{m.maintenance_database()}</dt><dd>{size(database)}</dd>
        <dt>{m.maintenance_free_pages()}</dt><dd>{size(free)}</dd>
        <dt>WAL</dt><dd>{size(wal)}</dd>
        <dt>{m.maintenance_available()}</dt><dd>{overview.available_bytes === undefined ? "—" : size(Number(overview.available_bytes))}</dd>
        <dt>{m.maintenance_mirrors()}</dt><dd>{overview.directories ? size(Number(overview.directories.mirror_bytes)) : "—"}</dd>
        <dt>{m.maintenance_backups()}</dt><dd>
          {overview.directories?.backup_bytes === undefined ? "—" : size(Number(overview.directories.backup_bytes))}
          {#if overview.directories?.backup_measured_at}
            <small class="muted">{m.maintenance_measured({ time: formatDateTime(overview.directories.backup_measured_at) })}</small>
          {/if}
        </dd>
        <dt>{m.maintenance_reclaim()}</dt><dd>{size(Number(overview.archive.estimated_reclaim_bytes))}</dd>
        <dt>{m.maintenance_staging_space()}</dt><dd>{size(Number(overview.archive.staging_required_bytes))}</dd>
      </dl>
      {#if overview.directories}
        <p class="muted">{m.maintenance_measured({ time: formatDateTime(overview.directories.measured_at) })}</p>
      {/if}
    {/if}
    <div class="actions">
      <Button disabled={busy || running} onclick={() => refresh(true)}>{m.maintenance_refresh()}</Button>
      <Button disabled={busy || running || !canStart} onclick={() => refresh(false, true)}>{m.maintenance_preview()}</Button>
    </div>
    {#if overview && !overview.can_start}
      <p class="muted">{m.maintenance_admin()}</p>
    {:else if overview && !canStart && !running}
      <p class="muted">{overview.writes_paused || overview.upgrade_pending ? m.maintenance_conflict() : m.maintenance_no_space()}</p>
    {/if}
    {#if error}<p role="alert">{error}</p>{/if}
  </section>

  <section aria-label={m.maintenance_tasks()}>
    <h3>{m.maintenance_tasks()}</h3>
    {#if overview}
      <dl class="stats">
        <dt>{m.maintenance_queue()}</dt><dd>{overview.queue_count}</dd>
        <dt>{m.maintenance_upgrade()}</dt><dd>{overview.upgrade_pending ? m.maintenance_running() : m.maintenance_idle()}</dd>
      </dl>
    {/if}
    {#if job}
      <div role="status" aria-live="polite">
        <p><strong>{m.maintenance_compact()} · {label(job.status)}</strong></p>
        <p>{label(job.phase)} · {m.maintenance_elapsed({ seconds: elapsed })}</p>
        {#if running && Number(job.total_bytes) > 0}
          <progress aria-label={label(job.phase)} value={Math.min(Number(job.bytes), Number(job.total_bytes))} max={Number(job.total_bytes)}></progress>
        {/if}
        <p>{job.writes_paused ? m.maintenance_paused() : m.maintenance_writable()}</p>
        {#if !running}
          <p>{m.maintenance_elapsed_pause({ seconds: (Number(job.paused_millis) / 1000).toFixed(1) })}</p>
        {/if}
        {#if job.status === "succeeded"}
          <p>{m.maintenance_reclaimed({ size: size(Number(job.reclaimed_bytes)) })}</p>
        {:else if job.recovery_required}
          <p>{m.maintenance_recover()}</p>
        {:else if job.error_code === "busy"}
          <p>{m.maintenance_conflict()}</p>
        {:else if job.error_code === "compact_failed"}
          <p>{m.maintenance_compact_failed()}</p>
        {/if}
        <code>{job.id}</code>
      </div>
    {/if}
    {#each devices as device (device.id)}
      <div class="device">
        <strong>{device.name || device.id}</strong>
        <p>{m.maintenance_device_sync()} · {label(device.sync_status === "syncing" ? device.sync_status : device.last_sync_status)}</p>
        {#each Object.entries(device.ingestion ?? {}) as [provider, entry] (provider)}
          <p>{m.maintenance_device_import({ provider })} · {label(entry.status)}</p>
        {/each}
      </div>
    {/each}
  </section>
</div>

{#if confirming && overview}
  {#snippet actions()}
    <Button onclick={() => { confirming = false; }}>{m.settings_image_cleanup_cancel()}</Button>
    <Button tone="danger" surface="solid" onclick={begin}>{m.maintenance_compact()}</Button>
  {/snippet}
  <Modal title={m.maintenance_compact()} closeLabel={m.settings_image_cleanup_confirm_close()} onclose={() => { confirming = false; }} footer={actions}>
    <p>{target}</p>
    <p>{m.maintenance_confirm({ reclaim: size(Number(overview.archive.estimated_reclaim_bytes)), staging: size(Number(overview.archive.staging_required_bytes)) })}</p>
    <label><input type="checkbox" bind:checked={keepBackup} /> {m.maintenance_keep_backup()}</label>
  </Modal>
{/if}

<style>
  .maintenance-panel { display: grid; gap: 1.5rem; max-width: 52rem; }
  .stats { display: grid; grid-template-columns: minmax(0, 1fr) auto; gap: 0.5rem 1rem; }
  dd { margin: 0; text-align: end; font-variant-numeric: tabular-nums; }
  dd small { display: block; }
  .space-bar { display: flex; height: 0.75rem; overflow: hidden; border-radius: 0.375rem; }
  .used { background: var(--accent, #4084a4); }
  .free { background: var(--border, #9aaabd); }
  .wal { background: var(--text-secondary, #6e64a0); }
  .target { overflow-wrap: anywhere; }
  .actions { display: flex; flex-wrap: wrap; gap: 0.5rem; }
  .device { border-top: 1px solid var(--border); padding-block: 0.75rem; }
  .device p { margin: 0.35rem 0 0; }
  progress { width: 100%; }
</style>
