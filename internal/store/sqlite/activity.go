package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// activityRepository implements store.ActivityRepository over the activity
// table. Writes go to db and queries to read.
type activityRepository struct {
	db   *sql.DB
	read *sql.DB

	// Cache just the two small histograms, never the full request history.
	histMu     sync.Mutex
	histograms *activityHistograms
}

type activityHistograms struct {
	revision           int64
	prompt, generation *store.HistogramData
}

func cloneHistogram(h *store.HistogramData) *store.HistogramData {
	if h == nil {
		return nil
	}
	clone := *h
	clone.Bins = slices.Clone(h.Bins)
	return &clone
}

var _ store.ActivityRepository = (*activityRepository)(nil)

// Peer requests can be recorded under a short model name. Use the recorded
// peer ID to group those rows with requests that used the qualified name.
const activityModelID = `CASE WHEN peer_id != '' AND instr(model_id, peer_id || '/') != 1
	THEN peer_id || '/' || model_id ELSE model_id END`

// Some historical rows recorded only newly processed input. A cache
// larger than the reported input unambiguously identifies this layout.
// Leave stored counts intact and avoid adding cache to inclusive rows.
const activityPromptTokens = `CASE WHEN input_tokens >= 0 AND cache_tokens > input_tokens
	THEN input_tokens + cache_tokens ELSE input_tokens END`
const activityUncachedTokens = `MAX((` + activityPromptTokens + `) - MAX(cache_tokens, 0), 0)`

// Prefer reported phase times, then infer them from the reported rates.
// Use request duration as an estimate when only the token count is available.
const activityPrefillMs = `CASE
	WHEN ` + activityUncachedTokens + ` = 0 THEN 0
	WHEN prompt_ms > 0 THEN prompt_ms
	WHEN prompt_per_second > 0 THEN 1000.0 * ` + activityUncachedTokens + ` / prompt_per_second
	ELSE MAX(duration_ms, 0) END`
const activityDecodeMs = `CASE
	WHEN generated_tokens <= 0 THEN 0
	WHEN decode_ms > 0 THEN decode_ms
	WHEN tokens_per_second > 0 THEN 1000.0 * generated_tokens / tokens_per_second
	ELSE MAX(duration_ms, 0) END`

// activitySortColumns maps the store's sortable keys onto SQL columns. Only
// these column names ever reach a query; TestActivity_SortColumnsCoverStoreKeys
// checks the map stays in step with store.ActivitySortKeys.
var activitySortColumns = map[string]string{
	"id":                "id",
	"time":              "ts_created",
	"model":             "model_id",
	"src":               "src",
	"task":              "task",
	"req_path":          "req_path",
	"resp_status_code":  "resp_status_code",
	"resp_content_type": "resp_content_type",
	"cached":            "cache_tokens",
	"prompt":            "input_tokens",
	"generated":         "generated_tokens",
	"reasoning":         "reasoning_tokens",
	"output":            "output_tokens",
	"drafted":           "draft_tokens",
	// Computed sort keys: the per-round columns sort by the true ratio
	// (count / rounds); rows without a reported round count (rounds <= 0)
	// sort as 0, the same value the UI shows as a dash.
	"draft_acc_per_round": "CASE WHEN draft_rounds > 0 THEN CAST(draft_acc_tokens AS REAL) / draft_rounds ELSE 0 END",
	"draft_per_round":     "CASE WHEN draft_rounds > 0 THEN CAST(draft_tokens AS REAL) / draft_rounds ELSE 0 END",
	"prompt_ms":           "prompt_ms",
	"decode_ms":           "decode_ms",
	"queue_ms":            "queue_ms",
	"cache_restore_ms":    "cache_restore_ms",
	"prompt_speed":        "prompt_per_second",
	"gen_speed":           "tokens_per_second",
	"duration":            "duration_ms",
}

