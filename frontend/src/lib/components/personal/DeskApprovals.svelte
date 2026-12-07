<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Disclosure } from "@kenn-io/kit-ui";
  import { orvalFetch } from "../../api/runtime.js";
  import { formatDateTime, m } from "../../i18n/index.js";
  import { failureMessage } from "../../utils/failure.js";

  type Attention = {
    id: string;
    target: { session_id: string; device_id: string; project: string; provider: string };
    approval_id?: string;
    run_id?: string;
    kind: "approval" | "native_approval" | "failure" | "guidance" | "question";
    question?: { question: string; isOther: boolean; options?: { label: string; description: string }[] };
    answer?: string;
    state: string;
    created_at: string;
    expires_at?: string;
    pending: boolean;
    can_decide: boolean;
    detail?: string;
    push_status?: string;
    run_state?: string;
    message_ordinal?: number;
    decision?: string;
    wrist?: { short_code: string; status: string; reply?: string };
  };

  let { machineLabel, openEvent, eventId = "", session = "", onLinkedRun }: {
    machineLabel: (device: string) => string;
    openEvent: (id: string, session: string, ordinal?: number) => void;
    eventId?: string;
    session?: string;
    onLinkedRun?: (event: string, run: string) => void;
  } = $props();
  const path = "/api/v1/control/attention";
  const lifetime = new AbortController();
  let items = $state<Attention[]>([]);
  let requested = $state(false);
  let error = $state("");
  let saving = $state(false);
  let answer = $state("");
  let now = $state(Date.now());
  let cursor = 0;
  let reading = false;
  const isInbox = $derived(!eventId && !session);
  const visible = $derived(items.filter((item) => !isInbox || (item.pending &&
    (!item.expires_at || Date.parse(item.expires_at) > now))));

  async function refresh(force = false) {
    if (reading || document.hidden) return;
    reading = true;
    const params = new URLSearchParams();
    if (eventId) params.set("id", eventId);
    else if (session) params.set("session", session);
    else if (!force && cursor) params.set("after", String(cursor));
    try {
      const page = await orvalFetch<{ items: Attention[]; cursor: number }>(path + "?" + params, { signal: lifetime.signal });
      if (lifetime.signal.aborted) return;
      if (params.has("after") && page.cursor >= cursor) {
        const combined = new Map(items.map((item) => [item.id, item]));
        for (const item of page.items) {
          if (item.pending) combined.set(item.id, item);
          else combined.delete(item.id);
        }
        items = Array.from(combined.values());
      } else {
        items = page.items ?? [];
      }
      if (eventId) onLinkedRun?.(eventId, items[0]?.run_id ?? "");
      cursor = page.cursor;
      error = "";
    } catch (err) {
      if (!lifetime.signal.aborted && eventId) error = failureMessage(err);
    } finally {
      reading = false;
      requested = true;
      now = Date.now();
    }
  }

  onMount(() => {
    void refresh();
    const timer = setInterval(() => void refresh(), eventId ? 3000 : 8000);
    const onVisible = () => { if (!document.hidden) void refresh(true); };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      lifetime.abort();
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  });

  function label(item: Attention) {
    if (item.kind === "question") return m.personal_wrist_question();
    if (item.kind === "guidance") return m.personal_wrist_guide();
    if (item.kind === "failure") return m.personal_control_failure();
    if (item.kind === "native_approval") return item.pending ? m.personal_control_native_approval() : m.personal_control_approval_closed();
    switch (item.state) {
      case "pending": return m.personal_control_review();
      case "decided": return m.personal_control_decision_sent();
      case "resolved": return m.personal_control_reviewed();
      case "returned": return m.personal_control_approval_returned();
      default: return m.personal_control_approval_closed();
    }
  }

  function wristState(state: string) {
    switch (state) {
      case "publishing": return m.personal_wrist_sending();
      case "sent": return m.personal_wrist_waiting();
      case "applied": return m.personal_wrist_applied();
      case "failed": return m.personal_fleet_failed();
      default: return m.personal_wrist_closed();
    }
  }

  function summaryLabel(item: Attention) {
    if (item.kind !== "guidance" || !item.wrist) return label(item);
    switch (item.run_state) {
      case "succeeded": return m.personal_control_completed();
      case "failed": return m.personal_control_failure();
      case "running": return m.personal_control_running();
      case "queued": return m.personal_fleet_queued();
      case "claimed": return m.personal_control_claimed();
      case "waiting": return m.personal_control_review();
      case "unknown": return m.personal_control_outcome_unknown();
      case "interrupted": return m.personal_control_interrupted();
      default: return wristState(item.wrist.status);
    }
  }

  function detail(item: Attention) {
    if (item.detail === "archive_changed") return m.personal_control_archive_changed();
    return item.detail;
  }

  function delivery(state?: string) {
    switch (state) {
      case "accepted": return m.personal_control_push_accepted();
      case "delivered": return m.personal_control_push_delivered();
      case "failed": return m.personal_control_push_failed();
      case "unknown": return m.personal_control_push_unknown();
      default: return "";
    }
  }

  async function act(item: Attention, decision?: "allow" | "deny" | "answer", text?: string) {
    if (saving) return;
    saving = true;
    error = "";
    try {
      if (decision) {
        await orvalFetch("/api/v1/approvals/" + encodeURIComponent(item.approval_id ?? "") + "/decision", {
          method: "POST", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ decision, answer: text }), signal: lifetime.signal,
        });
      } else {
        await orvalFetch(path + "/" + encodeURIComponent(item.id) + "/ack", { method: "POST", signal: lifetime.signal });
      }
      await refresh(true);
    } catch (err) {
      if (!lifetime.signal.aborted) error = failureMessage(err);
    } finally {
      saving = false;
    }
  }
