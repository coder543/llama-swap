import { expect, test } from "@playwright/test";

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    // Keep the mock event stream open so the client doesn't reconnect.
    const fetch = window.fetch;
    window.fetch = (input, init) => {
      if (input !== "/api/events") return fetch(input, init);
      return Promise.resolve(new Response(new ReadableStream({
        start(controller) {
          function emit(type: string, data: unknown) {
            const envelope = JSON.stringify({ type, data: JSON.stringify(data) });
            controller.enqueue(new TextEncoder().encode(`data: ${envelope}\n\n`));
          }
          emit("modelStatus", [
            { id: "zeta", state: "ready", unlisted: true },
            { id: "alpha", state: "starting", estimatedLoadMs: 60000, loadingElapsedMs: 30000 },
            { id: "beta", state: "stopped" },
            { id: "peer/chat", state: "unknown", peerID: "peer" },
          ]);
          emit("capacity", {
            total: 48, dynamic: true, reservations: { zeta: 24, alpha: 16 }, resident: { zeta: 19 },
          });
          emit("pauseChanged", { paused: false, models: { zeta: true } });
        },
      }), { headers: { "Content-Type": "text/event-stream" } }));
    };
  });
  await page.route("**/api/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/api/peers") return route.fulfill({ json: [] });
    if (path === "/api/profiles") return route.fulfill({ json: { profiles: [], active: null } });
    if (path === "/api/metrics/activity") return route.fulfill({ json: {
      data: [{
        id: 123, model: "zeta", timestamp: new Date().toISOString(), src: "test", duration_ms: 1000,
        tokens: { input_tokens: 500, generated_tokens: 120, reasoning_tokens: 100, output_tokens: 20,
          cache_tokens: 50, prompt_per_second: 35, tokens_per_second: 12 },
      }],
      total: 1, total_pages: 1,
    } });
    return route.fulfill({ json: {} });
  });
  await page.route("**/v1/models", (route) => route.fulfill({ json: { data: [] } }));
});

test("recent requests render while the histogram query is still running", async ({ page }) => {
  let ready!: () => void;
  const waiting = new Promise<void>((resolve) => { ready = resolve; });
  const metrics: string[] = [];
  page.on("request", (req) => {
    if (req.url().includes("/api/metrics/")) metrics.push(new URL(req.url()).pathname);
  });
  await page.route("**/api/metrics/stats", async (route) => {
    await waiting;
    await route.fulfill({ json: {
      total_requests: 1, total_cache_tokens: 50, total_input_tokens: 500, total_generated_tokens: 120,
      total_reasoning_tokens: 100, total_output_tokens: 20,
    } });
  });
  await page.goto("/");
  await expect(page.getByRole("cell", { name: "120", exact: true })).toBeVisible();
  await expect(page.getByText("Loading activity statistics…")).toBeVisible();
  await expect.poll(() => metrics).toEqual(["/api/metrics/activity", "/api/metrics/stats"]);
  ready();
  await expect(page.locator("dd").filter({ hasText: "reasoning" })).toContainText("100");
  await expect(page.getByRole("tab", { name: "Graphs" })).toBeVisible();
  await expect(page.getByRole("tab", { name: "Diagnostics" })).toBeVisible();
});

test("the table filter finds retired models without loading graphs", async ({ page }) => {
  let loads = 0;
  await page.route("**/api/metrics/models", async (route) => {
    loads++;
    await route.fulfill({ json: { recorded_models: [{ id: "retired-gguf" }, { id: "old/model", peer_id: "old" }] } });
  });
  await page.goto("/");
  await expect(page.getByRole("cell", { name: "120", exact: true })).toBeVisible();
  expect(loads).toBe(0);
  const filter = page.getByRole("button", { name: "Filter activity by model" });
  await filter.click();
  await expect(page.getByText("retired-gguf", { exact: true })).toBeVisible();
  const peer = page.getByRole("checkbox", { name: "old/model" });
  const request = page.waitForRequest((req) => new URL(req.url()).searchParams.get("model_scope") === "old/model");
  await peer.check();
  await request;
  await page.keyboard.press("Escape");
  await filter.click();
  await expect(peer).toBeChecked();
  expect(loads).toBe(1);
});

test("legacy prompts are identified as processed counts in the table and recorded totals", async ({ page }) => {
  await page.route("**/api/metrics/activity?*", (route) => route.fulfill({ json: {
    data: [{ id: 1, model: "zeta", timestamp: new Date().toISOString(), src: "test", duration_ms: 1000,
      tokens: { input_tokens: 22, cache_tokens: 4096, generated_tokens: 8, output_tokens: 8,
        prompt_per_second: 11, tokens_per_second: 8 } }],
    total: 1, total_pages: 1,
  } }));
  await page.route("**/api/metrics/stats", (route) => route.fulfill({ json: {
    total_requests: 1, total_cache_tokens: 4096, total_input_tokens: 22, total_generated_tokens: 8,
    total_reasoning_tokens: 0, total_output_tokens: 8,
  } }));
  await page.goto("/");
  await expect(page.getByRole("cell", { name: "22 processed" })).toBeVisible();
  await expect(page.getByText("Recorded prompt", { exact: true })).toHaveAttribute("title", /exclude the cache/);
});

for (const width of [390, 1280]) {
  test(`active models retain Metal reservations, estimates and lock controls at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 });
    await page.addInitScript(() => localStorage.setItem("models-dash-show-capability-tags", "false"));
    await page.goto("/#/models");
    const capacity = page.locator("[data-capacity-usage]");
    await expect(capacity).toContainText("19 GiB resident");
    await expect(capacity).toContainText("40 GiB reserved / 48 GiB total");
    const active = page.locator('[data-slot="card"]').filter({ has: capacity });
    await expect(active.getByText("24 GiB reserved", { exact: true })).toBeVisible();
    await expect(active.getByText("16 GiB reserved", { exact: true })).toBeVisible();
    await expect(active.getByRole("button", { name: "Unlock model zeta" })).toBeVisible();
    await expect(active.getByTitle("Estimated from recent successful starts")).toHaveText(/~\d+%/);
    const rows = page.getByRole("tabpanel").locator('a[href^="#/models/"]');
    await expect(rows).toHaveCount(3);
    expect(await rows.evaluateAll((links) => links.map((link) => link.title))).toEqual(["alpha", "beta", "zeta"]);
    await expect(page.getByRole("tab", {name: /Peers/})).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    if (width === 390) {
      await page.getByRole("button", { name: "Toggle Sidebar" }).click();
      const drawer = page.getByRole("dialog");
      await expect(drawer.locator('a[href^="#/models/"]')).toHaveCount(2);
      await drawer.getByRole("link", { name: "Activity" }).click();
      await expect(drawer).toBeHidden();
    }
  });
}