func (r *activityRepository) Insert(ctx context.Context, entry store.ActivityLogEntry) (store.ActivityLogEntry, error) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now()
	}
	// Accept callers that supply the unsplit usage counters directly.
	if entry.Tokens.GeneratedTokens == 0 && entry.Tokens.OutputTokens != 0 {
		entry.Tokens.GeneratedTokens = entry.Tokens.OutputTokens
		if entry.Tokens.GeneratedTokens > 0 {
			entry.Tokens.OutputTokens = max(0, entry.Tokens.GeneratedTokens-max(0, entry.Tokens.ReasoningTokens))
		}
	}
	metadataJSON, err := marshalMetadata(entry.Metadata)
	if err != nil {
		return store.ActivityLogEntry{}, err
	}

	res, err := r.db.ExecContext(ctx, `
		INSERT INTO activity (
			ts_created, src, model_id, req_path, resp_content_type, resp_status_code,
			cache_tokens, draft_tokens, draft_acc_tokens, draft_rounds, input_tokens, generated_tokens, output_tokens,
			prompt_ms, decode_ms, queue_ms, cache_restore_ms, prompt_per_second, tokens_per_second, duration_ms, error_msg, metadata_json,
			task, route, peer_id, reasoning_tokens, capture_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.Timestamp.Unix(),
		entry.Src,
		entry.Model,
		entry.ReqPath,
		entry.RespContentType,
		entry.RespStatusCode,
		entry.Tokens.CachedTokens,
		entry.Tokens.DraftTokens,
		entry.Tokens.DraftAccTokens,
		entry.Tokens.DraftRounds,
		entry.Tokens.InputTokens,
		entry.Tokens.GeneratedTokens,
		entry.Tokens.OutputTokens,
		entry.Tokens.PromptMs,
		entry.Tokens.DecodeMs,
		entry.Tokens.QueueMs,
		entry.Tokens.CacheRestoreMs,
		entry.Tokens.PromptPerSecond,
		entry.Tokens.TokensPerSecond,
		entry.DurationMs,
		entry.ErrorMsg,
		metadataJSON,
		entry.Task,
		entry.Route,
		entry.PeerID,
		entry.Tokens.ReasoningTokens,
		entry.CaptureID,
	)
	if err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("insert activity: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("insert activity id: %w", err)
	}
	entry.ID = int(id)
	return entry, nil
}

const activityFields = `id, ts_created, src, model_id, req_path, resp_content_type, resp_status_code,
			cache_tokens, draft_tokens, draft_acc_tokens, draft_rounds, input_tokens, generated_tokens, output_tokens,
			prompt_ms, decode_ms, queue_ms, cache_restore_ms, prompt_per_second, tokens_per_second, duration_ms, error_msg, metadata_json,
			task, route, peer_id, reasoning_tokens, capture_id`

func (r *activityRepository) List(ctx context.Context, query store.ActivityQuery) (store.ActivityPage, error) {
	query = query.WithDefaults()
	offset := (query.Page - 1) * query.Limit

	where, args := activityWhere(query.ActivityFilter)
	countSQL := `SELECT row_count FROM activity_totals`
	if where != "" {
		countSQL = `SELECT COUNT(*) FROM activity` + where
	}
	var total int
	if err := r.read.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return store.ActivityPage{}, fmt.Errorf("count activity: %w", err)
	}

	rows, err := r.read.QueryContext(ctx, `
		SELECT `+activityFields+`
		FROM activity`+where+activityOrderBy(query)+`
		LIMIT ? OFFSET ?`,
		append(args, query.Limit, offset)...,
	)
	if err != nil {
		return store.ActivityPage{}, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()

	entries := []store.ActivityLogEntry{}
	for rows.Next() {
		entry, err := scanActivity(rows)
		if err != nil {
			return store.ActivityPage{}, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return store.ActivityPage{}, fmt.Errorf("list activity rows: %w", err)
	}

	return store.ActivityPage{
		Data:       entries,
		Page:       query.Page,
		Limit:      query.Limit,
		Total:      total,
		TotalPages: store.TotalPages(total, query.Limit),
	}, nil
}

func (r *activityRepository) Stats(ctx context.Context, query store.ActivityStatsQuery) (store.ActivityStats, error) {
	model := strings.TrimSpace(query.Model)
	if model == "" {
		// Coalesce concurrent requests, including the sort after releasing SQLite.
		r.histMu.Lock()
		defer r.histMu.Unlock()
	}

	// Read totals and speeds at one revision, even when another connection
	// writes to the same file. Release the connection before sorting.
	tx, err := r.read.BeginTx(ctx, nil)
	if err != nil {
		return store.ActivityStats{}, fmt.Errorf("begin activity stats: %w", err)
	}
	defer tx.Rollback()

	var stats store.ActivityStats
	var revision int64
	where, args := activityWhere(store.ActivityFilter{Models: []string{model}})
	totalsSQL := `
		SELECT (SELECT COALESCE(MAX(id), 0) FROM activity),
		       input_tokens, generated_tokens, reasoning_tokens, output_tokens,
		       cache_tokens, speed_revision
		FROM activity_totals`
	if model != "" {
		totalsSQL = `
			SELECT COALESCE(MAX(id), 0), COALESCE(SUM(MAX(input_tokens, 0)), 0),
			       COALESCE(SUM(MAX(generated_tokens, 0)), 0), COALESCE(SUM(MAX(reasoning_tokens, 0)), 0),
			       COALESCE(SUM(MAX(output_tokens, 0)), 0), COALESCE(SUM(MAX(cache_tokens, 0)), 0), 0
			FROM activity` + where
	}
	err = tx.QueryRowContext(ctx, totalsSQL, args...).Scan(
		&stats.TotalRequests, &stats.TotalInputTokens, &stats.TotalGeneratedTokens,
		&stats.TotalReasoningTokens, &stats.TotalOutputTokens, &stats.TotalCacheTokens, &revision)
	if err != nil {
		return store.ActivityStats{}, fmt.Errorf("activity stats: %w", err)
	}

	if model == "" && r.histograms != nil && r.histograms.revision == revision {
		stats.PromptHistogram = cloneHistogram(r.histograms.prompt)
		stats.GenerationHistogram = cloneHistogram(r.histograms.generation)
		return stats, nil
	}
	promptValues, genValues, err := speedValues(ctx, tx, where, args)
	if err != nil {
		return store.ActivityStats{}, err
	}
	if err := tx.Commit(); err != nil {
		return store.ActivityStats{}, fmt.Errorf("finish activity stats: %w", err)
	}

	stats.PromptHistogram = store.NewHistogram(promptValues)
	stats.GenerationHistogram = store.NewHistogram(genValues)
	if model == "" {
		r.histograms = &activityHistograms{revision, cloneHistogram(stats.PromptHistogram), cloneHistogram(stats.GenerationHistogram)}
	}
	return stats, nil
}

func (r *activityRepository) Overview(ctx context.Context, filter store.ActivityFilter, bucket time.Duration) (store.ActivityOverview, error) {
	seconds := int64(bucket / time.Second)
	start, end := filter.Start.Unix(), filter.End.Unix()
	if seconds < 1 || filter.Start.IsZero() || filter.End.IsZero() || end < start {
		return store.ActivityOverview{}, fmt.Errorf("invalid activity overview window")
	}

	starts := activityBucketStarts(start, end, seconds, filter.BucketZone)
	overview := store.ActivityOverview{
		Start: start, End: end, BucketSeconds: seconds,
		Buckets: activityUsageBuckets(starts),
		Models:  []store.ActivityModelUsage{}, RecordedModels: []store.RecordedActivityModel{},
	}
	queryStarts := starts
	hour := int64(time.Hour / time.Second)
	if seconds > hour && seconds%hour == 0 {
		queryStarts = activityBucketStarts(start, end, hour, filter.BucketZone)
		overview.HourlyTokens = activityUsageBuckets(queryStarts)
	}
	// The bucket bounds alone limit the scan to the window. Given the window
	// as WHERE terms too, SQLite uses those for the index range and reads the
	// whole window once per bucket.
	edges := append([]int64{max(queryStarts[0], start)}, queryStarts[1:]...)
	bounds, err := json.Marshal(append(edges, end+1))
	if err != nil {
		return store.ActivityOverview{}, err
	}

	unbounded := filter
	unbounded.Start, unbounded.End = time.Time{}, time.Time{}
	where, args := activityWhere(unbounded)
	rows, err := r.read.QueryContext(ctx, `
		WITH bounds AS (
			SELECT key AS bucket, value AS lo, LEAD(value) OVER (ORDER BY key) AS hi
			FROM json_each(?)
		), timed AS (
			SELECT bucket, (`+activityModelID+`) AS qualified_model,
			       resp_status_code, MAX(`+activityPromptTokens+`, 0) AS input_count,
			       MAX(generated_tokens, 0) AS output_count,
			       MAX(MIN(cache_tokens, `+activityPromptTokens+`), 0) AS cached_count,
			       `+activityPrefillMs+` AS prefill_ms, `+activityDecodeMs+` AS generation_ms
			FROM bounds CROSS JOIN activity ON ts_created >= lo AND ts_created < hi`+where+`
		)
		SELECT bucket, qualified_model, COUNT(*), SUM(resp_status_code >= 400),
		       SUM(input_count), SUM(output_count), SUM(cached_count),
		       SUM(CASE WHEN prefill_ms > 0 THEN input_count - cached_count ELSE 0 END),
		       SUM(CASE WHEN generation_ms > 0 THEN output_count ELSE 0 END),
		       SUM(prefill_ms), SUM(generation_ms)
		FROM timed
		GROUP BY bucket, qualified_model`, append([]any{string(bounds)}, args...)...)
	if err != nil {
		return store.ActivityOverview{}, err
	}
	defer rows.Close()

	byModel := make(map[string]store.ActivityUsage)
	for rows.Next() {
		var bucketIndex int
		var model string
		var usage store.ActivityUsage
		if err := rows.Scan(&bucketIndex, &model, &usage.Requests, &usage.HTTPError,
			&usage.InputTokens, &usage.OutputTokens, &usage.CacheTokens,
			&usage.TimedInputTokens, &usage.TimedOutputTokens, &usage.PromptMs, &usage.DecodeMs); err != nil {
			return store.ActivityOverview{}, err
		}
		overview.Buckets[activityBucketIndex(starts, max(start, queryStarts[bucketIndex]))].Add(usage)
		if len(overview.HourlyTokens) > 0 {
			overview.HourlyTokens[bucketIndex].Add(usage)
		}
		total := byModel[model]
		total.Add(usage)
		byModel[model] = total
	}
	if err := rows.Err(); err != nil {
		return store.ActivityOverview{}, err
	}
	for model, usage := range byModel {
		overview.Models = append(overview.Models, store.ActivityModelUsage{Model: model, ActivityUsage: usage})
	}
	sort.Slice(overview.Models, func(i, j int) bool {
		return overview.Models[i].Model < overview.Models[j].Model
	})

	overview.RecordedModels, err = r.RecordedModels(ctx)
	return overview, err
}

func activityUsageBuckets(starts []int64) []store.ActivityUsageBucket {
	buckets := make([]store.ActivityUsageBucket, len(starts))
	for i, start := range starts {
		buckets[i].Start = start
	}
	return buckets
}

func activityBucketStarts(start, end, seconds int64, zone *time.Location) []int64 {
	if zone == nil {
		zone = time.UTC
	}
	const day = int64(24 * time.Hour / time.Second)
	var starts []int64
	// Start before the window so its first partial bucket keeps its local boundary.
	cursor := start - seconds
	if seconds == day {
		cursor -= day
	}
	for cursor <= end {
		local := time.Unix(cursor, 0).In(zone)
		_, offset := local.Zone()
		wall := cursor + int64(offset)
		remainder := (wall%seconds + seconds) % seconds
		first, last := local.ZoneBounds()
		boundary := remainder == 0
		if !first.IsZero() && cursor == first.Unix() {
			// A clock change can split an hour, but only starts a new day if the date changed.
			previous := local.Add(-time.Second)
			boundary = seconds != day || previous.YearDay() != local.YearDay()
		}
		if boundary {
			if cursor <= start {
				starts = starts[:0]
			}
			starts = append(starts, cursor)
		}
		next := cursor + seconds - remainder
		if !last.IsZero() && last.Unix() > cursor {
			next = min(next, last.Unix())
		}
		cursor = next
	}
	return starts
}

func activityBucketIndex(starts []int64, timestamp int64) int {
	return sort.Search(len(starts), func(i int) bool { return starts[i] > timestamp }) - 1
}

func (r *activityRepository) RecordedModels(ctx context.Context) ([]store.RecordedActivityModel, error) {
	// Each step seeks idx_activity_model_peer to the next distinct pair: the
	// next peer of the same model, else the first pair of the next model. The
	// list then costs two index lookups per pair rather than a scan of every
	// row, which grows without bound in an on-disk store. A single row-value
	// comparison seeks on model_id alone and still reads each model's rows.
	catalog, err := r.read.QueryContext(ctx, `
		WITH RECURSIVE pairs(model_id, peer_id) AS (
			SELECT '', ''
			UNION ALL
			SELECT a.model_id, a.peer_id FROM pairs JOIN activity a ON a.rowid = COALESCE(
				(SELECT rowid FROM activity INDEXED BY idx_activity_model_peer
				 WHERE model_id = pairs.model_id AND peer_id > pairs.peer_id
				 ORDER BY peer_id LIMIT 1),
				(SELECT rowid FROM activity INDEXED BY idx_activity_model_peer
				 WHERE model_id > pairs.model_id
				 ORDER BY model_id, peer_id LIMIT 1))
		)
		SELECT (`+activityModelID+`) AS qualified_model, MAX(peer_id)
		FROM pairs WHERE model_id != '' GROUP BY qualified_model ORDER BY qualified_model`)
	if err != nil {
		return nil, err
	}
	defer catalog.Close()
	models := []store.RecordedActivityModel{}
	for catalog.Next() {
		var model store.RecordedActivityModel
		if err := catalog.Scan(&model.ID, &model.PeerID); err != nil {
			return nil, err
		}
		models = append(models, model)
	}
	return models, catalog.Err()
}

// UpdateReasoningTokens atomically applies the reasoning/visible-output
// split for an existing activity row. The persisted generated count is the
// authority for clamping so an upstream tokenizer cannot make visible output
// negative. It returns false when the row was pruned before the async update.
func (r *activityRepository) UpdateReasoningTokens(ctx context.Context, id, reasoningTokens int) (store.ActivityLogEntry, bool, error) {
	row := r.db.QueryRowContext(ctx, `
		UPDATE activity
		SET
			reasoning_tokens = MIN(MAX(?, 0), generated_tokens),
			output_tokens = generated_tokens - MIN(MAX(?, 0), generated_tokens)
		WHERE id = ? AND generated_tokens >= 0
		RETURNING `+activityFields,
		reasoningTokens,
		reasoningTokens,
		id,
	)
	entry, err := scanActivity(row)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ActivityLogEntry{}, false, nil
	}
	if err != nil {
		return store.ActivityLogEntry{}, false, fmt.Errorf("update activity reasoning tokens: %w", err)
	}
	return entry, true, nil
}

// speedValues reads both histogram source columns in a single scan. Zero
// values mean the speed was not reported and are excluded per column. No
// ORDER BY: store.NewHistogram sorts the values itself.
func speedValues(ctx context.Context, tx *sql.Tx, where string, args []any) (prompt, gen []float64, err error) {
	filter := where
	if filter == "" {
		filter = ` WHERE prompt_per_second > 0 OR tokens_per_second > 0`
	} else {
		filter += ` AND (prompt_per_second > 0 OR tokens_per_second > 0)`
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT prompt_per_second, tokens_per_second FROM activity`+filter, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("activity histogram: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var promptValue, genValue float64
		if err := rows.Scan(&promptValue, &genValue); err != nil {
			return nil, nil, fmt.Errorf("activity histogram row: %w", err)
		}
		if promptValue > 0 {
			prompt = append(prompt, promptValue)
		}
		if genValue > 0 {
			gen = append(gen, genValue)
		}
	}
	return prompt, gen, rows.Err()
}

