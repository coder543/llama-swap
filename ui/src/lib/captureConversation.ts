// Captures can contain a mix of OpenAI messages, Responses items and
// Anthropic content blocks. Keep tool results with the originating call.
type RecordValue = Record<string, unknown>;
const obj = (v: unknown): RecordValue =>
  v && typeof v === "object" && !Array.isArray(v) ? v as RecordValue : {};
const list = (v: unknown): unknown[] => Array.isArray(v) ? v : [];
const str = (v: unknown) => typeof v === "string" ? v : "";

function indexOf(value: unknown, fallback: number): number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : fallback;
}

function parse(value: string): unknown {
  try { return JSON.parse(value); } catch { return value; }
}

export interface Turn {
  role: string;
  model?: string;
  effort?: string;
  text: string;
  call?: { preview: string; details: string; results: string[] };
}

function pretty(value: unknown): string {
  const parsed = typeof value === "string" ? parse(value) : value;
  return typeof parsed === "string" ? parsed : JSON.stringify(parsed, null, 2) ?? "";
}

// Reassemble streamed choices independently, including interleaved tool
// arguments. Responses sends complete snapshots as well as deltas.
function createStream() {
  const choices = new Map<number, RecordValue>();
  const blocks = new Map<number | string, RecordValue>();
  let final: unknown[] = [];
  const errors: unknown[] = [];
  return (body: string): unknown[] => {
    for (const line of body.split("\n")) {
      if (!line.trimStart().startsWith("data:")) continue;
      const envelope = obj(parse(line.trimStart().slice(5).trim()));
      const event = obj(envelope.data ?? envelope);
      const type = str(event.type ?? envelope.event ?? envelope.type);
      if (event.error) errors.push({role: "error", content: pretty(event.error)});
      for (const [i, raw] of list(event.choices).entries()) {
        const c = obj(raw);
        const index = indexOf(c.index, i);
        const delta = obj(c.delta ?? c.message);
        const msg = choices.get(index) ?? {role: "assistant", tool_calls: []};
        msg.content = str(msg.content) + str(delta.content ?? c.text ?? delta.refusal);
        msg.reasoning = str(msg.reasoning) + str(delta.reasoning_content ?? delta.reasoning);
        const calls = list(msg.tool_calls);
        const fragments = delta.function_call ? [{function: delta.function_call}] : list(delta.tool_calls);
        for (const [j, fragment] of fragments.entries()) {
          const call = obj(fragment);
          const slot = indexOf(call.index, j);
          if (slot > 10000) continue;
          const old = obj(calls[slot]);
          const fn = obj(call.function);
          calls[slot] = {
            id: call.id ?? old.id,
            type: "function",
            function: {
              name: str(obj(old.function).name) + str(fn.name),
              arguments: str(obj(old.function).arguments) + str(fn.arguments),
            },
          };
        }
        choices.set(index, msg);
      }

      const key = event.output_index ?? event.index;
      const index = key === undefined ? str(event.item_id ?? obj(event.item).id) || 0 : indexOf(key, 0);
      const block = blocks.get(index) ?? {};
      if (type === "content_block_start") blocks.set(index, obj(event.content_block));
      if (type === "content_block_delta") {
        const delta = obj(event.delta);
        if (delta.partial_json !== undefined) block.arguments = str(block.arguments) + str(delta.partial_json);
        if (delta.text !== undefined) block.text = str(block.text) + str(delta.text);
        if (delta.thinking !== undefined) block.thinking = str(block.thinking) + str(delta.thinking);
        blocks.set(index, block);
      }
      if (type === "response.output_item.added" || type === "response.output_item.done") {
        blocks.set(index, obj(event.item));
      }
      if (type === "response.function_call_arguments.delta") {
        block.type = "function_call";
        block.arguments = str(block.arguments) + str(event.delta);
        blocks.set(index, block);
      }
      if (type === "response.function_call_arguments.done") {
        block.arguments = event.arguments;
        blocks.set(index, block);
      }
      if (/^response\.(output_text|reasoning_text|reasoning_summary_text)\.(delta|done)$/.test(type)) {
        const field = type.includes("reasoning") ? "thinking" : "text";
        block[field] = type.endsWith(".done") ? event.text : str(block[field]) + str(event.delta);
        blocks.set(index, block);
      }
      const output = list(obj(event.response).output);
      if (output.length) final = output;
    }
    return [...choices.values(), ...(final.length ? final : [...blocks.values()]), ...errors];
  };
}

export function captureConversation(request: string, response: string): Turn[] {
  return createConversation(request)(response);
}

