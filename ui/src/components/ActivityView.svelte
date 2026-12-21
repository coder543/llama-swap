<script lang="ts">
  import { untrack } from "svelte";
  import { ChartNoAxesCombined, Table2 } from "@lucide/svelte";
  import type { ActivityDiagnostics, ActivityLogEntry, ActivityStatsData, ActivityOverview, ActivityWindow, RecordedActivityModel } from "../lib/types";
  import { activityRevision, getActivity, getActivityStats, getRecordedActivityModels, getActivityDiagnostics, getActivityOverview, inflightRequestEntries } from "../stores/api";
  import { connectionState } from "../stores/theme";
  import { persistentStore } from "../stores/persistent";
  import {
    emptyActivityFilters,
    normalizeActivityFilters,
    type ActivityFilters,
  } from "../lib/activityFilters";
  import ActivityGraphs from "./ActivityGraphs.svelte";
  import ActivityDiagnosticGraphs from "./ActivityDiagnosticGraphs.svelte";
  import ActivityStats from "./ActivityStats.svelte";
  import ActivityTable from "./ActivityTable.svelte";
  import SegmentedControl from "./SegmentedControl.svelte";
  import ActivityModelFilter from "./ActivityModelFilter.svelte";
  import * as Tabs from "$lib/components/ui/tabs/index.js";

  let { modelId }: { modelId?: string } = $props();
  const storagePrefix = untrack(() => modelId ? "model-detail" : "activity");
  const preferencePrefix = storagePrefix === "activity" ? "activity" : "model-detail-activity";

  const windows = [
    { label: "1h", value: "1h" },
    { label: "12h", value: "12h" },
    { label: "24h", value: "24h" },
    { label: "7d", value: "7d" },
    { label: "30d", value: "30d" },
  ] as const;
  const storedWindow = persistentStore<ActivityWindow>(`${preferencePrefix}-graph-window`, "7d");
  const selectedWindow = $derived(windows.find((window) => window.value === $storedWindow)?.value ?? "7d");
  const windowIndex = $derived(windows.findIndex((window) => window.value === selectedWindow));
  const selectedModels = persistentStore<string[]>("activity-models", []);
  const storedPageSize = persistentStore<number>(`${preferencePrefix}-page-size`, 25);
  const storedFilters = persistentStore<ActivityFilters>(`${preferencePrefix}-filters`, emptyActivityFilters());

  const modelScope = $derived(modelId ? [modelId] : $selectedModels);

  let tab = $state("table");
  let overview = $state<ActivityOverview | null>(null);
  let diagnostics = $state<ActivityDiagnostics | null>(null);
  let recordedModels = $state<RecordedActivityModel[]>([]);
  let recordedRevision = -1;
  let graphError = $state(false);
  let graphPending = $state(false);
  let rows = $state<ActivityLogEntry[]>([]);
  let stats = $state<ActivityStatsData | null>(null);
  let statsFailed = $state(false);
  let statsRevision: number | null = null;
  let page = $state(1);
  let limit = $state($storedPageSize);
  let sort = $state("id");
  let order = $state<"asc" | "desc">("desc");
  let total = $state(0);
  let totalPages = $state(0);
  // svelte-ignore state_referenced_locally
  let filters = $state<ActivityFilters>(normalizeActivityFilters($storedFilters));
  let requestID = 0;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let lastRefresh = 0;

  function cancelScheduledRefresh() {
    if (refreshTimer !== null) clearTimeout(refreshTimer);
    refreshTimer = null;
  }

  // Graphs already include historical models. In the table, defer this
  // query until the user opens the filter so the first page stays fast.
  async function refreshRecordedModels() {
    const revision = $activityRevision;
    if (recordedRevision === revision) return;
    const models = await getRecordedActivityModels();
    if (recordedRevision >= revision) return;
    recordedModels = models;
    recordedRevision = revision;
  }

  // The cards cover all activity. Paging, sorting and filtering don't change
  // them, and a slow response must never overwrite a newer revision.
  async function refreshStats(revision: number) {
    if (revision === statsRevision) return;
    statsRevision = revision;
    statsFailed = false;
    try {
      const data = await getActivityStats();
      if (statsRevision === revision) stats = data;
    } catch (error) {
      if (statsRevision !== revision) return;
      statsRevision = null;
      statsFailed = true;
      console.error("Failed to refresh activity stats:", error);
    }
  }

  async function refreshActivity() {
    cancelScheduledRefresh();
    lastRefresh = Date.now();
    const id = ++requestID;
    const revision = $activityRevision;
    seenRevision = revision;

    if (tab !== "table") {
      graphPending = true;
      try {
        const data = tab === "diagnostics"
          ? await getActivityDiagnostics(selectedWindow, modelScope)
          : await getActivityOverview(selectedWindow, modelScope);
        if (id !== requestID) return;
        if ("prompt_sizes" in data) diagnostics = data;
        else overview = data;
        recordedModels = data.recorded_models;
        recordedRevision = revision;
        graphError = false;
      } catch (error) {
        if (id !== requestID) return;
        graphError = true;
        console.error("Failed to refresh activity graphs:", error);
      } finally {
        if (id === requestID) graphPending = false;
      }
      return;
    }

    try {
      const activity = await getActivity({ page, limit, sort, order, filters, modelScope });
      if (id !== requestID) return;
      rows = activity.data;
      total = activity.total;
      totalPages = activity.total_pages;
    } catch (error) {
      if (id === requestID) console.error("Failed to refresh activity:", error);
    } finally {
      // Render the recent requests before starting the histogram scan.
      if (!modelId && id === requestID) void refreshStats(revision);
    }
  }

  function scheduleRefresh() {
    if (refreshTimer !== null) return;
    const wait = Math.max(0, 1000 - (Date.now() - lastRefresh));
    refreshTimer = setTimeout(refreshActivity, wait);
  }

  $effect(() => {
    if ($connectionState !== "connected") return;
    modelScope;
    const showingGraphs = tab !== "table";
    if (showingGraphs) {
      selectedWindow;
      graphError = false;
    } else {
      page;
      limit;
      sort;
      order;
      filters;
    }
    untrack(refreshActivity);
    const timer = showingGraphs ? setInterval(scheduleRefresh, 60_000) : undefined;
    return () => {
      requestID++;
      graphPending = false;
      cancelScheduledRefresh();
      clearInterval(timer);
    };
  });

  let seenRevision = $activityRevision;
  $effect(() => {
    if ($connectionState !== "connected") return;
    const revision = $activityRevision;
    untrack(() => {
      if (revision === seenRevision) return;
      seenRevision = revision;
      if (tab === "graphs" || (tab === "table" && page === 1)) scheduleRefresh();
    });
  });
