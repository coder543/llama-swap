---
title: Routing capacity and request queues
summary: Configure memory capacity, eviction policy, concurrency limits, and queued work while a model is loading or busy.
category: guides
tags: [routing, queue, capacity, concurrency, concurrency-limit, max-concurrent-requests, global-concurrency-limit, rate-limit]
config_keys: [ggufDiscovery, routing, matrix.capacity, matrix.strategy, matrix.dynamicMemory, matrix.systemReserveMiB, models.*.memory, models.*.evictCost, models.*.concurrencyLimit, globalConcurrencyLimit]
updated: 2026-11-22
---

# Routing capacity and request queues

## Memory capacity and eviction

Use static matrix capacity mode to fit models into a fixed memory budget. Set a
positive `memory` reservation in GB on every model and a matching total
`capacity` in GB. These values are planning estimates, not measured GPU usage.
The planner is technically unitless; the UI consistently displays GB.

```yaml
models:
  small:
    cmd: llama-server --model small.gguf --port ${PORT}
    memory: 12
  large:
    cmd: llama-server --model large.gguf --port ${PORT}
    memory: 24
    evictCost: 50
routing:
  router:
    use: matrix
    settings:
      matrix:
        capacity: 32
        strategy: cost
```

`cost` minimizes the summed eviction cost; an omitted `evictCost` defaults
to the model's memory. Set it higher for models that are expensive to reload.
`lru` instead evicts the least recently used idle models until enough space
is free. Active requests are allowed to finish before their models are evicted.

A model larger than capacity runs alone. Capacity mode cannot be mixed with
`sets`, `vars`, or `evict_costs`. Omit capacity to retain upstream's
set-expression mode, including `+auto:orphans`.

The Models and Activity pages show the reservation budget as a segmented bar,
with a stable color for each active model. On Models, matching dots in the
Active models table identify the segments instead of a separate key. Loading
progress and state text remain visible; Local models keep status-colored dots.
Active rows always show their reservation chip, even with capability tags off.
Activity retains a separate key because it has no active-model table. Click the
information icon beside **Model capacity** for an explanation.
Loading and unloading processes still count until stopped,
including unlisted models. A reservation above the budget is shown explicitly,
not silently capped. Per-model reservations also appear on model details and
in Local model rows when **Show capability tags** is enabled. The bar is hidden
when the active router does not use capacity mode. Actual system/GPU memory usage
remains on Performance.

Active models are listed separately above the alphabetical Local models table,
and remain in Local models too. The sidebar lists only active local models.

There is no `models.*.maxConcurrentRequests` setting. The real per-model key
is `models.*.concurrencyLimit`, which limits active parallel requests.

The router serializes model swaps and queues requests until the selected model
is ready. Avoid using many simultaneous client retries as a capacity control:
they create more queued work. Choose a routing policy that fits the models that
may coexist, then set client timeouts high enough for the queue and load time.

Inspect the Activity view and logs when latency grows. A queue that never drains
usually means the command, proxy, or health check is wrong; see
`guides/model-runtime/troubleshooting-model-wont-load`.

### Apple Silicon dynamic capacity

To enable Metal memory accounting, run `CGO_ENABLED=1 make mac` on the
Apple Silicon Mac with the Xcode command line tools installed. Use
`build/llama-swap-darwin-arm64` and set `matrix.dynamicMemory: true`.
A binary built without cgo rejects this setting at startup. The configured capacity sets the pool size for concurrent models in GiB. The router uses the smaller of host and Metal headroom, credits its own loaded models, and keeps `systemReserveMiB` of host memory free (default 1024). The dashboard shows the reservation and estimated resident usage. The GPU driver counter is system-wide, so activity in other apps during a load can affect attribution.

For `llama-server`, use a release supporting the router measurement worker. Omit the context option to enable Auto, and use `--fit-ctx` to specify the minimum. The router measures the configured command and reduces Auto context to fit alongside resident models. Projector and separate draft files contribute to the startup allowance. The optional `memory` hint can raise the reservation. MLX-Serve reports its live allocator through `/props`. Splash reports its Metal allocations and the macOS footprint of the engine process through `/status`. On Apple Silicon the planner credits Splash's uncompressed footprint to host headroom and its Metal allocations to device headroom. Give these runtimes a memory hint covering weights and desired cache growth to permit co-residency. A runtime without a preflight estimate or hint takes the entire pool for its lifetime.

Any model whose reservation exceeds the shared pool can run alone. The scheduler waits for active requests and evicts idle siblings. An exclusive llama.cpp load must fit its projected Metal allocations and unified memory after the host reserve. When a llama.cpp model runs alone with lazy mmap loading, Auto uses that same physical budget and excludes pageable host weights. Co-resident models fit against the shared pool.

### Local GGUF discovery

Add `ggufDiscovery` at the top level to scan a Hugging Face hub cache when the configuration loads. Set `cacheDir` to the directory containing `models--*` directories and `server` to the llama-server executable. Optional `args` are individual default command-line arguments. For a static capacity matrix, supply `ggufDiscovery.memory` as the common reservation for discovered models.

The scan registers one entry per repository and quant, prefers a complete snapshot at `refs/main`, and checks for a language-model context key. It groups split shards and pairs local projectors and speculative heads from the same snapshot. Explicit model entries, their weight paths, and existing routing names take precedence. List exact model IDs under `ggufDiscovery.exclude` to skip incompatible builds or variants served by another runtime. Generated servers bind to loopback, use offline mode, and inherit the global TTL.

The optional `presets` list accepts local llama-server INI files. Later files override individual settings. On a Mac, list Llama.app’s generated `models.ini` first and your `models.user.ini` second to carry over pinned contexts, draft settings, templates, adapters, aliases, and hidden entries. Newly cached weights can be discovered independently of the app. Reload llama-swap after adding or removing models to refresh the catalog. A configuration reload stops managed runtimes.

## Global concurrency limit

`globalConcurrencyLimit` is a top-level setting, separate from
`models.*.concurrencyLimit`. It caps the number of inference requests served
at once across every model combined, using a single shared semaphore:

```yaml
globalConcurrencyLimit: 8
```

The default is `0`, meaning no limit — the semaphore is not even added to the
request chain, so a default config pays no cost for the feature. Once the
limit is reached, further requests wait for a slot. Per-model concurrency
limits likewise queue excess work. Configure clients and intermediate proxies
with timeouts long enough for queued requests and any model reloads.
Request bodies can be parsed while waiting; this limit applies to dispatch and
model service, rather than limiting the resources used to receive uploads.

Use this to protect shared hardware (CPU, disk, network) from being
overwhelmed by traffic spread across many different models, which a per-model
`concurrencyLimit` cannot do since it only counts requests to one model at a
time.

Both limits count a websocket, such as a `/v1/realtime` session, as one request
for as long as it stays open; see `guides/api-integration/v1-realtime`.
