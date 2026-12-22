import { describe, expect, it } from "vitest";
import { captureTiming } from "./captureTiming";
import type { ActivityLogEntry, TokenMetrics } from "./types";

function timing(duration_ms: number, overrides: Partial<TokenMetrics>) {
  const row: ActivityLogEntry = {
    id: 1, timestamp: "", src: "", model: "test", req_path: "", resp_content_type: "",
    resp_status_code: 200, has_capture: true, duration_ms,
    tokens: {
      input_tokens: 100, generated_tokens: 40, reasoning_tokens: -1, output_tokens: 40,
      cache_tokens: 0, draft_tokens: -1, draft_acc_tokens: -1, draft_rounds: -1,
      queue_ms: -1, cache_restore_ms: -1, prompt_ms: -1, decode_ms: -1,
      prompt_per_second: -1, tokens_per_second: -1, ...overrides,
    },
  };
  return captureTiming(row);
}

describe("capture timing", () => {
  it("keeps measured waits and phase times, splitting decode by generated token share", () => {
    const t = timing(10000, {
      queue_ms: 1000, cache_restore_ms: 900, prompt_ms: 2000, decode_ms: 7000,
      reasoning_tokens: 30, output_tokens: 10, prompt_per_second: 1, tokens_per_second: 1,
    });
    expect(t.queued).toEqual({ ms: 1000, estimated: false });
    expect(t.prefill).toEqual({ ms: 2000, estimated: false });
    expect(t.decode).toEqual({ ms: 7000, estimated: false });
    expect(t.reasoning).toEqual({ ms: 5250, estimated: true });
    expect(t.output).toEqual({ ms: 1750, estimated: true });
    expect(t.other).toBeUndefined();
  });

  it("estimates from uncached prompt tokens and all generated tokens, leaving overhead unassigned", () => {
    const t = timing(8000, {
      cache_tokens: 80, prompt_per_second: 10, tokens_per_second: 8,
      reasoning_tokens: 8, output_tokens: 32,
    });
    expect(t.queued).toBeUndefined();
    expect(t.prefill).toEqual({ ms: 2000, estimated: true });
    expect(t.decode?.ms).toBe(5000);
    expect(t.reasoning?.ms).toBe(1000);
    expect(t.output?.ms).toBe(4000);
    expect(t.other?.ms).toBe(1000);
  });

  it("recognizes legacy processed counts and unsplit decode with no reasoning", () => {
    const t = timing(2000, {
      cache_tokens: 500, prompt_per_second: 100, decode_ms: 1000,
      reasoning_tokens: 0, queue_ms: 0,
    });
    expect(t.prefill?.ms).toBe(1000);
    expect(t.queued).toBeUndefined();
    expect(t.reasoning).toBeUndefined();
    expect(t.output).toEqual(t.decode);
  });

  it("omits queue and other times below 10 ms independently without growing the remaining stages", () => {
    for (const ms of [0, 1, 9, 9.99, 10, 11]) {
      const t = timing(1000 + 2 * ms, { queue_ms: ms, prompt_ms: 100, decode_ms: 900 });
      expect(t.queued?.ms).toBe(ms >= 10 ? ms : undefined);
      expect(t.other?.ms).toBe(ms >= 10 ? ms : undefined);
      expect(t.prefill?.ms).toBe(100);
      expect(t.decode?.ms).toBe(900);
    }
  });

  it("keeps measured durations ahead of estimates and bounds overlapping phases", () => {
    const t = timing(4000, { queue_ms: 500, prompt_ms: 1500, tokens_per_second: 1 });
    expect(t.prefill?.ms).toBe(1500);
    expect(t.decode?.ms).toBe(2000);
    expect(t.other).toBeUndefined();
    const overlap = timing(1200, { queue_ms: 200, prompt_ms: 500, decode_ms: 1500 });
    expect(overlap.prefill).toEqual({ ms: 250, estimated: true });
    expect(overlap.decode).toEqual({ ms: 750, estimated: true });
  });

  it("handles missing timings, all-reasoning replies and zero durations", () => {
    const t = timing(3000, { prompt_per_second: 0, tokens_per_second: 0 });
    expect(t.prefill).toBeUndefined();
    expect(t.decode).toBeUndefined();
    expect(t.other?.ms).toBe(3000);
    const all = timing(500, { reasoning_tokens: 40, output_tokens: 0, decode_ms: 500 });
    expect(all.reasoning?.ms).toBe(500);
    expect(all.output?.ms).toBe(0);
    expect(timing(0, { queue_ms: 0 }).other).toBeUndefined();
    expect(timing(100, { queue_ms: 125 }).queued?.ms).toBe(125);
  });
});
