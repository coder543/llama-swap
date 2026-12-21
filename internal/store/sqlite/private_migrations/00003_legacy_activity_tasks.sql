-- +goose Up
-- Older requests were recorded after stripping /v or /audioapi. Migration
-- 4 already covers /rerank and /reranking. System One also had a /v alias.
WITH legacy_tasks(path, kind) AS (
    VALUES ('/chat/completions', 'chat'),
           ('/completions', 'chat'),
           ('/responses', 'chat'),
           ('/messages', 'chat'),
           ('/messages/count_tokens', 'token_count'),
           ('/embeddings', 'embedding'),
           ('/systemone', 'decision'),
           ('/v/systemone', 'decision'),
           ('/v1/tasks/run', 'audio'),
           ('/v1/realtime', 'realtime')
)
UPDATE activity
SET task = legacy_tasks.kind
FROM legacy_tasks
WHERE activity.task = '' AND activity.req_path = legacy_tasks.path;

-- +goose Down
-- Backfilled labels cannot be distinguished from previously recorded ones.
