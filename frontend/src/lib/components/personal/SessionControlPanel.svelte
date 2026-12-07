<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Disclosure, IconButton, Modal } from "@kenn-io/kit-ui";
  import { ActivityIcon, ClockIcon, MessageSquareIcon, WatchIcon } from "../../icons.js";
  import { ApiError, orvalFetch } from "../../api/runtime.js";
  import { formatDateTime, m } from "../../i18n/index.js";
  import { failureMessage } from "../../utils/failure.js";

  type Target = { device_id: string; cwd: string; provider: string; online: boolean; active?: number };
  type Run = { id: string; state: string; prompt: string; actor: string; message_ordinal?: number; events: { sequence: number; state: string; at: string }[] };
  type Approval = { id: string; run_id: string; kind: string; state: string; detail: string; expires_at: string; decision?: string; answer?: string; actor?: string; can_decide: boolean };
  type Control = { targets: Target[]; runs: Run[]; approvals: Approval[]; status: string; wrist_enabled?: boolean };
  let { session, machineLabel, linkedRunId = "", onAvailability, openMessage, openEvent }: {
    session: string;
    machineLabel: (id: string) => string;
    linkedRunId?: string;
    onAvailability: (session: string, available: boolean) => void;
    openMessage: (ordinal: number) => void;
    openEvent: (id: string, session: string) => void;
  } = $props();
  let view = $state<Control>();
  let error = $state("");
  let prompt = $state("");
  let chosen = $state("");
  let dialog = $state<"compose" | "progress" | "watch" | null>(null);
  let sending = $state(false);
  let reading = false;
  const lifetime = new AbortController();
  const base = $derived("/api/v1/sessions/" + encodeURIComponent(session));
  const supported = $derived(view?.targets?.filter((item) => item.provider === "codex" || item.provider === "claude") ?? []);
  const targets = $derived(supported.filter((item) => item.online));
  const target = $derived(targets.length === 1 ? targets[0] : targets.find((item) => item.device_id === chosen));
  const latest = $derived(view?.runs?.[0]);
  const busy = $derived(view?.runs?.some((item) => ["queued", "claimed", "running", "waiting"].includes(item.state)) ?? false);
  const blocked = $derived(["tool_call_pending", "truncated", "active", "running", "interrupted"].includes(view?.status ?? "") ||
    busy || view?.runs?.some((item) => item.state === "unknown"));
  const approvals = $derived(view?.approvals?.filter((item) => item.run_id === latest?.id ||
    ["pending", "decided"].includes(item.state)) ?? []);
  const watchTargets = $derived(targets.filter((item) => item.provider === "codex"));
  const watchTarget = $derived(watchTargets.length === 1 ? watchTargets[0] : watchTargets.find((item) => item.device_id === chosen));
  const nativeWait = $derived(view?.status === "tool_call_pending" && !approvals.some((item) => item.can_decide));
  const offline = $derived(supported.length > 0 && !targets.length && !busy);
  const pendingApproval = $derived(approvals.find((item) => item.state === "pending"));
  const currentStatus = $derived(pendingApproval ? (pendingApproval.kind === "question" ? m.personal_wrist_question() : m.personal_control_review())
    : nativeWait ? m.personal_control_native_wait() : latest ? stage(latest.state) : "");
  const draftKey = $derived("agentsview.control:" + session);
  let wristAttempt: { device: string; key: string } | undefined;
  function showDialog(next: typeof dialog) {
    error = "";
    dialog = next;
  }
  function beginWatch() {
    if (watchTarget) void askWatch();
    else showDialog("watch");
  }
  async function askWatch() {
    if (!watchTarget || sending || blocked || !view?.wrist_enabled) return;
    sending = true;
    error = "";
    const device = watchTarget.device_id;
    if (wristAttempt?.device !== device) wristAttempt = { device, key: crypto.randomUUID() };
    try {
      const item = await orvalFetch<{ id: string }>(base + "/wrist", {
        method: "POST", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ device_id: device, idempotency_key: wristAttempt.key }),
        signal: lifetime.signal,
      });
      wristAttempt = undefined;
      dialog = null;
      openEvent(item.id, session);
    } catch (err) {
      if (!lifetime.signal.aborted) { error = failureMessage(err); dialog = "watch"; }
    } finally {
      sending = false;
    }
  }

  async function refresh() {
    if (reading) return;
    reading = true;
    try {
      const data = await orvalFetch<Control>(base + "/control", { signal: lifetime.signal });
      if (!lifetime.signal.aborted) {
        view = data;
        onAvailability(session, targets.length > 0 || approvals.some((item) => item.can_decide));
      }
    } catch (err) {
      if (!lifetime.signal.aborted && err instanceof ApiError && [403, 404, 405].includes(err.status)) onAvailability(session, false);
    } finally {
      reading = false;
    }
  }

  onMount(() => {
    void refresh();
    let elapsed = 0;
    const timer = setInterval(() => {
      elapsed += 1;
      if (!document.hidden && (busy || elapsed % 4 === 0)) void refresh();
    }, 2500);
    const onVisible = () => { if (!document.hidden) void refresh(); };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      lifetime.abort();
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  });

  async function post(path: string, body: object) {
    if (sending) return;
    sending = true;
    error = "";
    try {
      await orvalFetch(path, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
        signal: lifetime.signal,
      });
      if (path.endsWith("/turns")) {
        dialog = null;
        prompt = "";
        sessionStorage.removeItem(draftKey);
      }
      await refresh();
    } catch (err) {
      if (!lifetime.signal.aborted) error = failureMessage(err);
    } finally {
      sending = false;
    }
  }

  async function submit() {
    if (!target || !prompt.trim() || sending || blocked) return;
    const device = target.device_id;
    const text = prompt;
    const fingerprint = Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256",
      new TextEncoder().encode(JSON.stringify([device, text])))), (byte) => byte.toString(16).padStart(2, "0")).join("");
    const saved = sessionStorage.getItem(draftKey);
    const prefix = fingerprint + ":";
    const key = saved?.startsWith(prefix) ? saved.slice(prefix.length) : crypto.randomUUID();
    sessionStorage.setItem(draftKey, prefix + key);
    await post(base + "/turns", { device_id: device, prompt: text, idempotency_key: key });
  }

  function stage(state: string) {
    switch (state) {
      case "queued": return m.personal_fleet_queued();
      case "claimed": return m.personal_control_claimed();
      case "running": return m.personal_control_running();
      case "waiting": return m.personal_control_review();
      case "observed": return m.personal_control_approval_returned();
      case "succeeded": return m.personal_control_completed();
      case "failed": return m.personal_fleet_failed();
      case "unknown": return m.personal_control_outcome_unknown();
      case "interrupted": return m.personal_control_interrupted();
      default: return state;
    }
  }
