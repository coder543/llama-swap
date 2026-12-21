import { describe, it, expect } from "vitest";
import { parseSSEChat } from "./captureSse";

function chunk(delta: Record<string, unknown>): string {
  return `data: ${JSON.stringify({ choices: [{ delta }] })}`;
}

describe("parseSSEChat", () => {
  it("does not duplicate reasoning when both reasoning_content and reasoning are present", () => {
    const stream = [
      chunk({ reasoning_content: "Let me ", reasoning: "Let me " }),
      chunk({ reasoning_content: "think.", reasoning: "think." }),
      chunk({ content: "42" }),
      "data: [DONE]",
    ].join("\n\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "Let me think.",
      content: "42",
    });
  });

  it("reads reasoning from either key when only one is present", () => {
    const stream = [
      chunk({ reasoning_content: "first " }),
      chunk({ reasoning: "second" }),
      chunk({ content: "answer" }),
    ].join("\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "first second",
      content: "answer",
    });
  });

  it("keeps both compact and spaced data fields in a capture", () => {
    const stream = [
      'data:{"choices":[{"delta":{"reasoning":"think"}}]}',
      'data:{"choices":[{"delta":{"content":"hel"}}]}',
      chunk({ content: "lo" }),
      "data:[DONE]",
    ].join("\r\n\r\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "think",
      content: "hello",
    });
  });

  it("skips non-data and malformed lines", () => {
    const stream = [
      ": keep-alive",
      "data: {not json",
      chunk({ content: "ok" }),
      "data: [DONE]",
    ].join("\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "",
      content: "ok",
    });
  });
});

describe("captured SSE chat", () => {
  it("parses Chat Completions content and reasoning", () => {
    const stream = [
      'data: {"choices":[{"delta":{"reasoning_content":"think "}}]}',
      'data: {"choices":[{"delta":{"content":"answer"}}]}',
      "data: [DONE]",
    ].join("\n\n");

    expect(parseSSEChat(stream)).toEqual({ reasoning: "think ", content: "answer" });
  });

  it("parses direct and wrapped Responses events", () => {
    const stream = [
      'data: {"type":"response.reasoning_summary_text.delta","item_id":"r1","delta":"why"}',
      'data: {"event":"response.output_text.delta","data":{"item_id":"m1","delta":"hello"}}',
      'data: {"type":"response.output_text.delta","item_id":"m1","delta":" world"}',
    ].join("\n\n");

    expect(parseSSEChat(stream)).toEqual({ reasoning: "why", content: "hello world" });
  });

  it("does not repeat delta text when done events arrive", () => {
    const stream = [
      'data: {"type":"response.output_text.delta","item_id":"m1","delta":"hello"}',
      'data: {"type":"response.output_text.done","item_id":"m1","text":"hello"}',
    ].join("\n\n");

    expect(parseSSEChat(stream).content).toBe("hello");
  });

  it("falls back to the completed response when no deltas were captured", () => {
    const stream =
      'data: {"type":"response.completed","response":{"output":[' +
      '{"type":"reasoning","summary":[{"type":"summary_text","text":"why"}]},' +
      '{"type":"message","content":[{"type":"output_text","text":"answer"}]}' +
      ']}}';

    expect(parseSSEChat(stream)).toEqual({ reasoning: "why", content: "answer" });
  });
});
