<script lang="ts">
  import SessionControlPanel from "./SessionControlPanel.svelte";
  import DeskApprovals from "./DeskApprovals.svelte";
  import { setContext, tick, untrack } from "svelte";
  import { orvalFetch, ApiError } from "../../api/runtime.js";
  import { router } from "../../stores/router.svelte.js";
  import type { DbSession } from "../../api/generated/models/dbSession.js";
  import type { DbMessage } from "../../api/generated/models/dbMessage.js";
  import type { SessionUsageResponse } from "../../api/generated/models/sessionUsageResponse.js";
  import type { DbSessionTiming } from "../../api/generated/models/dbSessionTiming.js";
  import { m } from "../../i18n/index.js";
  import { getApiV1PersonalDeskFacets } from "../../api/generated/personal/personal.js";
  import type { DbDeskFacets } from "../../api/generated/models/dbDeskFacets.js";
  import type { DbDeskFacet } from "../../api/generated/models/dbDeskFacet.js";
  import { getApiV1Sessions } from "../../api/generated/sessions/sessions.js";
  import { getApiV1Search } from "../../api/generated/search/search.js";
  import type { DbSearchResult } from "../../api/generated/models/dbSearchResult.js";
  import { agentColor, agentLabel } from "../../utils/agents.js";
  import { formatRelativeTime, formatTimestamp } from "../../utils/format.js";
  import { formatDuration } from "../../utils/duration.js";
  import { buildDisplayItems, isEmptyMessage } from "../../utils/display-items.js";
  import { hasVisibleSegments, isToolOnly } from "../../utils/content-parser.js";
  import MessageContent from "../content/MessageContent.svelte";
  import ToolCallGroup from "../content/ToolCallGroup.svelte";
  import { Disclosure, HarnessIcon, IconButton, isHarnessIconId, type HarnessIconId, Menu, MenuContent, MenuItem, MenuRadioGroup, MenuRadioItem, MenuSeparator, MenuTrigger, SearchInput, StatusDot } from "@kenn-io/kit-ui";
  import { CheckIcon, ClockIcon, FolderIcon, FunnelIcon, InfoIcon, LayoutListIcon, SearchIcon, XIcon } from "../../icons.js";
  import LoadingState from "../shared/LoadingState.svelte";
  import { MetadataService } from "../../api/generated/index";
  import { cleanCodexMarkup } from "./codexMarkup";
  import { parseGoalParts, parseQuestionSet, type QuestionSet } from "./deskCards.js";
  import { sessionMachineDisplay } from "../../utils/machines.js";
  import { sourceImageDeviceKey } from "../../utils/session-images.js";
  import QuestionCard from "./QuestionCard.svelte";
  import GoalCard from "./GoalCard.svelte";
  import ThreeColumnLayout from "../layout/ThreeColumnLayout.svelte";
  import { ALL_BLOCK_TYPES, ui, type BlockType, type TranscriptMode } from "../../stores/ui.svelte.js";
  import { getSessionStatus } from "../../stores/sessionStatus.svelte.js";
  import { sessionStatusLabel } from "../../utils/sessionStatus.js";
  import AnalyticsPage from "../analytics/AnalyticsPage.svelte";
  import { getApiV1FleetDevices } from "../../api/generated/fleet/fleet.js";
  import type { FleetDevice } from "../../api/generated/models/fleetDevice.js";

  // ---- Sidebar: provider > project > session, each level fetched when it is expanded.
  type ProviderRows = { projects: DbDeskFacet[]; shown: number; loading: boolean; failed: boolean };
  type ProjectRows = { sessions: DbSession[]; cursor?: string; loading: boolean; failed: boolean };
  const PAGE = 20;
  let selected = $derived(router.params.session ?? "");
  let attention = $derived(router.params.attention ?? "");
  let linkedRun = $state({ event: "", run: "" });
  let readOnlySession = $state("");
  let anchor = $derived(router.params.msg ?? "");
  // Only the session and device live in the URL; what is expanded follows from the session.
  let machineFilter = $derived(router.params.machine ?? "");
  let facets = $state<DbDeskFacets | null>(null);
  let facetsFailed = $state(false);
  let facetsRetry = $state(0);
  let providerRows = $state<Record<string, ProviderRows>>({});
  let projectRows = $state<Record<string, ProjectRows>>({});
  let rowsCtrl = new AbortController();
  let currentSession = $state<DbSession | null>(null);
  let own = $derived(currentSession?.id === selected ? currentSession : null);
  let openAgent = $derived(own?.agent);
  let openProject = $derived(own?.project);
  // Device sync state only drives the amber "confirmed N hours ago" hint, so it is optional.
  const STALE_MS = 60 * 60 * 1000;
  let devices = $state<FleetDevice[]>([]);
  $effect(() => {
    const ctrl = new AbortController();
    getApiV1FleetDevices({ signal: ctrl.signal })
      .then(data => { devices = data.devices ?? []; })
      .catch(() => {});
    return () => ctrl.abort();
  });
  // Sessions store machine IDs; map them to readable names the same way the session page does.
  let machineLabels = $state<Record<string, string>>({});
  setContext(sourceImageDeviceKey, () => own ? sessionMachineDisplay(own, machineLabels).label : "");
  $effect(() => {
    let live = true;
    MetadataService.getApiV1Machines({})
      .then(res => { if (live) machineLabels = res.machine_labels ?? {}; })
      .catch(() => {});
    return () => { live = false; };
  });
  function machineLabel(machine: string): string {
    return machineLabels[machine] ?? devices.find((device) => device.id === machine)?.name ?? machine;
  }
  // Codex app-only markers (question replies, file citations) become plain Markdown.
  function readable(message: DbMessage): DbMessage {
    const content = cleanCodexMarkup(message.content);
    if (content === message.content) return message;
    // The parse cache keys on id + length; shift the length so the cleaned text
    // never reuses the raw parse, while keeping any truncation gap intact.
    const shift = message.content.length - content.length;
    return { ...message, content, content_length: message.content_length - shift };
  }
  // First screen: one count request for the provider level.
  $effect(() => {
    void facetsRetry; void activity;
    const machine = machineFilter;
    const ctrl = new AbortController();
    facetsFailed = false;
    rowsCtrl.abort(); rowsCtrl = new AbortController(); providerRows = {}; projectRows = {};
    getApiV1PersonalDeskFacets({ machine: machine || undefined }, { signal: ctrl.signal })
      .then(data => { facets = data; })
      .catch(() => { if (!ctrl.signal.aborted) { facets = null; facetsFailed = true; } });
    return () => ctrl.abort();
  });
  const byCount = (a: DbDeskFacet, b: DbDeskFacet) => b.session_count - a.session_count || a.name.localeCompare(b.name);
  // Providers and projects follow the most recent activity by default, like the upstream session list.
  type SortMode = "recent" | "count" | "name";
  const SORT_KEY = "agentsview-desk-sort";
  const asSort = (value: string | null): SortMode => value === "count" || value === "name" ? value : "recent";
  let sortMode = $state<SortMode>((() => { try { return asSort(localStorage.getItem(SORT_KEY)); } catch { return "recent"; } })());
  function setSort(value: string) {
    sortMode = asSort(value);
    try { localStorage.setItem(SORT_KEY, sortMode); } catch {}
  }
  // Sidebar activity filters, applied to every session list request (the counts stay unfiltered).
  type Activity = { hideSingle: boolean; includeAutomated: boolean; hideUnknown: boolean };
  const ACTIVITY_KEY = "agentsview-desk-activity";
  const ACTIVITY: { key: keyof Activity; label: () => string }[] = [
    { key: "hideSingle", label: m.sidebar_filters_hide_single_turn },
    { key: "includeAutomated", label: m.sidebar_filters_include_automated },
    { key: "hideUnknown", label: m.sidebar_filters_hide_unknown },
  ];
  let activity = $state<Activity>((() => {
    const base: Activity = { hideSingle: false, includeAutomated: false, hideUnknown: false };
    try {
      const raw = JSON.parse(localStorage.getItem(ACTIVITY_KEY) ?? "{}");
      for (const key of Object.keys(base) as (keyof Activity)[]) if (typeof raw?.[key] === "boolean") base[key] = raw[key];
    } catch {}
    return base;
  })());
  function toggleActivity(key: keyof Activity) {
    activity = { ...activity, [key]: !activity[key] };
    try { localStorage.setItem(ACTIVITY_KEY, JSON.stringify(activity)); } catch {}
  }
  let sidebarFiltered = $derived(Boolean(machineFilter) || activity.hideSingle || activity.includeAutomated || activity.hideUnknown);
  function listQuery() {
    return {
      machine: machineFilter || undefined,
      include_one_shot: activity.hideSingle ? false : undefined,
      include_automated: activity.includeAutomated ? true : undefined,
      exclude_project: activity.hideUnknown ? "unknown" : undefined,
    };
  }
  // "Recent" pins the newest N sessions above the tree and refreshes while the page is visible.
  const RECENT_SIZES = [5, 10, 20];
  const RECENT_KEY = "agentsview-desk-recent", RECENT_OPEN_KEY = "agentsview-desk-recent-open";
  let recentN = $state((() => { try { const n = Number(localStorage.getItem(RECENT_KEY)); return RECENT_SIZES.includes(n) ? n : 10; } catch { return 10; } })());
  let recentOpen = $state((() => { try { return localStorage.getItem(RECENT_OPEN_KEY) !== "0"; } catch { return true; } })());
  let recent = $state<DbSession[]>([]);
  let recentFailed = $state(false);
  let recentRetry = $state(0);
  function setRecentN(value: string) {
    const n = Number(value);
    if (!RECENT_SIZES.includes(n)) return;
    recentN = n;
    try { localStorage.setItem(RECENT_KEY, String(n)); } catch {}
  }
  function setRecentOpen(open: boolean) {
    recentOpen = open;
    try { localStorage.setItem(RECENT_OPEN_KEY, open ? "1" : "0"); } catch {}
  }
  $effect(() => {
    void recentRetry;
    // Over-fetch a little: sessions from providers hidden on the desk are dropped below.
    const query = { ...listQuery(), limit: recentN * 2, order_by: "recent" };
    const ctrl = new AbortController();
    const pull = () => getApiV1Sessions(query, { signal: ctrl.signal })
      .then(data => { if (!ctrl.signal.aborted) { recent = data.sessions ?? []; recentFailed = false; } })
      .catch(() => { if (!ctrl.signal.aborted) recentFailed = true; });
    void pull();
    const timer = setInterval(() => { if (document.visibilityState === "visible") void pull(); }, 30_000);
    return () => { ctrl.abort(); clearInterval(timer); };
  });
  const activeAt = (f: DbDeskFacet) => Date.parse(f.last_active_at ?? "") || 0;
  function order(list: DbDeskFacet[]): DbDeskFacet[] {
    const cmp = sortMode === "count" ? byCount
      : sortMode === "name" ? (a: DbDeskFacet, b: DbDeskFacet) => a.name.localeCompare(b.name)
      : (a: DbDeskFacet, b: DbDeskFacet) => activeAt(b) - activeAt(a) || byCount(a, b);
    return list.slice().sort(cmp);
  }
  let agents = $derived(order(facets?.agents ?? []));
  let recentShown = $derived.by(() => {
    const known = new Set(agents.map(a => a.name));
    return (facets ? recent.filter(s => known.has(s.agent)) : recent).slice(0, recentN);
  });
  let recentLive = $derived(recentShown.some(s => getSessionStatus(s) === "working"));
  const projectKey = (agent: string, project: string) => agent + "\u0000" + project;
  function loadAgent(agent: string, more = false) {
    const entry = providerRows[agent];
    if (more && entry) { providerRows[agent] = { ...entry, shown: entry.shown + PAGE }; return; }
    if (entry && (entry.loading || !entry.failed)) return;
    providerRows[agent] = { projects: [], shown: PAGE, loading: true, failed: false };
    const signal = rowsCtrl.signal;
    getApiV1PersonalDeskFacets({ agent, machine: machineFilter || undefined }, { signal })
      .then(data => { if (!signal.aborted) providerRows[agent] = { projects: data.projects ?? [], shown: PAGE, loading: false, failed: false }; })
      .catch(() => { if (!signal.aborted) providerRows[agent] = { projects: [], shown: PAGE, loading: false, failed: true }; });
  }
  // The open session's project stays listed even when it sits past the shown page.
  function visibleProjects(agent: string): DbDeskFacet[] {
    const entry = providerRows[agent];
    if (!entry) return [];
    const projects = activity.hideUnknown ? entry.projects.filter(p => p.name !== "unknown") : entry.projects;
    const head = order(projects).slice(0, entry.shown);
    const mine = openAgent === agent ? projects.find(p => p.name === openProject) : undefined;
    return mine && !head.includes(mine) ? [...head, mine] : head;
  }
  function loadProject(agent: string, name: string, more = false) {
    if (!name) return;
    const key = projectKey(agent, name);
    const entry = projectRows[key];
    if (entry?.loading || (!more && entry && !entry.failed)) return;
    const cursor = more ? entry?.cursor : undefined;
    if (more && !cursor) return;
    const kept = more ? entry?.sessions ?? [] : [];
    projectRows[key] = { sessions: kept, cursor: entry?.cursor, loading: true, failed: false };
    const signal = rowsCtrl.signal;
    getApiV1Sessions({ ...listQuery(), agent, project: name, limit: PAGE, cursor }, { signal })
      .then(data => { if (!signal.aborted) projectRows[key] = { sessions: [...kept, ...(data.sessions ?? [])], cursor: data.next_cursor || undefined, loading: false, failed: false }; })
      .catch(() => { if (!signal.aborted) projectRows[key] = { sessions: kept, cursor, loading: false, failed: true }; });
  }
  // Re-run after the counts arrive too, because a device change clears every loaded level.
  $effect(() => {
    void facets; void machineFilter;
    const agent = openAgent, project = openProject;
    if (!agent) return;
    untrack(() => { loadAgent(agent); if (project !== undefined) loadProject(agent, project); });
  });
  function title(s: DbSession) { return s.display_name || s.project || s.id; }
  function when(s: DbSession) { return s.ended_at ?? s.started_at; }
  // Provider ids map onto the kit's harness icons; anything unknown keeps its colour dot.
  const HARNESS_ALIAS: Record<string, string> = { codex: "openai", "claude-ai": "claude", "vscode-copilot": "copilot", "github-copilot": "copilot" };
  function harness(agent: string): HarnessIconId | null {
    const base = agent.replace(/-(ide|cli|cloud|apps|web|desktop)$/, "");
    const id = HARNESS_ALIAS[agent] ?? HARNESS_ALIAS[base] ?? base;
    return isHarnessIconId(id) ? id : null;
  }
  function staleHours(sessions: DbSession[]): number {
    const machines = new Set(sessions.map(s => s.machine).filter(Boolean));
    let oldest = 0;
    for (const device of devices) {
      if (!machines.has(device.name) && !(device.machine_ids ?? []).some(id => machines.has(id))) continue;
      const seen = Date.parse(device.last_seen_at);
      if (seen && Date.now() - seen > STALE_MS) oldest = Math.max(oldest, Date.now() - seen);
    }
    return Math.floor(oldest / STALE_MS);
  }
  let machineOptions = $derived.by((): DbDeskFacet[] => {
    const result = facets?.machines ?? [];
    // Keep the active filter selectable even when it has no visible sessions.
    return machineFilter && !result.some(f => f.name === machineFilter) ? [{ name: machineFilter, session_count: 0 }, ...result] : result;
  });
  function filterParams() {
    const params: Record<string, string> = {};
    if (machineFilter) params.machine = machineFilter;
    return params;
  }
  function filterMachine(value: string) {
    const params = filterParams();
    if (value) params.machine = value; else delete params.machine;
    if (selected) params.session = selected;
    router.navigate("desk", params);
  }
  function select(session: string, msg?: number) {
    router.navigate("desk", msg === undefined ? { ...filterParams(), session } : { ...filterParams(), session, msg: String(msg) });
  }
  function openAttention(id: string, session: string, ordinal?: number) {
    const params: Record<string, string> = { ...filterParams(), attention: id };
    if (session) params.session = session;
    if (ordinal !== undefined) params.msg = String(ordinal);
    router.navigate("desk", params);
  }
  $effect(() => {
    if (attention && !anchor && pane) pane.scrollTop = 0;
  });

  // ---- Search: the header icon swaps the title for a full-text search over every session.
  let searching = $state(false);
  let query = $state("");
  let results = $state<DbSearchResult[]>([]);
  let searchState = $state<"idle" | "loading" | "done" | "failed">("idle");
  let searchRetry = $state(0);
  let searchActive = $derived(searching && query.trim().length >= 2);
  $effect(() => {
    void searchRetry;
    const q = query.trim();
    if (!searching || q.length < 2) { results = []; searchState = "idle"; return; }
    const ctrl = new AbortController();
    const timer = setTimeout(() => {
      searchState = "loading";
      getApiV1Search({ q, limit: 50, sort: "recency" }, { signal: ctrl.signal })
        .then(data => { if (!ctrl.signal.aborted) { results = data.results ?? []; searchState = "done"; } })
        .catch(() => { if (!ctrl.signal.aborted) searchState = "failed"; });
    }, 250);
    return () => { clearTimeout(timer); ctrl.abort(); };
  });
  // One row per session, honouring the device filter the search API does not take.
  let hits = $derived.by(() => {
    const seen = new Set<string>();
    const out: DbSearchResult[] = [];
    for (const r of results) {
      if (seen.has(r.session_id)) continue;
      if (machineFilter && r.machine !== machineFilter && !(r.source_machines ?? []).includes(machineFilter)) continue;
      seen.add(r.session_id); out.push(r);
    }
    return out;
  });
  function plain(snippet: string) { return snippet.replace(/<[^>]+>/g, "").replace(/\s+/g, " ").trim(); }
  function closeSearch() { searching = false; query = ""; }

  // ---- Conversation: opens at the latest message, scrolling up pages older ones in place.
  type Window = { revision: string; messages: DbMessage[]; scroll: number | null; older: boolean; newer: boolean };
  type Turn = { key: number; user?: DbMessage; steps: DbMessage[]; answer?: DbMessage; calls: number; ms?: number };
  const STEP = 50;
  let current = $state<Window | null>(null);
  let failed = $state(false);
  let loading = $state(false);
  let paging = $state<"older" | "newer" | null>(null);
  let pageFailed = $state<"older" | "newer" | null>(null);
  let pane: HTMLElement;
  const cache = new Map<string, Window>();
  let generation = 0;
  let retry = $state(0);
  let showInfo = $state(false);
  let metrics = $state<{ usage: SessionUsageResponse; timing: DbSessionTiming } | null>(null);
  let metricsError = $state(false);
  let metricsRequest: AbortController | undefined;
  const sessionUrl = (id: string) => "/api/v1/sessions/" + encodeURIComponent(id);
  const windowKey = () => JSON.stringify([selected, anchor]);
  const byOrdinal = (a: DbMessage, b: DbMessage) => a.ordinal - b.ordinal;
  $effect(() => {
    const id = selected, ordinal = anchor, seq = ++generation;
    void retry;
    const ctrl = new AbortController();
    current = null; failed = false; loading = Boolean(id); paging = null; pageFailed = null;
    metricsRequest?.abort(); metricsRequest = undefined; metrics = null; metricsError = false;
    if (!id) return;
    const key = JSON.stringify([id, ordinal]);
    const url = sessionUrl(id);
    const anchored = /^\d+$/.test(ordinal);
    async function read() {
      const session = await orvalFetch<DbSession>(url, { signal: ctrl.signal });
      if (seq === generation && !ctrl.signal.aborted) currentSession = session;
      const revision = session.transcript_revision;
      let entry = cache.get(key);
      if (!entry || !revision || entry.revision !== revision) {
        const params = new URLSearchParams({ limit: "80" });
        if (anchored) { params.set("around", ordinal); params.set("before", "40"); params.set("after", "39"); } else params.set("direction", "desc");
        if (revision) params.set("expected_revision", revision);
        const data = await orvalFetch<{ messages: DbMessage[]; transcript_revision?: string }>(url + "/messages?" + params, { signal: ctrl.signal });
        const messages = (data.messages ?? []).slice().sort(byOrdinal);
        entry = { revision: data.transcript_revision ?? revision ?? "", messages, scroll: null, older: (messages[0]?.ordinal ?? 0) > 0, newer: anchored };
      }
      if (seq !== generation || ctrl.signal.aborted) return;
      cache.delete(key); cache.set(key, entry);
      if (cache.size > 6) cache.delete(cache.keys().next().value!);
      current = entry; loading = false;
      if (showInfo) void inspect();
      await tick();
      if (seq !== generation || !pane) return;
      if (attention && !anchored) pane.scrollTop = 0;
      else if (entry.scroll !== null) pane.scrollTop = entry.scroll;
      else if (anchored) pane.querySelector(`[data-ordinal="${ordinal}"]`)?.scrollIntoView?.({ block: "center" });
      else pane.scrollTop = pane.scrollHeight;
      fill();
    }
    read().catch(async error => {
      if (ctrl.signal.aborted) return;
      if (error instanceof ApiError && error.status === 409) {
        cache.delete(key);
        try { await read(); return; } catch {}
      }
      if (!ctrl.signal.aborted) { failed = true; loading = false; }
    });
    return () => { ctrl.abort(); metricsRequest?.abort(); };
  });
  async function page(dir: "older" | "newer") {
    const entry = current, id = selected, key = windowKey(), seq = generation;
    if (!entry || !id || paging || !entry.messages.length || !(dir === "older" ? entry.older : entry.newer)) return;
    const msgs = entry.messages;
    const from = dir === "older" ? msgs[0]!.ordinal - 1 : msgs[msgs.length - 1]!.ordinal + 1;
    const params = new URLSearchParams({ limit: String(STEP), direction: dir === "older" ? "desc" : "asc", from: String(from) });
    if (entry.revision) params.set("expected_revision", entry.revision);
    paging = dir; pageFailed = null;
    try {
      const data = await orvalFetch<{ messages: DbMessage[] }>(sessionUrl(id) + "/messages?" + params, {});
      if (seq !== generation) return;
      const got = (data.messages ?? []).slice().sort(byOrdinal);
      const seen = new Set(msgs.map(msg => msg.ordinal));
      const fresh = got.filter(msg => !seen.has(msg.ordinal));
      const merged = dir === "older" ? [...fresh, ...msgs] : [...msgs, ...fresh];
      const next: Window = {
        ...entry, messages: merged,
        older: dir === "older" ? got.length > 0 && merged[0]!.ordinal > 0 : entry.older,
        newer: dir === "newer" ? got.length >= STEP : entry.newer,
      };
      const height = pane?.scrollHeight ?? 0, top = pane?.scrollTop ?? 0;
      cache.set(key, next); current = next;
      await tick();
      // Prepending must not move what the reader is looking at.
      if (dir === "older" && pane && seq === generation) pane.scrollTop = pane.scrollHeight - height + top;
    } catch (error) {
      if (seq !== generation) return;
      if (error instanceof ApiError && error.status === 409) { cache.delete(key); retry++; return; }
      pageFailed = dir;
    } finally {
      if (seq === generation) paging = null;
    }
    fill();
  }
  // A short transcript never scrolls, so keep paging until the pane is full or history ends.
  function fill() {
    if (pane && current?.older && !pageFailed && pane.scrollHeight <= pane.clientHeight + 50) void page("older");
  }
  function onScroll() {
    const entry = cache.get(windowKey());
    if (entry && pane) entry.scroll = pane.scrollTop;
    if (!pane || !current || pageFailed) return;
    if (pane.scrollTop < 300) void page("older");
    else if (pane.scrollHeight - pane.scrollTop - pane.clientHeight < 300) void page("newer");
  }
  // A turn is one user prompt, the intermediate steps, and the final reply.
  let turns = $derived.by((): Turn[] => {
    const out: Turn[] = [];
    let turn: Turn | null = null;
    let body: DbMessage[] = [];
    const flush = () => {
      if (!turn) return;
      const last = body[body.length - 1];
      const answered = last && last.role !== "user" && !isToolOnly(last) && !isEmptyMessage(last);
      if (answered) turn.answer = last;
      turn.steps = (answered ? body.slice(0, -1) : body).filter(msg => !isEmptyMessage(msg));
      turn.calls = turn.steps.reduce((n, msg) => n + (msg.tool_calls?.length ?? 0), 0) || turn.steps.length;
      const start = turn.user ?? body[0];
      if (start && last && start !== last) {
        const ms = Date.parse(last.timestamp) - Date.parse(start.timestamp);
        if (ms > 0) turn.ms = ms;
      }
      out.push(turn);
    };
    for (const msg of current?.messages ?? []) {
      if (msg.role === "user" && !msg.is_system) {
        flush();
        turn = { key: msg.ordinal, user: msg, steps: [], calls: 0 };
        body = [];
      } else {
        if (!turn) { turn = { key: msg.ordinal, steps: [], calls: 0 }; body = []; }
        body.push(msg);
      }
    }
    flush();
    return out;
  });
  // Transcripts carry no thinking duration, so estimate it as the gap since the previous message.
  let thinkingMs = $derived.by(() => {
    const out = new Map<number, number>();
    const msgs = current?.messages ?? [];
    for (let i = 1; i < msgs.length; i++) {
      const msg = msgs[i]!;
      if (!msg.has_thinking) continue;
      const gap = Date.parse(msg.timestamp) - Date.parse(msgs[i - 1]!.timestamp);
      if (gap > 0 && gap < 30 * 60 * 1000) out.set(msg.id, gap);
    }
    return out;
  });
  function stepsLabel(turn: Turn) {
    return turn.ms ? m.personal_desk_steps_duration({ count: turn.calls, duration: formatDuration(turn.ms) }) : m.personal_desk_steps({ count: turn.calls });
  }
  // Transcript view settings are shared with the session page's view menu.
  const BLOCK_LABELS: Record<BlockType, () => string> = {
    user: m.header_transcript_blocks_user,
    assistant: m.header_transcript_blocks_assistant,
    thinking: m.header_transcript_blocks_thinking,
    tool: m.header_transcript_blocks_tool,
    code: m.header_transcript_blocks_code,
    system: m.header_transcript_blocks_system,
    hook: m.header_transcript_blocks_hook,
  };
  let focused = $derived(ui.transcriptMode === "focused");
  let viewChanged = $derived(focused || ui.hasBlockFilters);
  // A hidden code fence still renders its expandable placeholder, as on the session page.
  const blockShown = (type: BlockType) => type === "code" || ui.isBlockVisible(type);
  function shown(message: DbMessage) { return !ui.hasBlockFilters || hasVisibleSegments(message, blockShown); }
  // Focused mode keeps only prompts and final answers, so the step list disappears.
  type Items = ReturnType<typeof buildDisplayItems>;
  function visibleItems(msgs: DbMessage[]): Items {
    if (focused || !msgs.length) return [];
    return buildDisplayItems(msgs).filter(item => item.kind === "tool-group" ? ui.isBlockVisible("tool") : item.kind === "message" && shown(item.message));
  }
  // A request_user_input call splits the steps: steps before it, the question card, steps after it.
  // Each step run is timed from the previous boundary (prompt or question) to its end.
  type Segment =
    | { kind: "steps"; key: number; items: Items; label: string; open: boolean }
    | { kind: "question"; key: number; set: QuestionSet };
  function segmentsOf(turn: Turn): Segment[] {
    const out: Segment[] = [];
    let run: DbMessage[] = [];
    let start: DbMessage | undefined = turn.user ?? turn.steps[0];
    const flushRun = (end: DbMessage | undefined) => {
      if (!run.length) return;
      const ms = start && end ? Date.parse(end.timestamp) - Date.parse(start.timestamp) : 0;
      const count = run.reduce((n, msg) => n + (msg.tool_calls?.length ?? 0), 0) || run.length;
      out.push({
        kind: "steps", key: run[0]!.ordinal, items: visibleItems(run),
        label: ms > 0 ? m.personal_desk_steps_duration({ count, duration: formatDuration(ms) }) : m.personal_desk_steps({ count }),
        open: run.some(msg => String(msg.ordinal) === anchor),
      });
      run = [];
    };
    for (const msg of turn.steps) {
      const set = parseQuestionSet(msg);
      if (set) {
        flushRun(msg);
        out.push({ kind: "question", key: msg.ordinal, set });
        start = msg;
      } else {
        run.push(msg);
      }
    }
    flushRun(turn.answer ?? turn.steps[turn.steps.length - 1]);
    return out;
  }
  // Questions stay visible in focused mode: they record a decision the user made.
  let questionsApart = $derived(ui.questionsOutsideSteps || focused);
  function toggleInfo() { showInfo = !showInfo; if (showInfo) void inspect(); }
  async function inspect() {
    if (!selected || metrics || (metricsRequest && !metricsRequest.signal.aborted)) return;
    const request = new AbortController(); metricsRequest = request; metricsError = false;
    const url = sessionUrl(selected);
    try {
      const [usage, timing] = await Promise.all([
        orvalFetch<SessionUsageResponse>(url + "/usage", { signal: request.signal }),
        orvalFetch<DbSessionTiming>(url + "/timing", { signal: request.signal }),
      ]);
      if (!request.signal.aborted) metrics = { usage, timing };
    } catch { if (!request.signal.aborted) metricsError = true; } finally { if (metricsRequest === request) metricsRequest = undefined; }
  }
  function money(microdollars: number | undefined) {
    const usd = (microdollars ?? 0) / 1e6;
    return "$" + usd.toFixed(usd < 1 ? 3 : 2);
  }
  const num = (value: number | undefined) => (value ?? 0).toLocaleString();
