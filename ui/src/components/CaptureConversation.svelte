<script lang="ts">
  import { onMount, tick } from "svelte";
  import { ChevronRight, Wrench } from "@lucide/svelte";
  import { unified } from "unified";
  import remarkParse from "remark-parse";
  import remarkGfm from "remark-gfm";
  import remarkRehype from "remark-rehype";
  import rehypeStringify from "rehype-stringify";
  import { createConversation, type Turn } from "../lib/captureConversation";

  let { request, response, model, streaming = false }: { request: string; response: string; model?: string; streaming?: boolean } = $props();
  let conversation = $derived(createConversation(request));
  let turns = $derived(conversation(response, streaming));
  let scroll: HTMLDivElement;

  // Captured responses are untrusted. Keep HTML, links and images inert.
  const markdown = unified().use(remarkParse).use(remarkGfm).use(remarkRehype, {
    handlers: {
      html: (_, node) => ({ type: "text", value: node.value }),
      image: (_, node) => ({ type: "text", value: node.alt || node.url }),
      imageReference: (_, node) => ({ type: "text", value: node.alt || node.identifier }),
      link: (state, node) => ({ type: "element", tagName: "span", properties: {}, children: state.all(node) }),
      linkReference: (state, node) => ({ type: "element", tagName: "span", properties: {}, children: state.all(node) }),
    },
  }).use(rehypeStringify);

  const rendered = new WeakMap<Turn, string>();
  function render(turn: Turn) {
    try {
      const html = rendered.get(turn) ?? String(markdown.processSync(turn.text));
      rendered.set(turn, html);
      return html;
    }
    catch { return ""; }
  }

  // Follow new text only while the reader is already at the end.
  $effect.pre(() => {
    void response;
    if (streaming && scroll && scroll.scrollHeight - scroll.scrollTop - scroll.clientHeight < 24) {
      tick().then(() => { if (scroll) scroll.scrollTop = scroll.scrollHeight; });
    }
  });

  onMount(() => {
    const body = scroll.firstElementChild as HTMLElement;
    const last = body.lastElementChild;
    if (!last || scroll.scrollHeight <= scroll.clientHeight) return;
    // A single reply can contain several parallel tool calls.
    const target = body.querySelector("[data-reply]") ?? last;
    // The browser clamps short replies to the natural end of the conversation.
    scroll.scrollTop = target.getBoundingClientRect().top - body.getBoundingClientRect().top;
  });
</script>

