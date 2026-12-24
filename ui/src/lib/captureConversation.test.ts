import { expect, it } from "vitest";
import { captureConversation, createConversation } from "./captureConversation";

const stream = (...values: unknown[]) => values.map(v => "data: " + JSON.stringify(v)).join("\n\n");

it("keeps messages and matches parallel tool calls by ID even when results arrive in reverse order", () => {
  const turns = captureConversation(JSON.stringify({messages: [
    {role: "system", content: "rules"}, {role: "user", content: [{type:"text", text:"ask"}]},
    {role: "assistant", content: "looking", tool_calls: ["a","b"].map(id => ({
      id, function: {name:"lookup", arguments:JSON.stringify({id})},
    }))},
    {role:"tool", tool_call_id:"b",content:"second"}, {role:"tool",tool_call_id:"a",content:"first"},
  ]}), JSON.stringify({choices:[{message:{content:"answer",reasoning_content:"why"}}]}));
  expect(turns.map(t=>t.text)).toEqual(["rules","ask","looking","","","why","answer"]);
  expect(turns[3].call?.results).toEqual(["first"]);
  expect(turns[4].call?.results).toEqual(["second"]);
});

it("assembles interleaved chat tool calls without manufacturing a response", () => {
  const chunk = (index:number, name:string, args:string) => ({
    choices:[{delta:{tool_calls:[{index,function:{name,arguments:args}}]}}],
  });
  const turns = captureConversation("", stream(chunk(0,"find",'{"x":'), chunk(1,"run","{}"), chunk(0,"","2}")));
  expect(turns.map(t=>t.call?.preview)).toEqual(['find {"x":2}', 'run {}']);
  expect(turns[0].call?.results).toEqual([]);
});

it("reads Anthropic blocks and incremental tool input", () => {
  const turns = captureConversation(JSON.stringify({system:[{type:"text",text:"policy"}],messages:[
    {role:"assistant",content:[{type:"tool_use",id:"a",name:"read",input:{file:"one"}}]},
    {role:"user",content:[{type:"tool_result",tool_use_id:"a",content:"ok"}]},
  ]}),stream({type:"content_block_start",index:0,content_block:{type:"tool_use",name:"write",input:{}}},
    {type:"content_block_delta",index:0,delta:{partial_json:'{"file":"two"}'}}));
  expect(turns[0].text).toBe("policy");
  expect(turns[1].call?.results).toEqual(["ok"]);
  expect(turns[2].call?.preview).toBe('write {"file":"two"}');
});

it("keeps interrupted Responses text and uses final snapshots only once", () => {
  const req = JSON.stringify({instructions:"rules", input:[
    {type:"function_call",name:"list",call_id:"1",arguments:"{}"},
    {type:"function_call_output",call_id:"1",output:"files"},
  ]});
  const events = [
    {type:"response.output_item.added",item:{id:"a",type:"message",content:[]}},
    {type:"response.output_text.delta",item_id:"a",delta:"partial"},
  ];
  expect(captureConversation(req, stream(...events)).at(-1)?.text).toBe("partial");
  const turns = captureConversation(req, stream(...events,{type:"response.completed",response:{
    output:[{type:"message",content:[{type:"output_text",text:"final"}]}],
  }}));
  expect(turns.map(t=>t.text)).toEqual(["rules","","final"]);
  expect(turns[1].call?.results).toEqual(["files"]);
});

it("keeps the requested model and optional reasoning effort on assistant replies", () => {
  const response = '{"choices":[{"message":{"content":"answer"}}]}';
  for (const options of [{reasoning_effort:"high"}, {reasoning:{effort:"high"}}, {}]) {
    const [reply] = captureConversation(JSON.stringify({model:"Org/Model:Q4", messages:[], ...options}), response);
    expect(reply.model).toBe("Org/Model:Q4");
    expect(reply.effort).toBe(Object.keys(options).length ? "high" : "");
  }
});

it("attributes a reasoning-only response without relabeling submitted history", () => {
  const [history, reply] = captureConversation(JSON.stringify({
    model: "model-id", reasoning_effort: "low", messages: [{role:"assistant",content:"old answer"}],
  }), stream({choices:[{delta:{reasoning_content:"thinking"}}]}));
  expect(history.model).toBeUndefined();
  expect(history.effort).toBeUndefined();
  expect(reply.model).toBe("model-id");
  expect(reply.effort).toBe("low");
});

it("reuses history while consuming incomplete and repeated stream snapshots", () => {
  const read = createConversation('{"messages":[{"role":"user","content":"prompt"}]}');
  const chunk = (content: string) => stream({choices: [{delta: {content}}]});
  const partial = chunk("hi") + "\n" + chunk("!").slice(0, 12);
  const history = read("", true)[0];
  expect(read(partial, true)[1].text).toBe("hi");
  const full = chunk("hi") + "\n" + chunk("!");
  const turns = read(full);
  expect(turns[0]).toBe(history);
  expect(turns[1].text).toBe("hi!");
  expect(read(full)[1].text).toBe("hi!");
});