</script>

{#if view && (supported.length || latest || approvals.length || nativeWait)}
  <div class="control-tools" role="group" aria-label={m.personal_control_resume()}>
    {#if latest || approvals.length || nativeWait || offline}
      {#if pendingApproval || nativeWait || (latest && latest.state !== "succeeded" && latest.id !== linkedRunId)}
        <Button size="sm" surface="soft" ariaLabel={currentStatus || m.personal_control_run_progress()}
          title={currentStatus} onclick={() => showDialog("progress")}>
          <ClockIcon size="14" aria-hidden="true" /><span class="action-label">{currentStatus}</span>
        </Button>
      {:else}
        <IconButton size="sm" ariaLabel={m.personal_control_run_progress()}
          title={offline ? m.personal_control_unreachable() : m.personal_control_run_progress()} onclick={() => showDialog("progress")}>
          <ActivityIcon size="15" aria-hidden="true" />
        </IconButton>
      {/if}
    {/if}
    {#if !blocked && targets.length}
      <Button size="sm" surface="soft" ariaLabel={m.personal_control_resume()} title={m.personal_control_resume()} onclick={() => showDialog("compose")}>
        <MessageSquareIcon size="14" aria-hidden="true" /><span class="action-label">{m.personal_control_resume()}</span>
      </Button>
    {/if}
    {#if !blocked && view.wrist_enabled && watchTargets.length}
      <Button size="sm" ariaLabel={m.personal_wrist_guide()} title={m.personal_wrist_guide()} disabled={sending} onclick={beginWatch}>
        <WatchIcon size="14" aria-hidden="true" /><span class="action-label">{m.personal_wrist_guide()}</span>
      </Button>
    {/if}
  </div>
{/if}

{#if dialog === "compose" || dialog === "watch"}
  {@const wrist = dialog === "watch"}
  {@const choices = wrist ? watchTargets : targets}
  {@const device = wrist ? watchTarget : target}
  <Modal title={wrist ? m.personal_wrist_guide() : m.personal_control_resume()} width="30rem"
    closeLabel={m.insights_page_close()} onclose={() => showDialog(null)}>
    <form class="control-form" onsubmit={(event) => { event.preventDefault(); if (wrist) void askWatch(); else void submit(); }}>
      {#if choices.length > 1}
        <fieldset>
          <legend>{m.personal_control_device()}</legend>
          {#each choices as item (item.device_id)}
            <label><input type="radio" name="control-device" value={item.device_id} bind:group={chosen} /> {machineLabel(item.device_id)}</label>
          {/each}
        </fieldset>
      {/if}
      {#if device}<small>{machineLabel(device.device_id)} · {device.cwd}</small>{/if}
      {#if device?.active}<small>{m.personal_control_device_busy({ count: device.active })}</small>{/if}
      {#if offline}<small>{m.personal_control_unreachable()}</small>{/if}
      {#if !wrist}
        <textarea aria-label={m.personal_control_prompt()} placeholder={m.personal_control_prompt()} rows="4" maxlength="16384" bind:value={prompt}></textarea>
      {/if}
      {#if error}<p role="alert">{error}</p>{/if}
      <div class="dialog-actions">
        <Button size="sm" onclick={() => showDialog(null)}>{m.sidebar_cancel()}</Button>
        <Button size="sm" type="submit" surface="solid" disabled={sending || blocked || !device || (!wrist && !prompt.trim()) || (wrist && !view?.wrist_enabled)}>
          {wrist ? m.personal_wrist_guide() : m.personal_control_send()}
        </Button>
      </div>
    </form>
  </Modal>
{:else if dialog === "progress"}
  <Modal title={m.personal_control_run_progress()} width="32rem" closeLabel={m.insights_page_close()} onclose={() => showDialog(null)}>
    <div class="run-detail">
      {#if latest}
        <strong>{stage(latest.state)}</strong>
        {#if latest.prompt}<p>{latest.prompt}</p>{/if}
        <small>{latest.actor === "operator" ? m.personal_control_operator() : latest.actor}</small>
        {#if latest.events?.length}
          <ol class="progress">
            {#each latest.events as event (event.sequence)}
              <li><time datetime={event.at}>{formatDateTime(event.at)}</time> · {stage(event.state)}</li>
            {/each}
          </ol>
        {/if}
        {#if latest.id !== linkedRunId && latest.message_ordinal !== undefined}
          <div><Button size="sm" onclick={() => { dialog = null; openMessage(latest.message_ordinal!); }}>{m.personal_control_open_turn()}</Button></div>
        {/if}
      {/if}
      {#if nativeWait}<small>{m.personal_control_native_wait()}</small>{/if}
      {#each approvals as item (item.id)}
        <Disclosure variant="plain" open={item.state === "pending"}>
          {#snippet summary()}{item.kind === "question" ? m.personal_wrist_question() : item.state === "pending" ? m.personal_control_review() :
            item.state === "decided" ? m.personal_control_decision_sent() :
            item.state === "resolved" ? m.personal_control_reviewed() :
            item.state === "returned" ? m.personal_control_approval_returned() : m.personal_control_approval_closed()}{/snippet}
          <pre>{item.detail}</pre>
          {#if item.kind === "question"}
            {#if item.state === "pending"}
              <Button size="sm" onclick={() => { dialog = null; openEvent("approval-" + item.id, session); }}>{m.personal_wrist_answer()}</Button>
            {:else if item.answer}<small>{item.answer}</small>{/if}
          {:else if item.state === "pending"}
            <div class="dialog-actions">
              <Button size="sm" disabled={sending || !item.can_decide} onclick={() => void post("/api/v1/approvals/" + encodeURIComponent(item.id) + "/decision", { decision: "allow" })}>{m.personal_control_allow()}</Button>
              <Button size="sm" disabled={sending || !item.can_decide} onclick={() => void post("/api/v1/approvals/" + encodeURIComponent(item.id) + "/decision", { decision: "deny" })}>{m.personal_control_deny()}</Button>
            </div>
          {:else if item.decision}
            <small>{item.decision === "allow" ? m.personal_control_allow() : m.personal_control_deny()} · {item.actor === "operator" ? m.personal_control_operator() : item.actor}</small>
          {/if}
        </Disclosure>
      {/each}
      {#if offline}<small>{m.personal_control_unreachable()}</small>{/if}
      {#if error}<p role="alert">{error}</p>{/if}
    </div>
  </Modal>
{/if}

<style>
  .control-tools, .dialog-actions { display:flex; align-items:center; gap:6px; }
  .control-tools { flex:none; }
  .dialog-actions { flex-wrap:wrap; justify-content:flex-end; }
  .control-form, .run-detail { display:grid; gap:10px; min-width:0; overflow-wrap:anywhere; }
  .control-form textarea { box-sizing:border-box; width:100%; resize:vertical; font:inherit; }
  .control-form fieldset { border:0; margin:0; padding:0; }
  .control-form label { display:block; }
  .run-detail p, .control-form p, .progress { margin:0; }
  .run-detail small, .control-form small, .progress time { color:var(--text-muted); }
  .run-detail pre { white-space:pre-wrap; max-height:14rem; overflow:auto; }
  .progress { padding-inline-start:1.25rem; }
  @container reader (max-width:700px) {
    .action-label { display:none; }
    .control-tools { gap:3px; }
  }
</style>