func (r *activityRepository) Prune(ctx context.Context, maxRows int) error {
	if maxRows <= 0 {
		return nil
	}
	// AUTOINCREMENT ids are monotonic and never reused, so the rows beyond
	// the newest maxRows are exactly those with id <= MAX(id) - maxRows.
	// One statement keeps the per-insert prune cheap; if ids ever become
	// sparse this retains fewer than maxRows rows, which is fine for a
	// bounded recent-activity cap.
	if _, err := r.db.ExecContext(ctx,
		`DELETE FROM activity WHERE id <= (SELECT MAX(id) FROM activity) - ?`, maxRows,
	); err != nil {
		return fmt.Errorf("prune activity: %w", err)
	}
	return nil
}

// activityOrderBy builds a safe ORDER BY clause from the query's sort key and
// direction. Unknown sort keys fall back to "id". A secondary "id" sort keeps
// pagination stable when the primary column has duplicate values.
func activityOrderBy(query store.ActivityQuery) string {
	column, ok := activitySortColumns[query.Sort]
	if !ok {
		column = "id"
	}
	direction := "DESC"
	if strings.EqualFold(query.Order, "asc") {
		direction = "ASC"
	}
	if column == "id" {
		return " ORDER BY id " + direction
	}
	return " ORDER BY " + column + " " + direction + ", id " + direction
}