// Bind one request to one append-only response. Preserve the history and
// consume complete SSE lines once, even across partial network frames.
export function createConversation(request: string) {
  let read: ReturnType<typeof readConversation> | undefined;
  return (response: string, streaming = false): Turn[] => {
    try {
      read ??= readConversation(request);
      return read(response, streaming);
    } catch {
      read = undefined;
      return [{role: "request", text: request}, {role: "response", text: response}];
    }
  };
}

function readConversation(request: string) {
  const req = obj(parse(request));
  const model = str(req.model);
  const effort = str(req.reasoning_effort) || str(obj(req.reasoning).effort);
  let turns: Turn[] = [];
  const pending = new Map<string, NonNullable<Turn["call"]>>();
  function add(role: string, text: string) {
    if (!text) return;
    turns.push({role, text});
  }
  function call(raw: unknown) {
    const item = obj(raw);
    const fn = obj(item.function ?? item);
    const id = str(item.call_id ?? item.id ?? fn.name);
    const args = fn.arguments ?? fn.input ?? {};
    const parsed = typeof args === "string" ? parse(args) : args;
    const formatted = item.function
      ? {...item, function: {...fn, arguments: parsed}}
      : {...item, ...(fn.arguments !== undefined ? {arguments: parsed} : {})};
    const tool = {
      preview: (str(fn.name) || "Tool") + " " + JSON.stringify(parsed),
      details: pretty(formatted),
      results: [] as string[],
    };
    if (id) pending.set(id, tool);
    turns.push({role: "tool", text: "", call: tool});
  }
  function item(raw: unknown, defaultRole: string) {
    if (typeof raw === "string") return add(defaultRole, raw);
    const m = obj(raw);
    const role = str(m.role) || defaultRole;
    if (role === "tool" || role === "function" || m.type === "tool_result" || m.type === "function_call_output" || m.type === "custom_tool_call_output") {
      const id = str(m.tool_call_id ?? m.tool_use_id ?? m.call_id ?? m.name);
      const tool = pending.get(id);
      const result = pretty(m.content ?? m.output ?? m);
      if (tool) tool.results.push(result);
      else add("tool result", result);
      return;
    }
    if (m.type === "function_call" || m.type === "tool_use" || m.type === "custom_tool_call") return call(m);
    const before = turns.length;
    add("reasoning", str(m.reasoning_content ?? m.reasoning ?? m.thinking));
    for (const part of list(m.summary)) item(part, "reasoning");
    if (["image", "image_url", "input_image", "input_audio", "input_file", "document"].includes(str(m.type))) {
      return add(role, "[" + str(m.type).replaceAll("_", " ") + " attachment]");
    }
    const content = m.text ?? m.content ?? m.refusal;
    if (Array.isArray(content)) {
      for (const part of content) item(part, m.type === "reasoning" ? "reasoning" : role);
    } else if (content != null) add(role, typeof content === "string" ? content : pretty(content));
    for (const tool of list(m.tool_calls)) if (tool) call(tool);
    if (m.function_call) call(m.function_call);
    if (turns.length === before && (!m.role || m.content == null)) add(role, pretty(raw));
  }

  for (const system of [req.instructions, req.system]) {
    if (system) item({content: system}, "system");
  }
  const input = req.messages ?? req.input ?? req.prompt;
  if (Array.isArray(input)) for (const message of input) item(message, "user");
  else if (input != null) item(input, "user");
  else if (request) add("request", pretty(request));

  const history = turns;
  const stream = createStream();
  let offset = 0;
  return (response: string, streaming: boolean) => {
    turns = history.slice();
    pending.clear();
    const start = turns.length;
    if (/^\s*data:/m.test(response)) {
      const end = streaming ? response.lastIndexOf("\n") + 1 : response.length;
      for (const message of stream(response.slice(offset, end))) item(message, "assistant");
      offset = end;
    } else if (response) {
      const res = obj(parse(response));
      for (const c of list(res.choices)) item(obj(c).message ?? obj(c).text ?? c, "assistant");
      for (const output of list(res.output)) item(output, "assistant");
      if (res.content != null) item(res, "assistant");
      if (res.error) add("error", pretty(res.error));
      if (turns.length === start) add("assistant", str(res.output_text) || pretty(response));
    }
    if (!streaming && turns.length === start && response) add("response", response);
    // The request settings describe this reply, not the submitted history.
    const reply = turns.slice(start);
    const headings = reply.filter(t => t.role === "assistant");
    if (!headings.length) {
      const fallback = reply.find(t => t.call || t.role === "reasoning");
      if (fallback) headings.push(fallback);
    }
    for (const turn of headings) {
      turn.model = model;
      turn.effort = effort;
    }
    return turns;
  };
}
