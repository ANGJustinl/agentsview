<script lang="ts">
  import { m } from "../../i18n/index.js";
  import type { Goal } from "./deskCards.js";

  let { goal }: { goal: Goal } = $props();
  const STATUS: Record<string, () => string> = {
    active: m.personal_desk_goal_active,
    paused: m.personal_desk_goal_paused,
    complete: m.personal_desk_goal_complete,
    completed: m.personal_desk_goal_complete,
  };
  let status = $derived(goal.status ? (STATUS[goal.status.toLowerCase()]?.() ?? goal.status) : "");
</script>

<p class="goal">
  <span class="text">{goal.goal ? m.personal_desk_goal_set({ goal: goal.goal }) : m.personal_desk_goal_status()}</span>
  {#if status}<span class="status" data-status={goal.status.toLowerCase()}>{status}</span>{/if}
</p>

<style>
  .goal {display:flex;flex-wrap:wrap;align-items:baseline;gap:4px 8px;margin:0 0 6px;padding:6px 10px;font-size:13px;border:1px solid var(--border-default);border-radius:var(--radius-md, 8px);background:var(--bg-surface)}
  .text {flex:1;min-width:0;white-space:pre-wrap;overflow-wrap:anywhere;color:var(--text-primary)}
  .status {flex:none;padding:0 8px;font-size:11px;border-radius:999px;background:var(--bg-surface-hover);color:var(--text-muted)}
  .status[data-status="active"] {background:color-mix(in srgb, var(--accent-blue) 14%, transparent);color:var(--accent-blue)}
</style>
