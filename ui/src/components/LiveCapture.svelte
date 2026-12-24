<script lang="ts">
  import { onMount } from "svelte";
  import type { ActivityLogEntry, InflightRequestEntry, ReqRespCapture } from "../lib/types";
  import { apiFetch } from "../lib/uiAuth";
  import CaptureDialog from "./CaptureDialog.svelte";

  let { request, onclose }: { request: InflightRequestEntry; onclose: () => void } = $props();

  interface Update {
    request?: ReqRespCapture;
    more_request?: boolean;
    headers?: Record<string, string>;
    delta?: string;
    activity: ActivityLogEntry;
    done: boolean;
  }

  const capture = $state<ReqRespCapture>({
    id: 0, req_path: "", req_headers: {},
    req_body: "", resp_headers: {}, resp_body: "",
  });
  let activity = $state.raw<ActivityLogEntry | null>(null);
  let status = $state("Connecting");
  let response = $state("");
  let bytes = $state(0);
  let finished = $state(false);

  async function watch(signal: AbortSignal) {
    const res = await apiFetch(`/api/inflight/${encodeURIComponent(request.id)}/capture`, { signal });
    if (res.status === 404) {
      status = "Request ended before viewing. Check recent Activity.";
      return;
    }
    if (!res.ok || !res.body) throw new Error("Live capture unavailable");
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    const decoder = new TextDecoder();
    let pending = "";
    let requestBody = "";
    try {
      while (!signal.aborted) {
        const { value, done } = await reader.read();
        if (done) break;
        pending += value;
        let end: number;
        while ((end = pending.indexOf("\n")) >= 0) {
          const update: Update = JSON.parse(pending.slice(0, end));
          pending = pending.slice(end + 1);
          if (update.request) {
            if (update.request.req_headers) capture.req_headers = update.request.req_headers;
            requestBody += update.request.req_body ?? "";
            if (!update.more_request) capture.req_body = requestBody;
          }
          if (update.headers) capture.resp_headers = update.headers;
          if (update.delta) {
            const chunk = Uint8Array.from(atob(update.delta), c => c.charCodeAt(0));
            response += decoder.decode(chunk, { stream: true });
            bytes += chunk.length;
          }
          activity = update.activity;
          if (update.done) {
            response += decoder.decode();
            capture.id = activity.id;
            finished = true;
            status = activity.error_msg ? "Ended with error" : "Completed";
            return;
          }
          status = activity.resp_status_code ? "Streaming" : "Waiting for response";
        }
      }
      if (!signal.aborted) status = "Stream interrupted";
    } finally {
      reader.releaseLock();
    }
  }

  onMount(() => {
    capture.req_path = request.req_path;
    capture.req_headers = request.req_headers;
    const controller = new AbortController();
    watch(controller.signal).catch(() => {
      if (!controller.signal.aborted) status = "Stream interrupted";
      controller.abort();
    });
    return () => controller.abort();
  });
</script>

<CaptureDialog {capture} {activity} open {onclose}
  live={{ id: request.id, status, response, bytes, finished }} />
