import { expect, test, type Page } from "@playwright/test";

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

async function openTiming(page: Page, queue: number, other: number) {
  await page.route("**/api/metrics/activity?*", (route) => route.fulfill({ json: {
    data: [{
      id: 9, model: "zeta", timestamp: new Date().toISOString(), src: "test",
      req_path: "/v1/chat/completions", resp_status_code: 200, resp_content_type: "text/event-stream",
      duration_ms: 9000 + queue + other, has_capture: true, capture_id: "test",
      tokens: { input_tokens: 100, generated_tokens: 80, reasoning_tokens: 60, output_tokens: 20,
        cache_tokens: 0, queue_ms: queue, prompt_ms: 1000, decode_ms: 8000,
        prompt_per_second: 100, tokens_per_second: 10 },
    }],
    total: 1, total_pages: 1,
  } }));
  await page.route("**/api/captures/test", (route) => route.fulfill({ json: {
    id: 9, req_path: "/v1/chat/completions", req_headers: {}, resp_headers: {}, req_body: "", resp_body: "",
  } }));
  await page.goto("/");
  await expect(page.getByRole("columnheader", { name: /Queued/ })).toBeVisible();
  if (queue >= 10) {
    await expect(page.getByRole("cell", { name: (queue / 1000).toFixed(2) + "s", exact: true })).toBeVisible();
  }
  await page.getByRole("button", { name: "View", exact: true }).click();
  return page.getByRole("region", { name: "Request timing" });
}

test("capture shows queue, prefill and estimated decode shares, hiding labels that do not fit", async ({ page }) => {
  const panel = await openTiming(page, 1000, 0);
  const bar = panel.locator('[aria-hidden="true"]');
  await expect(bar.getByText("1.00s").first()).toBeVisible();
  await expect(bar.getByText("6.00s")).toBeVisible();
  await expect(bar.getByText("2.00s")).toBeVisible();
  const tokens = page.getByRole("table", { name: "Token counts and timings" });
  await expect(tokens.getByRole("row", { name: /Generated/ })).toContainText("8.00s");
  await expect(tokens.getByRole("row", { name: /Reasoning/ })).toContainText("6.00s");
  await expect(tokens.getByText("Queued")).toHaveCount(0);
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(bar.getByText("1.00s").first()).toBeHidden();
  await expect(bar.getByText("6.00s")).toBeVisible();
  await expect(panel.getByRole("listitem").filter({ hasText: "Queued" })).toContainText("1.00s");
  await expect(tokens.getByRole("row", { name: /Output/ })).toContainText("2.00s");
});

for (const ms of [0, 9, 10]) {
  test(`queue and other at ${ms}ms keep their actual widths or disappear below resolution`, async ({ page }) => {
    const panel = await openTiming(page, ms, ms);
    const bar = panel.locator('[aria-hidden="true"]');
    const expected = ms < 10 ? [1000, 6000, 2000] : [ms, 1000, 6000, 2000, ms];
    await expect(panel.getByRole("listitem").filter({ hasText: /Queued|Other/ })).toHaveCount(ms < 10 ? 0 : 2);
    await expect(bar.locator(":scope > div")).toHaveCount(expected.length);
    await expect(panel.getByText("6.00s", { exact: true }).first()).toBeVisible();
    for (const width of [1280, 390]) {
      await page.setViewportSize({ width, height: 844 });
      const px = await bar.evaluate((el) => {
        const total = el.getBoundingClientRect().width;
        return { total, widths: Array.from(el.children, (c) => c.getBoundingClientRect().width) };
      });
      expected.forEach((duration, i) => {
        expect(Math.abs(px.widths[i] - px.total * duration / (9000 + 2 * ms))).toBeLessThan(0.1);
      });
      if (ms === 10) await expect(bar.getByText("0.01s").first()).toBeHidden();
    }
  });
}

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

