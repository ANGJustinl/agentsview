<script lang="ts">
  import { Button, Checkbox, TextInput } from "@kenn-io/kit-ui";
  import { orvalFetch } from "../api/runtime.js";
  import { formatDateTime, m } from "../i18n/index.js";
  import { failureMessage } from "../utils/failure.js";

  type Token = {
    id: string; name: string; project?: string; device_id?: string; scopes: string[];
    last_used_at?: string; expires_at: string; http_calls: number; mcp_calls: number;
    reads: number; turns: number; allows: number; denials: number; errors: number;
  };
  const path = "/api/v1/control/tokens";
  let tokens = $state<Token[]>();
  let name = $state("");
  let project = $state("");
  let device = $state("");
  let days = $state("30");
  let resume = $state(false);
  let approve = $state(false);
  let secret = $state("");
  let error = $state("");
  let busy = $state(false);

  async function act(method: string, id?: string) {
    if (busy) return;
    busy = true;
    error = "";
    try {
      if (method === "POST") {
        const expires = new Date(Date.now() + Number(days) * 86400000).toISOString();
        const scopes = ["read", ...(resume ? ["resume"] : []), ...(approve ? ["approve"] : [])];
        const result = await orvalFetch<Token & { secret: string }>(path, {
          method,
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ name: name.trim(), project: project.trim(), device_id: device.trim(), scopes, expires_at: expires }),
        });
        secret = result.secret;
        name = "";
      } else if (method === "DELETE" && id) {
        await orvalFetch(path + "/" + encodeURIComponent(id), { method });
      }
      tokens = await orvalFetch<Token[]>(path, {});
    } catch (err) {
      error = failureMessage(err);
    } finally {
      busy = false;
    }
  }
</script>

<details ontoggle={(event) => { if (event.currentTarget.open) void act("GET"); }}>
  <summary>{m.personal_control_tokens()}</summary>
  <form onsubmit={(event) => { event.preventDefault(); void act("POST"); }}>
    <TextInput bind:value={name} ariaLabel={m.personal_control_token_name()} placeholder={m.personal_control_token_name()} />
    <TextInput bind:value={project} ariaLabel={m.personal_control_token_project()} placeholder={m.personal_control_token_project()} />
    <TextInput bind:value={device} ariaLabel={m.personal_control_device()} placeholder={m.personal_control_device()} />
    <TextInput bind:value={days} ariaLabel={m.personal_control_token_days()} />
    <label><Checkbox checked={resume} onchange={(value) => resume = value} ariaLabel={m.personal_control_resume()} /> {m.personal_control_resume()}</label>
    <label><Checkbox checked={approve} onchange={(value) => approve = value} ariaLabel={m.personal_control_review()} /> {m.personal_control_review()}</label>
    <Button type="submit" disabled={busy || !name.trim() || !Number.isInteger(Number(days)) || Number(days) < 1 || Number(days) > 365}>{m.personal_control_token_create()}</Button>
  </form>
  {#if secret}
    <p>{m.personal_control_token_once()}</p>
    <code>{secret}</code>
  {/if}
  {#if error}<p role="alert">{error}</p>{/if}
  {#each tokens ?? [] as token (token.id)}
    <div class="token">
      <strong>{token.name}</strong>
      <small>{formatDateTime(token.expires_at)} · {token.project || "—"} · {token.device_id || "—"}</small>
      <small>HTTP {token.http_calls} · MCP {token.mcp_calls} · {m.personal_control_token_usage({ reads: token.reads, turns: token.turns, allows: token.allows, denials: token.denials, errors: token.errors })}</small>
      {#if token.last_used_at && Date.parse(token.last_used_at) > 0}<small>{m.personal_control_token_last_used()} {formatDateTime(token.last_used_at)}</small>{/if}
      <Button disabled={busy} onclick={() => void act("DELETE", token.id)}>{m.personal_control_token_revoke()}</Button>
    </div>
  {/each}
</details>

<style>
  form, .token { display: grid; gap: 0.5rem; margin-block: 0.6rem; }
  label { display: flex; align-items: center; gap: 0.4rem; }
  code { overflow-wrap: anywhere; user-select: all; }
</style>
