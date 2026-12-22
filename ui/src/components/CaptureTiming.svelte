<script lang="ts">
  import { formatActivityPrompt } from "../lib/activityExport";
  import { captureTiming, type PhaseTime } from "../lib/captureTiming";
  import { formatDuration, formatSpeed, formatTokenCount } from "../lib/format";
  import type { ActivityLogEntry } from "../lib/types";

  let { activity }: { activity: ActivityLogEntry } = $props();
  let times = $derived(captureTiming(activity));
  let stages = $derived([
    { label: "Queued", time: times.queued, color: "bg-amber-400" },
    { label: "Prefill", time: times.prefill, color: "bg-sky-400" },
    ...(times.reasoning
      ? [
          { label: "Reasoning", time: times.reasoning, color: "bg-violet-400" },
          { label: "Output", time: times.output, color: "bg-emerald-400" },
        ]
      : [{ label: "Decode", time: times.decode, color: "bg-emerald-400" }]),
    { label: "Other", time: times.other, color: "bg-zinc-300 dark:bg-zinc-400" },
  ].filter((stage): stage is typeof stage & { time: PhaseTime } => !!stage.time && stage.time.ms > 0));

  function seconds(time: PhaseTime | undefined): string {
    return time ? formatDuration(time.ms) : "—";
  }

  // Measure the actual label so resizing, large durations and font changes
  // never leave a partial number on a narrow segment.
  function fitLabel(label: HTMLElement) {
    const segment = label.parentElement!;
    const observer = new ResizeObserver(() => {
      const fits = label.getBoundingClientRect().width + 4 <= segment.getBoundingClientRect().width;
      label.style.visibility = fits ? "visible" : "hidden";
    });
    observer.observe(segment);
    observer.observe(label);
    return { destroy: () => observer.disconnect() };
  }

  interface TokenRow {
    label: string;
    count: string;
    time?: PhaseTime;
    speed?: number;
  }

  let rows = $derived.by(() => {
    const t = activity.tokens;
    const result: TokenRow[] = [
      { label: "Prompt", count: formatActivityPrompt(activity), time: times.prefill, speed: t.prompt_per_second },
      { label: "Generated", count: formatTokenCount(t.generated_tokens), time: times.decode, speed: t.tokens_per_second },
      { label: "Reasoning", count: formatTokenCount(t.reasoning_tokens), time: times.reasoning },
      { label: "Output", count: formatTokenCount(t.output_tokens), time: times.output },
    ];
    if (t.cache_tokens > 0) result.push({ label: "Cached", count: formatTokenCount(t.cache_tokens) });
    if (t.draft_tokens > 0) result.push({ label: "Draft", count: formatTokenCount(t.draft_tokens) });
    if (t.draft_acc_tokens > 0) result.push({ label: "Draft accepted", count: formatTokenCount(t.draft_acc_tokens) });
    return result;
  });
</script>

{#if activity.duration_ms > 0 && stages.length > 0}
  <section aria-label="Request timing" class="space-y-2">
    <h3
      class="pb-0 text-xs font-semibold uppercase tracking-wider text-muted-foreground"
      title="Missing timings use token rates. Reasoning and output share the average decode speed."
    >Request time</h3>
    <div class="flex h-7 overflow-hidden rounded-md font-mono text-xs font-semibold text-zinc-950" aria-hidden="true">
      {#each stages as stage}
        <div
          class="relative flex min-w-0 flex-none items-center justify-center overflow-hidden {stage.color}"
          style:width="{Math.min(100, 100 * stage.time.ms / activity.duration_ms)}%"
          title="{stage.label} {seconds(stage.time)}"
        >
          <span class="invisible absolute w-max whitespace-nowrap" use:fitLabel>{seconds(stage.time)}</span>
        </div>
      {/each}
    </div>
    <ul class="flex flex-wrap gap-x-5 gap-y-1.5 text-xs">
      {#each stages as stage}
        <li class="flex items-center gap-1.5" title={stage.label === "Other" ? "Time outside the recorded or estimated stages" : undefined}>
          <span class="size-2.5 rounded-xs {stage.color}"></span>
          {stage.label}
          <span class="font-mono text-muted-foreground">{seconds(stage.time)}</span>
        </li>
      {/each}
    </ul>
  </section>
{/if}

<section class="@container">
  <h3 class="mb-1 pb-0 text-xs font-semibold uppercase tracking-wider text-muted-foreground">Tokens</h3>
  <div class="overflow-x-auto rounded-md border border-border">
    <table class="w-full text-left text-sm @max-sm:text-xs" aria-label="Token counts and timings">
      <thead class="border-b border-border bg-muted/40 text-xs text-muted-foreground">
        <tr>
          <th scope="col" class="px-3 py-1.5 font-medium">Stage</th>
          <th scope="col" class="px-3 py-1.5 font-medium">Count</th>
          <th scope="col" class="px-3 py-1.5 font-medium">Time</th>
          <th scope="col" class="px-3 py-1.5 font-medium @max-sm:hidden">Speed</th>
        </tr>
      </thead>
      <tbody>
        {#each rows as row}
          <tr class="border-b border-border last:border-0">
            <th scope="row" class="px-3 py-1 font-normal text-muted-foreground">{row.label}</th>
            <td class="px-3 py-1 font-mono">
              {row.count}
              {#if row.speed !== undefined}
                <div class="text-xs text-muted-foreground @sm:hidden">{formatSpeed(row.speed)}</div>
              {/if}
            </td>
            <td class="px-3 py-1 font-mono whitespace-nowrap">{seconds(row.time)}</td>
            <td class="px-3 py-1 font-mono @max-sm:hidden">{row.speed !== undefined ? formatSpeed(row.speed) : ""}</td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
</section>