// activityWhere builds a parameterized WHERE clause from a filter. It returns
// an empty string when nothing is filtered. Callers append further conditions
// with " AND ...", so the clause is always a single unparenthesized conjunction.
func activityWhere(filter store.ActivityFilter) (string, []any) {
	var conditions []string
	var args []any

	addModels := func(column string, values []string) {
		models := make([]string, 0, len(values))
		for _, model := range values {
			if model = strings.TrimSpace(model); model != "" {
				models = append(models, model)
			}
		}
		if len(models) == 0 {
			return
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(models)), ", ")
		conditions = append(conditions, column+" IN ("+placeholders+")")
		for _, model := range models {
			args = append(args, model)
		}
	}
	addModels("model_id", filter.Models)
	addModels("("+activityModelID+")", filter.ModelScope)

	if !filter.Start.IsZero() {
		conditions = append(conditions, "ts_created >= ?")
		args = append(args, filter.Start.Unix())
	}
	if !filter.End.IsZero() {
		conditions = append(conditions, "ts_created <= ?")
		args = append(args, filter.End.Unix())
	}
	if filter.MinID > 0 {
		conditions = append(conditions, "id >= ?")
		args = append(args, filter.MinID)
	}
	if filter.MaxID > 0 {
		conditions = append(conditions, "id <= ?")
		args = append(args, filter.MaxID)
	}
	if filter.SrcPrefix != "" {
		// A bounded lexical range is a literal prefix match (SQL wildcard
		// characters remain data) and can use idx_activity_src_created_id.
		conditions = append(conditions, "src >= ? AND src < ?")
		args = append(args, filter.SrcPrefix, filter.SrcPrefix+"\U0010FFFF")
	}

	if len(conditions) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func marshalMetadata(metadata map[string]string) (string, error) {
	if len(metadata) == 0 {
		return "", nil
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		return "", fmt.Errorf("marshal activity metadata: %w", err)
	}
	return string(data), nil
}

