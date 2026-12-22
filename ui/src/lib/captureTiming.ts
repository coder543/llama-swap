import { timingResolutionMs } from "./format";
import type { ActivityLogEntry } from "./types";

export interface PhaseTime {
  ms: number;
  estimated: boolean;
}

function phase(ms: number, tokens: number, rate: number): PhaseTime | undefined {
  if (Number.isFinite(ms) && ms >= 0) return { ms, estimated: false };
  const duration = (tokens / rate) * 1000;
  if (rate > 0 && tokens >= 0 && Number.isFinite(duration)) {
    return { ms: duration, estimated: true };
  }
}

// Fit estimates into the wall time left by the queue and reported phases.
// Even reported phases can overlap or exceed wall time on older captures.
function fit(phases: PhaseTime[], available: number) {
  const sum = phases.reduce((n, phase) => n + phase.ms, 0);
  if (sum > available) {
    for (const phase of phases) {
      phase.ms *= available / sum;
      phase.estimated = true;
    }
  }
  return Math.max(0, available - sum);
}

export function captureTiming({ tokens: t, duration_ms }: ActivityLogEntry) {
  const total = Math.max(0, duration_ms);
  const waitMs = t.queue_ms >= 0 ? t.queue_ms : 0;
  const queued = waitMs >= timingResolutionMs ? { ms: waitMs, estimated: false } : undefined;
  // Some legacy rows already exclude cached tokens from the prompt count.
  const cached = t.cache_tokens > 0 && t.cache_tokens <= t.input_tokens ? t.cache_tokens : 0;
  const prefill = phase(t.prompt_ms, t.input_tokens - cached, t.prompt_per_second);
  const decode = phase(t.decode_ms, t.generated_tokens, t.tokens_per_second);
  const phases = [prefill, decode].filter((p): p is PhaseTime => p !== undefined);
  const reported = phases.filter((p) => !p.estimated);
  const estimated = phases.filter((p) => p.estimated);
  // Subtract the actual wait even when hidden so it cannot reappear as Other.
  const remaining = fit(reported, Math.max(0, total - waitMs));
  const otherMs = fit(estimated, remaining);
  // Unmeasured time can include network and proxy overhead. Never infer a queue from it.
  const other = otherMs >= timingResolutionMs ? { ms: otherMs, estimated: estimated.length > 0 } : undefined;

  let reasoning: PhaseTime | undefined;
  let output: PhaseTime | undefined;
  if (decode && t.reasoning_tokens > 0 && t.generated_tokens > 0) {
    // Both parts use the average decode rate. Their times sum to the decode phase.
    const share = Math.min(1, t.reasoning_tokens / t.generated_tokens);
    reasoning = { ms: decode.ms * share, estimated: true };
    output = { ms: decode.ms - reasoning.ms, estimated: true };
  } else if (t.reasoning_tokens === 0) {
    output = decode;
  }
  return { queued, prefill, decode, reasoning, output, other };
}
