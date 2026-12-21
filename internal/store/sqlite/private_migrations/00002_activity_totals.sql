-- +goose Up
-- Rebuild the fork's v5 counters to exclude unreported (-1) values.
DROP TRIGGER IF EXISTS activity_totals_update;
DROP TRIGGER IF EXISTS activity_totals_delete;
DROP TRIGGER IF EXISTS activity_totals_insert;
DROP TABLE IF EXISTS activity_totals;

-- Keep the unfiltered page count and token totals in the same transaction as
-- the activity rows. The request counter is the highest retained ID, which
-- can differ from the number of rows after pruning.
CREATE TABLE activity_totals (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    row_count INTEGER NOT NULL,
    input_tokens INTEGER NOT NULL,
    generated_tokens INTEGER NOT NULL,
    reasoning_tokens INTEGER NOT NULL,
    output_tokens INTEGER NOT NULL,
    cache_tokens INTEGER NOT NULL,
    speed_revision INTEGER NOT NULL
);

INSERT INTO activity_totals
SELECT 1, COUNT(*), COALESCE(SUM(MAX(input_tokens, 0)), 0),
       COALESCE(SUM(MAX(generated_tokens, 0)), 0), COALESCE(SUM(MAX(reasoning_tokens, 0)), 0),
       COALESCE(SUM(MAX(output_tokens, 0)), 0), COALESCE(SUM(MAX(cache_tokens, 0)), 0), 0
FROM activity;

-- +goose StatementBegin
CREATE TRIGGER activity_totals_insert AFTER INSERT ON activity BEGIN
    UPDATE activity_totals SET
        row_count = row_count + 1,
        input_tokens = input_tokens + MAX(NEW.input_tokens, 0),
        generated_tokens = generated_tokens + MAX(NEW.generated_tokens, 0),
        reasoning_tokens = reasoning_tokens + MAX(NEW.reasoning_tokens, 0),
        output_tokens = output_tokens + MAX(NEW.output_tokens, 0),
        cache_tokens = cache_tokens + MAX(NEW.cache_tokens, 0),
        speed_revision = speed_revision + (NEW.prompt_per_second > 0 OR NEW.tokens_per_second > 0);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER activity_totals_delete AFTER DELETE ON activity BEGIN
    UPDATE activity_totals SET
        row_count = row_count - 1,
        input_tokens = input_tokens - MAX(OLD.input_tokens, 0),
        generated_tokens = generated_tokens - MAX(OLD.generated_tokens, 0),
        reasoning_tokens = reasoning_tokens - MAX(OLD.reasoning_tokens, 0),
        output_tokens = output_tokens - MAX(OLD.output_tokens, 0),
        cache_tokens = cache_tokens - MAX(OLD.cache_tokens, 0),
        speed_revision = speed_revision + (OLD.prompt_per_second > 0 OR OLD.tokens_per_second > 0);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER activity_totals_update AFTER UPDATE ON activity BEGIN
    UPDATE activity_totals SET
        input_tokens = input_tokens - MAX(OLD.input_tokens, 0) + MAX(NEW.input_tokens, 0),
        generated_tokens = generated_tokens - MAX(OLD.generated_tokens, 0) + MAX(NEW.generated_tokens, 0),
        reasoning_tokens = reasoning_tokens - MAX(OLD.reasoning_tokens, 0) + MAX(NEW.reasoning_tokens, 0),
        output_tokens = output_tokens - MAX(OLD.output_tokens, 0) + MAX(NEW.output_tokens, 0),
        cache_tokens = cache_tokens - MAX(OLD.cache_tokens, 0) + MAX(NEW.cache_tokens, 0),
        speed_revision = speed_revision + (OLD.prompt_per_second != NEW.prompt_per_second
                                          OR OLD.tokens_per_second != NEW.tokens_per_second);
END;
-- +goose StatementEnd

-- Only reported speeds contribute to the two histograms. Keep the scan
-- sequential even when the speed values themselves arrive in random order.
CREATE INDEX IF NOT EXISTS idx_activity_speeds ON activity (id, prompt_per_second, tokens_per_second)
    WHERE prompt_per_second > 0 OR tokens_per_second > 0;

-- +goose Down
DROP INDEX idx_activity_speeds;
DROP TRIGGER activity_totals_update;
DROP TRIGGER activity_totals_delete;
DROP TRIGGER activity_totals_insert;
DROP TABLE activity_totals;