{#snippet assistant(id?: string, effort?: string)}
  <h4 data-reply={id !== undefined ? "" : undefined} class="mb-1 flex flex-wrap items-center gap-2 pb-0 text-sm font-semibold [overflow-wrap:anywhere]">
    {id === undefined ? "Assistant" : model || id || "Assistant"}
    {#if effort}
      <span class="rounded-md bg-muted px-2 py-0.5 text-xs font-medium text-muted-foreground">Reasoning effort · {effort}</span>
    {/if}
  </h4>
{/snippet}

<div bind:this={scroll} class="min-h-0 overflow-y-auto overscroll-contain" data-conversation>
  <div class="mx-auto max-w-[52rem] space-y-5 px-4 py-5 sm:px-6">
    {#each turns as turn}
      {#if turn.role !== "assistant" && turn.model !== undefined}
        {@render assistant(turn.model, turn.effort)}
      {/if}
      {#if turn.call}
        <details class="group rounded-lg border border-border bg-muted/30">
          <summary class="flex cursor-pointer list-none items-center gap-2 rounded-lg px-3 py-2 hover:bg-muted">
            <ChevronRight class="size-4 shrink-0 transition-transform group-open:rotate-90" />
            <Wrench class="size-3.5 shrink-0 text-muted-foreground" />
            <span class="truncate font-mono text-xs">{turn.call.preview}</span>
          </summary>
          <div class="space-y-2 border-t border-border p-3">
            <h4 class="pb-0 text-xs text-muted-foreground">Tool call</h4>
            <pre>{turn.call.details}</pre>
            {#each turn.call.results as result}
              <h4 class="pb-0 text-xs text-muted-foreground">Tool result</h4>
              <pre>{result}</pre>
            {:else}
              <p class="text-xs text-muted-foreground">No result in this capture.</p>
            {/each}
          </div>
        </details>
      {:else if turn.role === "reasoning"}
        <details class="group rounded-lg border border-border text-muted-foreground">
          <summary class="flex cursor-pointer list-none items-center gap-2 rounded-lg px-3 py-2 text-sm font-medium hover:bg-muted">
            <ChevronRight class="size-4 shrink-0 transition-transform group-open:rotate-90" />
            Reasoning
          </summary>
          <div class="border-t border-border px-4 py-3 text-foreground leading-6 whitespace-pre-wrap [overflow-wrap:anywhere]">{turn.text}</div>
        </details>
      {:else}
        {@const html = turn.role === "assistant" ? render(turn) : ""}
        <article class={turn.role === "user"
          ? "ml-auto w-fit max-w-[95%] rounded-xl bg-primary/10 px-4 py-3 sm:max-w-[85%]"
          : turn.role === "assistant" ? "px-1" : "border-l-2 border-border pl-3 text-muted-foreground"}>
          {#if turn.role === "assistant"}
            {@render assistant(turn.model, turn.effort)}
          {:else}
            <h4 class="mb-1 pb-0 text-xs font-semibold uppercase tracking-wide">{turn.role}</h4>
          {/if}
          {#if html}
            <div class="answer overflow-x-auto">{@html html}</div>
          {:else}
            <div class="whitespace-pre-wrap">{turn.text}</div>
          {/if}
        </article>
      {/if}
    {:else}
      <p class="text-muted-foreground">No messages in this capture.</p>
    {/each}
  </div>
</div>

<style>
  article, pre { overflow-wrap: anywhere; }
  pre { white-space: pre-wrap; font-size: 0.8125rem; }
  summary::-webkit-details-marker { display: none; }

  /* The generated Markdown has no Svelte scope attributes. */
  .answer {
    font-size: 1rem;
    line-height: 1.7;
  }
  .answer > :global(* + *) { margin-top: 1em; }
  .answer :global(:is(h1,h2,h3,h4,h5,h6)) {
    padding: 0;
    line-height: 1.3;
    font-weight: 600;
    letter-spacing: -0.015em;
    font-size: 1.125em;
  }
  .answer :global(h1) { font-size: 1.7em; }
  .answer :global(h2) { font-size: 1.45em; }
  .answer :global(h3) { font-size: 1.25em; }
  .answer :global(strong) { font-weight: 600; }
  .answer :global(ol) { list-style: decimal outside; }
  .answer :global(ul) { list-style: disc outside; }
  .answer :global(:is(ul,ol)) { padding-inline-start: 2em; }
  .answer :global(li) { padding-inline-start: 0.45em; }
  .answer :global(li::marker) { color: var(--muted-foreground); }
  .answer :global(li + li), .answer :global(li > * + *) { margin-top: 0.4em; }
  .answer :global(code:not(pre code)) {
    background: var(--muted);
    color: color-mix(in srgb, var(--foreground) 75%, var(--muted-foreground));
    padding: 0.15em 0.35em;
    border-radius: 0.35em;
    font-size: 0.94em;
    box-decoration-break: clone;
  }
  .answer :global(pre) {
    padding: 1em;
    font-size: 0.875em;
    overflow-x: auto;
    border-radius: var(--radius);
    background: var(--muted);
  }
  .answer :global(blockquote) {
    border-inline-start: 3px solid var(--border);
    padding-inline-start: 1em;
    color: color-mix(in srgb, var(--foreground) 75%, var(--muted-foreground));
  }
  .answer :global(:is(th,td)) {
    border: 1px solid var(--border);
    padding: 0.3em 0.7em;
    text-align: start;
  }
  .answer :global(th) { background: var(--muted); }
</style>
