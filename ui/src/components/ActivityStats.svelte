<script lang="ts">
  import type { ActivityStatsData } from "../lib/types";
  import { persistentStore } from "../stores/persistent";
  import { promptCountHint } from "../lib/activityExport";
  import TokenHistogram from "./TokenHistogram.svelte";
  import { ChevronDown, X } from "@lucide/svelte";
  import * as Card from "$lib/components/ui/card/index.js";
  import { Button } from "$lib/components/ui/button/index.js";

  interface Props {
    stats: ActivityStatsData | null;
    failed: boolean;
  }

  let { stats, failed }: Props = $props();

  const nf = new Intl.NumberFormat();
  const histogramCollapsed = persistentStore<boolean>("activity-histogram-collapsed", false);
</script>

<Card.Root class="relative p-3">
  <Button
    variant="ghost"
    size="icon-xs"
    class="text-muted-foreground absolute right-2 top-2 rounded-full"
    onclick={() => ($histogramCollapsed = !$histogramCollapsed)}
    title={$histogramCollapsed ? "Show histograms" : "Hide histograms"}
  >
    {#if $histogramCollapsed}
      <ChevronDown />
    {:else}
      <X />
    {/if}
  </Button>
  {#if !$histogramCollapsed && (stats || !failed)}
    <div class="mb-3 flex flex-col gap-6 sm:flex-row">
      <div class="w-full min-w-0 sm:w-1/2">
        <div class="text-muted-foreground mb-1 text-sm font-medium">Prompt Processing</div>
        {#if !stats}
          <div class="mt-2 aspect-[1200/250] rounded bg-muted"></div>
        {:else if stats.prompt_histogram}
          <TokenHistogram
            data={stats.prompt_histogram}
            unit="prompt tokens/sec"
            colorClass="text-amber-500 dark:text-amber-400"
          />
        {:else}
          <div class="text-muted-foreground py-6 text-center text-sm">No prompt speed data yet</div>
        {/if}
      </div>
      <div class="w-full min-w-0 sm:w-1/2">
        <div class="text-muted-foreground mb-1 text-sm font-medium">Token Generation</div>
        {#if !stats}
          <div class="mt-2 aspect-[1200/250] rounded bg-muted"></div>
        {:else if stats.gen_histogram}
          <TokenHistogram data={stats.gen_histogram} unit="tokens/sec" />
        {:else}
          <div class="text-muted-foreground py-6 text-center text-sm">No generation speed data yet</div>
        {/if}
      </div>
    </div>
  {/if}
  {#if failed}
    <div role="status" class="text-muted-foreground text-sm">Couldn’t refresh activity statistics.</div>
  {/if}
  {#if !stats}
    {#if !failed}
      <div role="status" class="text-muted-foreground text-sm py-3">Loading activity statistics…</div>
    {/if}
  {:else}
    <dl class="grid grid-cols-2 gap-3 text-sm sm:grid-cols-3 xl:grid-cols-5">
      {#each ([
        ["Requests", stats.total_requests],
        ["Cached", stats.total_cache_tokens],
        ["Recorded prompt", stats.total_input_tokens],
        ["Generated", stats.total_generated_tokens],
        ["Output", stats.total_output_tokens],
      ] as const) as [label, value]}
        <div>
          <dt class="text-muted-foreground text-xs uppercase tracking-wider" title={label === "Recorded prompt" ? promptCountHint : undefined}>
            {label}
          </dt>
          <dd>
            <span class="font-semibold">{nf.format(value)}</span> {label === "Requests" ? "completed" : "tokens"}
            {#if label === "Generated" && stats.total_reasoning_tokens > 0}
              <span class="text-muted-foreground">
                (<span class="text-amber-600 dark:text-amber-400">{nf.format(stats.total_reasoning_tokens)}</span>
                reasoning)
              </span>
            {/if}
          </dd>
        </div>
      {/each}
    </dl>
  {/if}
</Card.Root>
