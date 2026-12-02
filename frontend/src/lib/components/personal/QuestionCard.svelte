<script lang="ts">
  import { m } from "../../i18n/index.js";
  import type { QuestionSet } from "./deskCards.js";

  let { set, ordinal }: { set: QuestionSet; ordinal: number } = $props();
</script>

  <section class="qcard" data-ordinal={ordinal} aria-label={m.personal_desk_question_title()}>
    <p class="kicker">{m.personal_desk_question_title()}</p>
    {#each set.questions as q (q.id)}
      <div class="q">
        {#if q.header}<p class="header">{q.header}</p>{/if}
        {#if q.question}<p class="text">{q.question}</p>{/if}
        {#if q.options.length}
          <ul>
            {#each q.options as option, i (i)}
              <li class:picked={option.picked}>
                <span class="mark" aria-hidden="true">{option.picked ? "●" : "○"}</span>
                <span class="body">
                  <span class="label">{option.label}</span>
                  {#if option.recommended}<span class="tag">{m.personal_desk_question_recommended()}</span>{/if}
                  {#if option.description}<span class="desc">{option.description}</span>{/if}
                </span>
              </li>
            {/each}
          </ul>
        {/if}
        {#each q.custom as answer, i (i)}
          <p class="custom">{m.personal_desk_question_custom({ answer })}</p>
        {/each}
        {#if !q.answered}<p class="none">{m.personal_desk_question_unanswered()}</p>{/if}
      </div>
    {/each}
  </section>

<style>
  .qcard {display:flex;flex-direction:column;gap:12px;margin:8px 0;padding:12px 14px;border:1px solid var(--border-default);border-radius:var(--radius-md, 8px);background:var(--bg-surface);font-size:13px}
  .kicker {margin:0;font-size:12px;color:var(--text-muted)}
  .q {display:flex;flex-direction:column;gap:6px}
  .q + .q {padding-top:10px;border-top:1px solid var(--border-default)}
  .header {margin:0;font-size:12px;font-weight:600;color:var(--text-secondary)}
  .text {margin:0;font-weight:500;color:var(--text-primary)}
  ul {display:flex;flex-direction:column;gap:2px;margin:0;padding:0;list-style:none}
  li {display:flex;gap:8px;padding:4px 8px;border-radius:var(--radius-sm);color:var(--text-secondary)}
  li.picked {background:color-mix(in srgb, var(--accent-blue) 12%, transparent);color:var(--text-primary)}
  li.picked .mark {color:var(--accent-blue)}
  .mark {flex:none;line-height:1.5}
  .body {display:flex;flex-wrap:wrap;align-items:baseline;gap:2px 8px;min-width:0}
  .label {font-weight:500}
  .tag {padding:0 6px;font-size:11px;border-radius:999px;background:var(--bg-surface-hover);color:var(--text-muted)}
  .desc {flex-basis:100%;font-size:12px;color:var(--text-muted)}
  .custom {margin:0;padding:4px 8px;border-radius:var(--radius-sm);background:color-mix(in srgb, var(--accent-blue) 12%, transparent);color:var(--text-primary)}
  .none {margin:0;font-size:12px;color:var(--text-muted);font-style:italic}
</style>