</script>
{#snippet provider(agent: string)}
  {@const id = harness(agent)}
  {#if id}<HarnessIcon harness={id} size={14} decorative class="harness" />{:else}<span class="dot" style:background={agentColor(agent)} aria-hidden="true"></span>{/if}
{/snippet}
{#snippet row(item: DbSession)}
  {@const status = getSessionStatus(item)}
  <button class="row" aria-current={selected===item.id?"page":undefined} onclick={()=>select(item.id)} title="{agentLabel(item.agent)} · {machineLabel(item.machine)} · {item.project}">
    <StatusDot {status} label={sessionStatusLabel(status)} size={6} />
    {@render provider(item.agent)}
    <span class="name">{title(item)}</span>
    <small>{formatRelativeTime(when(item))}</small>
  </button>
{/snippet}
{#snippet hit(item: DbSearchResult)}
  <button class="row hit" aria-current={selected===item.session_id?"page":undefined} onclick={()=>select(item.session_id, item.ordinal)} title="{agentLabel(item.agent)} · {item.machine} · {item.project}">
    {@render provider(item.agent)}
    <span class="name">{item.name || item.project || item.session_id}</span>
    <small>{formatRelativeTime(item.session_ended_at)}</small>
    <small class="snippet">{plain(item.snippet)}</small>
  </button>
{/snippet}
{#snippet entryOf(message: DbMessage)}
  {@const parts = message.role === "user" ? parseGoalParts(message.content) : null}
  {#if parts}
    {#each parts as part}
      {#if part.kind === "goal"}
        <GoalCard goal={part.value} />
      {:else}
        <MessageContent {message} bodyText={cleanCodexMarkup(part.value)} session={own} allowMutations={false} />
      {/if}
    {/each}
  {:else}
    <MessageContent message={readable(message)} session={own} allowMutations={false} thinkingMs={thinkingMs.get(message.id)} />
  {/if}
{/snippet}
{#snippet stepList(items: Items)}
  {#each items as item (item.ordinals[0])}
    {#if item.kind==="tool-group"}
      <div data-ordinal={item.ordinals[0]}><ToolCallGroup messages={item.messages} timestamp={item.timestamp} {thinkingMs} /></div>
    {:else if item.kind==="message"}
      <div class="step-text" data-ordinal={item.message.ordinal}>{@render entryOf(item.message)}</div>
    {/if}
  {/each}
{/snippet}
<ThreeColumnLayout>
  {#snippet sidebar()}
    <nav class="desk-nav" aria-label={m.nav_sessions()}>
      <header class="head">
        {#if searching}
          <div class="query">
            <SearchInput bind:value={query} autofocus placeholder={m.filter_dropdown_search()} ariaLabel={m.personal_desk_search()} clearLabel={m.command_palette_clear_search()} size="sm" block onkeydown={(event)=>{if(event.key==="Escape")closeSearch()}} />
          </div>
          <IconButton size="sm" ariaLabel={m.personal_desk_close_search()} title={m.personal_desk_close_search()} onclick={closeSearch}><XIcon size="14" strokeWidth="2" aria-hidden="true" /></IconButton>
        {:else}
          <h2>{m.nav_personal_desk()}</h2>
          <Menu>
            <MenuTrigger class="icon-trigger" ariaLabel={m.personal_desk_filter()} title={m.personal_desk_filter()}>
              <FunnelIcon size="14" strokeWidth="2" aria-hidden="true" />
              {#if sidebarFiltered}<span class="badge" aria-hidden="true"></span>{/if}
            </MenuTrigger>
            <MenuContent ariaLabel={m.personal_desk_filter()}>
              <MenuRadioGroup value={sortMode} onchange={(next)=>setSort(next)} ariaLabel={m.personal_desk_sort()}>
                <MenuRadioItem value="recent" textValue={m.personal_desk_sort_recent()}>{m.personal_desk_sort_recent()}</MenuRadioItem>
                <MenuRadioItem value="count" textValue={m.personal_desk_sort_count()}>{m.personal_desk_sort_count()}</MenuRadioItem>
                <MenuRadioItem value="name" textValue={m.personal_desk_sort_name()}>{m.personal_desk_sort_name()}</MenuRadioItem>
              </MenuRadioGroup>
              <MenuSeparator />
              <MenuRadioGroup value={machineFilter} onchange={(next)=>filterMachine(next)} ariaLabel={m.personal_desk_all_devices()}>
                <MenuRadioItem value="" textValue={m.personal_desk_all_devices()}>{m.personal_desk_all_devices()}</MenuRadioItem>
                {#each machineOptions as facet (facet.name)}
                  <MenuRadioItem value={facet.name} textValue={machineLabel(facet.name)}><span class="option"><span>{machineLabel(facet.name)}</span><small>{facet.session_count}</small></span></MenuRadioItem>
                {/each}
              </MenuRadioGroup>
              <MenuSeparator />
              <div class="menu-heading" role="presentation">{m.personal_desk_recent()}</div>
              <MenuRadioGroup value={String(recentN)} onchange={(next)=>setRecentN(next)} ariaLabel={m.personal_desk_recent()}>
                {#each RECENT_SIZES as size (size)}<MenuRadioItem value={String(size)} closeOnSelect={false} textValue={String(size)}>{size}</MenuRadioItem>{/each}
              </MenuRadioGroup>
              <MenuSeparator />
              <div class="menu-heading" role="presentation">{m.sidebar_filters_activity()}</div>
              {#each ACTIVITY as option (option.key)}
                <MenuItem checked={activity[option.key]} closeOnSelect={false} onselect={()=>toggleActivity(option.key)} textValue={option.label()}>
                  {#snippet icon()}{#if activity[option.key]}<CheckIcon size="12" strokeWidth="2.2" />{/if}{/snippet}
                  {option.label()}
                </MenuItem>
              {/each}
            </MenuContent>
          </Menu>
          <IconButton size="sm" ariaLabel={m.personal_desk_search()} title={m.personal_desk_search()} onclick={()=>searching=true}><SearchIcon size="14" strokeWidth="2" aria-hidden="true" /></IconButton>
        {/if}
      </header>
      {#if machineFilter}
        <button class="chip" title={m.personal_desk_clear_device()} onclick={()=>filterMachine("")}><span class="name">{machineLabel(machineFilter)}</span><XIcon size="12" strokeWidth="2" aria-hidden="true" /></button>
      {/if}
      <DeskApprovals {machineLabel} openEvent={openAttention} />
      {#if facetsFailed}<button class="plain" onclick={()=>facetsRetry++}>{m.shared_retry()}</button>{/if}
      {#if searchActive}
        <div class="hits" aria-busy={searchState==="loading"}>
          {#each hits as item (item.session_id)}{@render hit(item)}{/each}
          {#if searchState==="failed"}<button class="plain" onclick={()=>searchRetry++}>{m.shared_retry()}</button>
          {:else if searchState==="done" && !hits.length}<p class="empty">{m.command_palette_no_results()}</p>{/if}
        </div>
      {:else}
        <div class="tree">
          <Disclosure variant="plain" class="provider recent" open={recentOpen} ontoggle={(open)=>setRecentOpen(open)}>
            {#snippet summary()}<span class="label"><ClockIcon size="14" strokeWidth="1.75" aria-hidden="true" /><span class="name">{m.personal_desk_recent()}</span></span>{/snippet}
            {#snippet meta()}<span class="recent-meta">{#if recentLive}<StatusDot status="working" label={sessionStatusLabel("working")} size={6} />{/if}<small>{recentShown.length}</small></span>{/snippet}
            <div class="rows">
              {#each recentShown as item (item.id)}{@render row(item)}{/each}
              {#if recentFailed}<button class="plain" onclick={()=>recentRetry++}>{m.shared_retry()}</button>{/if}
            </div>
          </Disclosure>
          {#each agents as agent (agent.name)}
            {@const entry = providerRows[agent.name]}
            <Disclosure variant="plain" class="provider" open={agent.name===openAgent} ontoggle={(open)=>{if(open)loadAgent(agent.name)}}>
              {#snippet summary()}<span class="label">{@render provider(agent.name)}<span class="name">{agentLabel(agent.name)}</span></span>{/snippet}
              {#snippet meta()}<small>{agent.session_count}</small>{/snippet}
              <div class="projects" aria-busy={entry?.loading ?? false}>
                {#each visibleProjects(agent.name) as project (project.name)}
                  {@const rows = projectRows[projectKey(agent.name, project.name)]}
                  {@const stale = staleHours(rows?.sessions ?? [])}
                  <Disclosure variant="plain" class="project" open={agent.name===openAgent && project.name===openProject} ontoggle={(open)=>{if(open)loadProject(agent.name, project.name)}}>
                    {#snippet summary()}<span class="label"><FolderIcon size="14" strokeWidth="1.75" aria-hidden="true" /><span class="name">{project.name || "—"}</span></span>{/snippet}
                    {#snippet meta()}{#if stale}<small class="stale">{m.personal_desk_confirmed_hours({ hours: stale })}</small>{:else}<small>{project.session_count}</small>{/if}{/snippet}
                    <div class="rows" aria-busy={rows?.loading ?? false}>
                      {#each rows?.sessions ?? [] as item (item.id)}{@render row(item)}{/each}
                      {#if rows?.failed}<button class="plain" onclick={()=>loadProject(agent.name, project.name, Boolean(rows?.cursor))}>{m.shared_retry()}</button>
                      {:else if rows?.cursor}<button class="plain more" disabled={rows.loading} onclick={()=>loadProject(agent.name, project.name, true)}>{m.personal_desk_load_more()}</button>{/if}
                    </div>
                  </Disclosure>
                {/each}
                {#if entry?.failed}<button class="plain" onclick={()=>loadAgent(agent.name)}>{m.shared_retry()}</button>
                {:else if entry && entry.shown < entry.projects.length}<button class="plain more" onclick={()=>loadAgent(agent.name, true)}>{m.personal_desk_load_more()}</button>{/if}
              </div>
            </Disclosure>
          {/each}
        </div>
        <button class="plain more enable" onclick={()=>router.navigate("settings",{panel:"personal"})}>{m.personal_desk_enable_providers()}</button>
      {/if}
    </nav>
  {/snippet}
  {#snippet content()}
    <section class="pane" bind:this={pane} onscroll={onScroll} aria-busy={loading} aria-label={m.nav_sessions()}>
      {#if !selected && !attention}
        <!-- Nothing open: the same analytics overview the upstream session page shows. -->
        <AnalyticsPage />
      {:else if loading && !current && !attention}
        <div class="pane-state"><LoadingState align="center" label={m.message_list_loading()} /></div>
      {/if}
      {#if own}
        <header class="conv-head">
          <div class="conv-bar">
            <div class="conv-title">
              <h2>{title(own)}</h2>
              <span class="conv-meta">{@render provider(own.agent)}<span class="name">{agentLabel(own.agent)} · {machineLabel(own.machine)} · {m.personal_desk_meta_messages({ count: own.message_count })}</span></span>
            </div>
            {#key selected}
              <SessionControlPanel session={selected} {machineLabel} linkedRunId={linkedRun.event === attention ? linkedRun.run : ""}
                onAvailability={(id, available) => { readOnlySession = available ? "" : id; }}
                openMessage={(ordinal) => select(selected, ordinal)} openEvent={openAttention} />
            {/key}
            <Menu align="end">
              <MenuTrigger class="icon-trigger" ariaLabel={m.header_view_menu_label()} title={m.header_view_menu_label()}>
                <LayoutListIcon size="16" strokeWidth="2" aria-hidden="true" />
                {#if viewChanged}<span class="badge" aria-hidden="true"></span>{/if}
              </MenuTrigger>
              <MenuContent ariaLabel={m.header_view_menu_label()}>
                <div class="menu-heading" role="presentation">{m.header_view_mode_heading()}</div>
                <MenuRadioGroup value={ui.transcriptMode} onchange={(next)=>ui.setTranscriptMode(next as TranscriptMode)} ariaLabel={m.header_view_mode_heading()}>
                  <MenuRadioItem value="normal" closeOnSelect={false} textValue={m.header_view_mode_normal()}>{m.header_view_mode_normal()}</MenuRadioItem>
                  <MenuRadioItem value="focused" closeOnSelect={false} textValue={m.header_view_mode_focused()}>{m.header_view_mode_focused()}</MenuRadioItem>
                </MenuRadioGroup>
                <MenuSeparator />
                <div class="menu-heading" role="presentation">{m.header_transcript_visibility()}</div>
                {#each ALL_BLOCK_TYPES as block (block)}
                  <MenuItem checked={ui.isBlockVisible(block)} closeOnSelect={false} onselect={()=>ui.toggleBlock(block)} textValue={BLOCK_LABELS[block]()}>
                    {#snippet icon()}{#if ui.isBlockVisible(block)}<CheckIcon size="12" strokeWidth="2.2" />{/if}{/snippet}
                    {BLOCK_LABELS[block]()}
                  </MenuItem>
                {/each}
                <MenuSeparator />
                <MenuItem closeOnSelect={false} disabled={!ui.hasBlockFilters} onselect={()=>ui.showAllBlocks()}>{m.header_transcript_show_all()}</MenuItem>
                <MenuSeparator />
                <MenuItem checked={ui.questionsOutsideSteps} closeOnSelect={false} onselect={()=>ui.toggleQuestionsOutsideSteps()} textValue={m.personal_desk_questions_outside_steps()}>
                  {#snippet icon()}{#if ui.questionsOutsideSteps}<CheckIcon size="12" strokeWidth="2.2" />{/if}{/snippet}
                  {m.personal_desk_questions_outside_steps()}
                </MenuItem>
              </MenuContent>
            </Menu>
            <IconButton size="sm" ariaLabel={m.personal_desk_info()} title={m.personal_desk_info()} onclick={toggleInfo}><InfoIcon size="16" strokeWidth="2" aria-hidden="true" /></IconButton>
          </div>
          {#if showInfo}
            <div class="info">
              {#if metrics}
                <dl>
                  {#if metrics.usage?.has_cost}<div><dt>{m.personal_desk_cost()}</dt><dd>{money(metrics.usage.cost?.microdollars)}</dd></div>{/if}
                  <div><dt>{m.personal_desk_output_tokens()}</dt><dd>{num(metrics.usage?.total_output_tokens)}</dd></div>
                  <div><dt>{m.personal_desk_peak_context()}</dt><dd>{num(metrics.usage?.peak_context_tokens)}</dd></div>
                  <div><dt>{m.personal_desk_duration()}</dt><dd>{formatDuration(metrics.timing?.total_duration_ms ?? 0)}</dd></div>
                  <div><dt>{m.personal_desk_tool_calls()}</dt><dd>{num(metrics.timing?.tool_call_count)}</dd></div>
                  {#if metrics.usage?.models?.length}<div><dt>{m.personal_desk_models()}</dt><dd>{metrics.usage.models.join(", ")}</dd></div>{/if}
                </dl>
              {:else if metricsError}<button class="plain" onclick={inspect}>{m.shared_retry()}</button>
              {:else}<p class="status" aria-busy="true">…</p>{/if}
            </div>
          {/if}
        </header>
      {/if}
      {#if attention}
        {#key attention}
          <div class="control-context">
            <DeskApprovals {machineLabel} eventId={attention} session={selected} openEvent={openAttention}
              onLinkedRun={(event, run) => { linkedRun = { event, run }; }} />
          </div>
        {/key}
      {:else if own}
        {#key selected}
          <div class="control-context"><DeskApprovals {machineLabel} session={selected} openEvent={openAttention} /></div>
        {/key}
      {/if}
      {#if failed}<button class="plain status" onclick={()=>retry++}>{m.shared_retry()}</button>{/if}
      {#if current}
        <div class="feed">
          {#if pageFailed==="older"}<button class="plain status" onclick={()=>{pageFailed=null;void page("older")}}>{m.shared_retry()}</button>
          {:else if paging==="older"}<p class="status" aria-busy="true">…</p>
          {:else if current.older}<button class="load-older" onclick={()=>void page("older")}>{m.personal_desk_load_older()}</button>{/if}
          {#each turns as turn (JSON.stringify([selected, turn.key]))}
            {@const segments = segmentsOf(turn).filter(seg => seg.kind === "question" || seg.items.length)}
            <div class="turn">
              {#if turn.user && shown(turn.user)}<div class="user" data-ordinal={turn.user.ordinal}>{@render entryOf(turn.user)}</div>{/if}
              {#if questionsApart}
                {#each segments as seg (seg.key)}
                  {#if seg.kind === "question"}<QuestionCard set={seg.set} ordinal={seg.key} />
                  {:else}
                    <Disclosure variant="plain" class="steps" title={seg.label} open={seg.open}>
                      <div class="step-list">{@render stepList(seg.items)}</div>
                    </Disclosure>
                  {/if}
                {/each}
              {:else if segments.length}
                <Disclosure variant="plain" class="steps" title={stepsLabel(turn)} open={turn.steps.some(step=>String(step.ordinal)===anchor)}>
                  <div class="step-list">
                    {#each segments as seg (seg.key)}
                      {#if seg.kind === "question"}<QuestionCard set={seg.set} ordinal={seg.key} />{:else}{@render stepList(seg.items)}{/if}
                    {/each}
                  </div>
                </Disclosure>
              {/if}
              {#if turn.answer && shown(turn.answer)}
                <div class="answer" data-ordinal={turn.answer.ordinal}>{@render entryOf(turn.answer)}</div>
                <p class="stamp">{formatTimestamp(turn.answer.timestamp, ui.alwaysShowYear)}</p>
              {/if}
            </div>
          {/each}
          {#if pageFailed==="newer"}<button class="plain status" onclick={()=>{pageFailed=null;void page("newer")}}>{m.shared_retry()}</button>
          {:else if paging==="newer"}<p class="status" aria-busy="true">…</p>{/if}
          {#if own && !current.newer && readOnlySession === selected}<p class="readonly">{m.personal_desk_readonly({ provider: agentLabel(own.agent) })}</p>{/if}
        </div>
      {/if}
    </section>
  {/snippet}
</ThreeColumnLayout>
<style>
  /* Sidebar: the page tone, so the white reading pane reads as the main surface. */
  .desk-nav {display:flex;flex-direction:column;gap:2px;flex:1;min-height:0;overflow:auto;padding:12px 10px 16px;background:var(--bg-primary)}
  .head {display:flex;align-items:center;gap:4px;min-height:32px;padding:0 4px 8px}
  .head h2 {flex:1;min-width:0;margin:0;font-size:15px;font-weight:600}
  .query {flex:1;min-width:0}
  :is(.head,.conv-bar) :global(.icon-trigger) {position:relative;display:inline-flex;align-items:center;justify-content:center;width:28px;height:28px;padding:0;border:0;border-radius:var(--radius-sm);background:none;color:var(--text-muted)}
  :is(.head,.conv-bar) :global(.icon-trigger:hover) {background:var(--bg-surface-hover);color:var(--text-primary)}
  .badge {position:absolute;top:5px;right:5px;width:6px;height:6px;border-radius:50%;background:var(--accent-blue)}
  .chip {display:inline-flex;align-self:flex-start;align-items:center;gap:4px;max-width:100%;margin:0 4px 8px;padding:2px 8px;font-size:12px;border:1px solid var(--border-default);border-radius:999px;background:var(--bg-surface);color:var(--text-secondary)}
  .option {display:flex;justify-content:space-between;gap:1rem;width:100%}
  /* Block-level flex so long project names shrink and ellipsize instead of widening the sidebar. */
  .label {display:flex;flex:1;align-items:center;gap:8px;min-width:0;overflow:hidden}
  .label .name {flex:1;min-width:0}
  .label :global(svg) {flex:none;color:var(--text-muted)}
  .projects {padding-inline-start:12px}
  .rows {padding-inline-start:14px}
  .desk-nav :is(.row,.plain) {display:grid;align-items:center;width:100%;padding:5px 8px;text-align:start;font-size:13px;background:none;border:0;color:inherit;border-radius:var(--radius-sm)}
  .desk-nav .row:hover {background:var(--bg-surface-hover)}
  .row {grid-template-columns:auto auto minmax(0,1fr) auto;gap:8px}
  .row.hit {grid-template-columns:auto minmax(0,1fr) auto}
  .recent-meta {display:inline-flex;align-items:center;gap:6px}
  .menu-heading {padding:6px 10px 2px;font-size:11px;font-weight:600;color:var(--text-muted)}
  .hit .snippet {grid-column:2 / -1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .hits {margin-top:4px}
  .more {opacity:.72;font-size:12px}
  .enable {margin-top:8px}
  .empty {margin:.75rem .6rem;opacity:.6}
  .name {overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .dot {width:.5rem;height:.5rem;margin-inline:.2rem;border-radius:50%;flex:none}
  :global(.harness) {flex:none}
  .desk-nav button[aria-current="page"] {background:var(--bg-inset);font-weight:600}
  small {opacity:.72;font-size:11px;font-variant-numeric:tabular-nums}
  .stale {opacity:1;color:var(--accent-amber-ink)}

  /* Reading pane. It restores its own offset when older pages are prepended. */
  .pane {flex:1;min-height:0;min-width:0;overflow:auto;overflow-anchor:none;background:var(--bg-surface);container:reader / inline-size}
  /* Centre the empty and loading states in the pane, as the upstream message list does. */
  .pane-state {display:flex;align-items:center;justify-content:center;height:100%}
  .conv-head {position:sticky;top:0;z-index:2;background:var(--bg-surface);border-bottom:1px solid var(--border-muted)}
  .conv-bar {display:flex;align-items:center;gap:12px;padding:14px 28px 12px}
  .control-context {margin-inline:28px}
  @container reader (max-width:640px) {
    .conv-bar {gap:4px;padding-inline:12px}
    .control-context {margin-inline:12px}
  }
  .conv-title {flex:1;min-width:0;display:flex;flex-direction:column;gap:2px}
  .conv-title h2 {margin:0;font-size:17px;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .conv-meta {display:inline-flex;align-items:center;gap:6px;min-width:0;font-size:13px;color:var(--text-muted)}
  .info {margin:0 28px 12px;padding:10px 12px;border:1px solid var(--border-muted);border-radius:var(--radius-md);background:var(--bg-primary)}
  .info dl {display:grid;grid-template-columns:repeat(auto-fill,minmax(9rem,1fr));gap:.5rem 1rem;margin:0}
  .info dt {font-size:12px;color:var(--text-muted)}
  .info dd {margin:0;font-variant-numeric:tabular-nums;overflow-wrap:anywhere}
  .pane .plain {display:block;margin:12px auto;background:none;border:0;color:var(--accent-blue);font-size:13px}
  .feed {max-width:820px;margin:0 auto;padding:8px 28px 24px}
  .load-older {display:block;margin:12px auto 4px;padding:2px 8px;background:none;border:0;color:var(--accent-blue);font-size:13px;cursor:pointer}
  .load-older:hover {text-decoration:underline}
  .status {text-align:center;color:var(--text-muted);margin:12px 0}
  .turn {display:flex;flex-direction:column;gap:10px;margin:20px 0 28px}
  .feed :global(.message-header) {display:none}
  .feed :global(.message) {border-left:0 !important;background:transparent !important;padding:0;border-radius:0}
  .user {display:flex;justify-content:flex-end}
  .user :global(.message) {max-width:80%;padding:8px 14px !important;border-radius:14px !important;background:var(--bg-inset) !important}
  .turn :global(.steps) {font-size:13px;color:var(--text-secondary)}
  .step-list {display:flex;flex-direction:column;gap:6px;margin:4px 0 0 22px}
  /* Each tool call is one row in a ruled list, as in the mockup. */
  .step-list :global(.tool-group) {background:transparent;border-left:0;border-radius:0;padding:0}
  .step-list :global(.tool-group-header) {display:none}
  .step-list :global(.tool-group-body) {border-bottom:1px solid var(--border-muted)}
  .step-list :global(.tool-block) {background:transparent;border-left:0;border-radius:0;border-top:1px solid var(--border-muted)}
  .step-list :global(.tool-header) {padding-block:6px;font-size:13px}
  .step-list :global(.tool-label) {font-size:12px;font-weight:600;color:var(--text-primary)}
  /* Thinking and parallel runs sit in the same flat list instead of tinted cards. */
  .step-list :global(.thinking-block) {background:transparent !important;border-left:0 !important;border-top:1px solid var(--border-muted)}
  .step-list :global(.parallel-group) {border-left:0;border-top:1px solid var(--border-muted)}
  .step-list :global(.parallel-group .tool-block) {border-top:0}
  .step-list :global(.pg-header) {padding:6px 10px 2px;font-size:12px;color:var(--text-muted)}
  .step-text {color:var(--text-secondary)}
  .stamp {margin:0;font-size:12px;color:var(--text-muted)}
  .readonly {text-align:center;font-size:12px;color:var(--text-muted);margin:28px 0 8px}
  @media(max-width:760px){.conv-bar{padding:12px 16px}.info{margin:0 16px 12px}.feed{padding:8px 16px 20px}}
</style>