type activityScanner interface {
	Scan(dest ...any) error
}

func scanActivity(scanner activityScanner) (store.ActivityLogEntry, error) {
	var entry store.ActivityLogEntry
	var ts int64
	var metadataJSON string
	if err := scanner.Scan(
		&entry.ID,
		&ts,
		&entry.Src,
		&entry.Model,
		&entry.ReqPath,
		&entry.RespContentType,
		&entry.RespStatusCode,
		&entry.Tokens.CachedTokens,
		&entry.Tokens.DraftTokens,
		&entry.Tokens.DraftAccTokens,
		&entry.Tokens.DraftRounds,
		&entry.Tokens.InputTokens,
		&entry.Tokens.GeneratedTokens,
		&entry.Tokens.OutputTokens,
		&entry.Tokens.PromptMs,
		&entry.Tokens.DecodeMs,
		&entry.Tokens.QueueMs,
		&entry.Tokens.CacheRestoreMs,
		&entry.Tokens.PromptPerSecond,
		&entry.Tokens.TokensPerSecond,
		&entry.DurationMs,
		&entry.ErrorMsg,
		&metadataJSON,
		&entry.Task,
		&entry.Route,
		&entry.PeerID,
		&entry.Tokens.ReasoningTokens,
		&entry.CaptureID,
	); err != nil {
		return store.ActivityLogEntry{}, fmt.Errorf("scan activity: %w", err)
	}
	entry.Timestamp = time.Unix(ts, 0)
	if metadataJSON != "" {
		if err := json.Unmarshal([]byte(metadataJSON), &entry.Metadata); err != nil {
			return store.ActivityLogEntry{}, fmt.Errorf("unmarshal activity metadata: %w", err)
		}
	}
	return entry, nil
}
