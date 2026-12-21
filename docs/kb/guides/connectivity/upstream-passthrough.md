---
title: Upstream API passthrough
summary: Control which /upstream model paths are ignored instead of triggering a model swap.
category: guides
tags: [upstream, proxy, api]
config_keys: [upstream]
updated: 2026-12-20
---

# Upstream API passthrough

`upstream` controls the `/upstream/<model>/<path>` passthrough endpoint. Its
`ignorePaths` expressions prevent static or UI paths from triggering a model
swap; it does not configure a fallback OpenAI service for unmatched requests.

Use RE2-compatible expressions and keep the default static-asset patterns
unless a client needs different paths. Check logs to distinguish an ignored
path from a model-routing request. Filtered JSON uploads follow the
[request body size limit](request-body-size-limit.md).

Set `upstream.llamaChat` to share the embedded Llama Chat UI across local
model pages. Configure `cmd` to start a model-free `llama-server` and set
`proxy` to its HTTP loopback address. The process starts with the first local
model and stops after the last local model unloads. The model's own upstream
continues to handle API requests.