test("conversation opens at the start of the latest response and expands paired tool results", async ({ page }) => {
  const messages = [
    { role: "system", content: "Initial instructions" },
    { role: "user", content: "previous message\n".repeat(150) },
    { role: "assistant", tool_calls: [
      { id: "abc", type: "function", function: { name: "search", arguments: JSON.stringify({ query: "needle".repeat(100) }) } },
    ] },
    { role: "tool", tool_call_id: "abc", content: '{"found":true}' },
  ];
  const content = "**Latest answer** <img src=/bad> ![image](https://example.invalid/img)\n\n## Details\n\nUse `ls`\n\n1. Directory\n2. File\n\n- Example" + "\n\nMore text".repeat(100);
  await page.route("**/api/metrics/activity?*", (route) => route.fulfill({ json: {
    data: [{ id: 9, model: "zeta", timestamp: new Date().toISOString(), src: "test", duration_ms: 1000,
      has_capture: true, capture_id: "chat", tokens: {input_tokens: 1, generated_tokens: 1, output_tokens: 1,
        reasoning_tokens: 0, cache_tokens: 0, prompt_per_second: 5, tokens_per_second: 5} }],
    total: 1, total_pages: 1,
  } }));
  await page.route("**/api/captures/chat", (route) => route.fulfill({ json: {
    id: 9, req_path: "/v1/chat/completions", req_headers: {}, resp_headers: {},
    req_body: btoa(JSON.stringify({ messages, reasoning_effort: "high" })),
    resp_body: btoa("data: " + JSON.stringify({choices: [{delta: {content, reasoning_content: "Thinking through the answer"}}]}) + "\n\ndata: [DONE]\n"),
  } }));
  await page.goto("/");
  await page.getByRole("button", {name: "View", exact: true}).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("tab")).toHaveText(["Summary", "Conversation", "Request", "Response"]);
  for (const width of [1280, 390]) {
    await page.setViewportSize({width, height: 770});
    await dialog.getByRole("tab", {name: "Conversation"}).click();
    const chat = dialog.locator("[data-conversation]");
    await expect(chat.locator("strong")).toBeInViewport();
    const offset = await chat.evaluate(el =>
      el.querySelector("article:last-child")!.getBoundingClientRect().top - el.getBoundingClientRect().top);
    expect(Math.abs(offset)).toBeLessThan(2);
    await expect(chat.getByRole("heading", { name: "zeta Reasoning effort · high" })).toBeVisible();
    await expect(chat.locator("img")).toHaveCount(0);
    await expect(chat.locator("summary").first()).toContainText('search {"query":"needle');
    await expect(chat.locator("pre")).toHaveCount(2);
    await expect(chat.locator("pre").first()).toBeHidden();
    expect(await chat.evaluate(el => el.scrollWidth <= el.clientWidth)).toBe(true);
    const reasoning = chat.getByText("Thinking through the answer");
    await expect(reasoning).toBeHidden();
    await chat.getByText("Reasoning", { exact: true }).click();
    await expect(reasoning).toBeVisible();
    await expect(chat.locator("ol")).toHaveCSS("list-style-type", "decimal");
    await expect(chat.locator("ul")).toHaveCSS("list-style-type", "disc");
    await expect(chat.locator("h2")).not.toHaveCSS("margin-top", "0px");
    await expect(chat.locator("code")).not.toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
    await chat.locator("summary").first().click();
    await expect(chat.locator("pre").first()).toContainText("needle".repeat(100));
    await expect(chat.locator("pre").last()).toBeVisible();
    await expect(chat.locator("pre").last()).toContainText('"found": true');
    await chat.evaluate(el => el.scrollTop = 0);
    await expect(chat.getByText("Initial instructions")).toBeInViewport();
    await dialog.getByRole("tab", {name: "Summary"}).click();
  }
});

test("a short tool-only reply leaves the preceding history visible", async ({ page }) => {
  const messages = [{ role: "user", content: "history\n".repeat(200) }];
  const tool_calls = ["first", "second"].map(name => ({ id: name, function: { name, arguments: "{}" } }));
  await page.route("**/api/metrics/activity?*", (route) => route.fulfill({ json: {
    data: [{ id: 9, model: "zeta", timestamp: new Date().toISOString(), src: "test", duration_ms: 1000,
      has_capture: true, capture_id: "tools", tokens: { input_tokens: 1, generated_tokens: 1, output_tokens: 1,
        reasoning_tokens: 0, cache_tokens: 0, prompt_per_second: 5, tokens_per_second: 5 } }],
    total: 1, total_pages: 1,
  } }));
  await page.route("**/api/captures/tools", (route) => route.fulfill({ json: {
    id: 9, req_path: "/v1/chat/completions", req_headers: {}, resp_headers: {},
    req_body: btoa(JSON.stringify({ messages })),
    resp_body: btoa(JSON.stringify({ choices: [{ message: { role: "assistant", tool_calls } }] })),
  } }));
  await page.goto("/");
  await page.getByRole("button", { name: "View", exact: true }).click();
  await page.getByRole("tab", { name: "Conversation" }).click();
  const chat = page.locator("[data-conversation]");
  await expect(chat.locator("summary")).toHaveCount(2);
  await expect(chat.getByText("zeta")).toBeInViewport();
  await expect(chat.getByText(/history/)).toBeInViewport();
  const gap = await chat.evaluate(el =>
    el.getBoundingClientRect().bottom - el.querySelector("details:last-child")!.getBoundingClientRect().bottom);
  expect(gap).toBeGreaterThanOrEqual(0);
  expect(gap).toBeLessThan(30);
});