</script>

{#if eventId}
  {#if visible[0]}
    {@const item = visible[0]}
    <section class="event-strip" aria-label={m.personal_control_attention()}>
      <Disclosure variant="plain" class="event-fold" open={item.pending && item.kind !== "guidance"}>
        {#snippet summary()}
          <span class="event-summary">
            {#if item.wrist}<span class="watch-id">Akari · {item.wrist.short_code}</span>{/if}
            <span>{summaryLabel(item)}</span>
          </span>
        {/snippet}
        <div class="event-body">
          <small>{machineLabel(item.target.device_id)} · {item.target.project || item.target.provider} · {formatDateTime(item.created_at)}</small>
          {#if item.wrist && wristState(item.wrist.status) !== summaryLabel(item)}<small>{wristState(item.wrist.status)}</small>{/if}
          {#if item.wrist?.reply}<p>{item.wrist.reply}</p>{/if}
          {#if delivery(item.push_status)}<small>{delivery(item.push_status)}</small>{/if}
          {#if item.answer && item.answer !== item.wrist?.reply}<p>{item.answer}</p>
          {:else if !item.answer && item.decision}<small>{item.decision === "allow" ? m.personal_control_allow() : m.personal_control_deny()}</small>{/if}
          {#if item.kind === "question" && item.question?.question && item.question.question !== detail(item)}<p>{item.question.question}</p>{/if}
          {#if detail(item)}<pre>{detail(item)}</pre>{/if}
          {#if item.kind === "question" && item.question && item.can_decide}
            {#each item.question.options ?? [] as option (option.label)}
              <div class="answer-option"><Button size="sm" disabled={saving} onclick={() => void act(item, "answer", option.label)}>{option.label}</Button>
                {#if option.description}<small>{option.description}</small>{/if}</div>
            {/each}
            {#if item.question.isOther || !item.question.options?.length}
              <textarea aria-label={m.personal_wrist_answer()} rows="2" maxlength="500" bind:value={answer}></textarea>
              <div><Button size="sm" disabled={saving || !answer.trim()} onclick={() => void act(item, "answer", answer)}>{m.personal_wrist_answer()}</Button></div>
            {/if}
          {:else if item.kind === "approval" && item.can_decide && item.approval_id}
            <div class="actions">
              <Button size="sm" disabled={saving} onclick={() => void act(item, "allow")}>{m.personal_control_allow()}</Button>
              <Button size="sm" disabled={saving} onclick={() => void act(item, "deny")}>{m.personal_control_deny()}</Button>
            </div>
          {:else if item.kind === "failure" && item.pending}
            <div><Button size="sm" disabled={saving} onclick={() => void act(item)}>{m.personal_control_ack()}</Button></div>
          {/if}
        </div>
      </Disclosure>
      {#if item.target.session_id && (item.target.session_id !== session || item.message_ordinal !== undefined)}
        <Button size="sm" surface="soft" onclick={() => openEvent(item.id, item.target.session_id, item.message_ordinal)}>{m.personal_control_open_turn()}</Button>
      {/if}
    </section>
  {:else if !requested}
    <small aria-busy="true">…</small>
  {/if}
  {#if error}
    <div class="actions"><small role="alert">{error}</small><Button size="sm" onclick={() => void refresh(true)}>{m.shared_retry()}</Button></div>
  {/if}
{:else if visible.length}
  <Disclosure variant="plain" open={isInbox}>
    {#snippet summary()}{isInbox ? m.personal_control_attention() : m.personal_control_history()} · {visible.length}{/snippet}
    <div class="event-list">
      {#each visible as item (item.id)}
        <div class="answer-option">
          <Button size="sm" surface="soft" onclick={() => openEvent(item.id, item.target.session_id)}>{summaryLabel(item)}</Button>
          <small>{isInbox ? [item.target.project || item.target.provider, machineLabel(item.target.device_id)].join(" · ") : formatDateTime(item.created_at)}{item.wrist ? " · " + item.wrist.short_code : ""}</small>
        </div>
      {/each}
    </div>
  </Disclosure>
{/if}

<style>
  .event-strip { display:flex; align-items:baseline; flex-wrap:wrap; column-gap:12px; row-gap:4px; padding-block:5px; border-bottom:1px solid var(--border-muted); }
  .event-strip :global(.event-fold) { flex:1 1 12rem; min-width:0; }
  .event-summary, .answer-option, .actions { display:flex; align-items:center; flex-wrap:wrap; gap:4px 8px; }
  .event-summary { font-size:13px; font-weight:500; }
  .watch-id, small { color:var(--text-muted); }
  .watch-id { font-variant-numeric:tabular-nums; }
  .event-body, .event-list { display:grid; gap:8px; min-width:0; overflow-wrap:anywhere; }
  .event-body { padding-block:4px 8px; }
  .event-body p, pre { margin:0; }
  .event-body textarea { box-sizing:border-box; width:100%; max-width:32rem; resize:vertical; font:inherit; }
  pre { white-space:pre-wrap; max-height:14rem; overflow:auto; }
</style>