</script>

<Tabs.Root bind:value={tab} class="gap-4 pb-6">
  <div class="border-border flex flex-wrap items-center justify-between gap-x-4 gap-y-3 border-b pb-3">
    <Tabs.List aria-label="Activity views">
      <Tabs.Trigger value="table"><Table2 class="size-4" /> Table</Tabs.Trigger>
      <Tabs.Trigger value="graphs"><ChartNoAxesCombined class="size-4" /> Graphs</Tabs.Trigger>
      <Tabs.Trigger value="diagnostics">Diagnostics</Tabs.Trigger>
    </Tabs.List>

    <div class="flex flex-wrap items-center gap-2">
      {#if tab !== "table"}
        <SegmentedControl items={windows} selected={windowIndex} onSelect={(index) => storedWindow.set(windows[index].value)} />
      {/if}

      {#if !modelId}
        <ActivityModelFilter
          {recordedModels}
          onOpen={refreshRecordedModels}
          selected={$selectedModels}
          onChange={(next) => {
            selectedModels.set(next);
            page = 1;
          }}
        />
      {/if}
    </div>
  </div>

  <Tabs.Content value="graphs" aria-busy={graphPending}>
    {#if overview}
      {#if graphError || $connectionState !== "connected"}
        <p class="text-muted-foreground mb-3 text-sm" role="status">Showing the last available activity data.</p>
      {/if}
      <ActivityGraphs {overview} showModelBreakdown={!modelId} />
    {:else}
      <p class="border-border text-muted-foreground rounded-xl border p-6 text-sm" role="status">
        {graphError || $connectionState === "disconnected" ? "Activity graphs are unavailable." : "Loading activity graphs…"}
      </p>
    {/if}
  </Tabs.Content>

  <Tabs.Content value="diagnostics" aria-busy={graphPending}>
    {#if diagnostics}
      {#if graphError || $connectionState !== "connected"}
        <p class="text-muted-foreground mb-3 text-sm" role="status">Showing the last available activity data.</p>
      {/if}
      <ActivityDiagnosticGraphs data={diagnostics} compareModels={!modelId} />
    {:else}
      <p class="border-border text-muted-foreground rounded-xl border p-6 text-sm" role="status">
        {graphError || $connectionState === "disconnected" ? "Activity diagnostics are unavailable." : "Loading activity diagnostics…"}
      </p>
    {/if}
  </Tabs.Content>

  <Tabs.Content value="table">
    {#if !modelId}
      <div class="mb-4">
        <ActivityStats {stats} failed={statsFailed} />
      </div>
    {/if}

    <ActivityTable
      metrics={rows}
      inflightRequests={$inflightRequestEntries.filter((request) => !modelScope.length || modelScope.includes(request.model))}
      {storagePrefix}
      showModelColumn={!modelId}
      showPagination={true}
      {page}
      {limit}
      {total}
      {totalPages}
      onPageChange={(next) => page = next}
      onPageSizeChange={(next) => {
        limit = next;
        page = 1;
        storedPageSize.set(next);
      }}
      {sort}
      {order}
      onSortChange={(nextSort, nextOrder) => {
        sort = nextSort;
        order = nextOrder;
        page = 1;
      }}
      {filters}
      onFiltersChange={(next) => {
        filters = next;
        page = 1;
        storedFilters.set(next);
      }}
      compact={!!modelId}
      title={modelId ? "Recent Activity" : undefined}
      cardClass={modelId ? undefined : "min-h-[30rem] overflow-auto"}
      emptyMessage={modelId ? "No activity recorded for this model" : "No activity recorded"}
    />
  </Tabs.Content>
</Tabs.Root>