test("in-flight View streams into the selected tab and finishes on the same capture", async ({ page }) => {
  await page.addInitScript(() => {
    const previous = window.fetch;
    window.fetch = (input, init) => {
      if (input !== "/api/inflight/42/capture") return previous(input, init);
      return Promise.resolve(new Response(new ReadableStream({
        start(controller) {
          const activity = {
            id: 0, req_path: "/v1/chat/completions", model: "zeta", src: "client",
            duration_ms: 500, timestamp: new Date().toISOString(), resp_status_code: 0,
            tokens: { input_tokens: 1, generated_tokens: 1, output_tokens: 1, reasoning_tokens: 0,
              cache_tokens: 0, prompt_per_second: 2, tokens_per_second: 2 },
          };
          function send(value: object) {
            controller.enqueue(new TextEncoder().encode(JSON.stringify({ activity, ...value }) + "\n"));
          }
          send({ request: { req_headers: {"Content-Type":"application/json"},
            req_body: btoa(JSON.stringify({messages:[{role:"user",content:"test prompt"}]})) } });
          window.addEventListener("send-delta", (e) => {
            const content = (e as CustomEvent<string>).detail;
            const done = content === "done";
            activity.resp_status_code = 200;
            activity.duration_ms += 1000;
            if (done) activity.id = 78;
            send({ done, headers: {"Content-Type":"text/event-stream"},
              delta: btoa("data: " + JSON.stringify({choices:[{delta:{content}}]}) + "\n\n") });
            if (done) controller.close();
          });
        },
      })));
    };
  });
  // Supply both the row and an update that removes it while the dialog is open.
  await page.addInitScript(() => {
    const previous = window.fetch;
    window.fetch = (input, init) => {
      if (input !== "/api/events") return previous(input, init);
      return Promise.resolve(new Response(new ReadableStream({
        start(controller) {
          const emit = (data: object) => controller.enqueue(new TextEncoder().encode(
            "data: " + JSON.stringify({type:"inflight",data:JSON.stringify(data)}) + "\n\n"));
          emit({operation:"snapshot", requests:[{
            id:"42", viewable:true, model:"zeta", req_path:"/v1/chat/completions", method:"POST",
            timestamp:new Date().toISOString(), elapsed_ms:100, req_headers:{}, remote_ip:"client", resp_bytes:0,
          }]});
          window.addEventListener("remove-row", () => emit({operation:"remove",id:"42"}));
        },
      }), {headers:{"Content-Type":"text/event-stream"}}));
    };
  });
  const send = (text: string) => page.evaluate(detail =>
    window.dispatchEvent(new CustomEvent("send-delta", {detail})), text);
  await page.goto("/");
  await page.getByRole("button", { name:"View", exact:true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("Waiting for response");
  await dialog.getByRole("tab", { name:"Request" }).click();
  await expect(dialog).toContainText("test prompt");
  await dialog.getByRole("tab", { name:"Conversation" }).click();
  await send("hello ");
  await expect(dialog.locator("[data-conversation]")).toContainText("hello");
  await send("world ");
  await expect(dialog.locator("[data-conversation]")).toContainText("hello world");
  await dialog.getByRole("tab", { name:"Response" }).click();
  await expect(dialog).toContainText("hello world");
  await dialog.getByRole("button", {name:"Raw", exact:true}).click();
  await send("more ");
  await expect(dialog).toContainText("delta");
  await expect(dialog).toContainText("more");
  await page.evaluate(() => window.dispatchEvent(new Event("remove-row")));
  await send("done");
  await expect(dialog).toContainText("Capture #78");
  await expect(dialog).toContainText("done");
  await dialog.getByRole("tab", { name:"Summary" }).click();
  await expect(dialog).toContainText("4.50s");
});
