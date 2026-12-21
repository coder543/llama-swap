package sqlite

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestStore_ReasoningSchemaUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int64
		private bool
	}{
		{"original", 1, false},
		{"upstream source", 2, false},
		{"upstream cache", 3, false},
		{"deployed private reasoning", 2, true},
		{"private 4", 4, true},
		{"private 5", 5, true},
		{"upstream metrics", 4, false},
		{"upstream v285", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "activity.sqlite")
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			t.Cleanup(func() { db.Close() })
			db.SetMaxOpenConns(1)
			migrations, err := fs.Sub(migrationFS, "migrations")
			require.NoError(t, err)
			provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations)
			require.NoError(t, err)
			version := tc.version
			if tc.private {
				version = min(3, version)
				if version == 2 {
					version = 1
				}
			}
			_, err = provider.UpTo(ctx, version)
			require.NoError(t, err)
			if tc.private {
				_, err = db.ExecContext(ctx, `
					ALTER TABLE activity RENAME COLUMN output_tokens TO generated_tokens;
					ALTER TABLE activity ADD COLUMN reasoning_tokens INTEGER NOT NULL DEFAULT 0;
					ALTER TABLE activity ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
					INSERT INTO activity (ts_created, model_id, generated_tokens, reasoning_tokens, output_tokens)
					VALUES (1, 'legacy', 42, 12, 30);
				`)
				require.NoError(t, err)
				if tc.version == 2 {
					_, err = db.ExecContext(ctx, "INSERT INTO goose_db_version(version_id, is_applied) VALUES (2, 1)")
				} else {
					for v := 4; v <= int(tc.version); v++ {
						_, err = db.ExecContext(ctx, "INSERT INTO goose_db_version(version_id, is_applied) VALUES (?, 1)", v)
						require.NoError(t, err)
					}
					if tc.version == 5 {
						_, err = db.ExecContext(ctx, "CREATE TABLE activity_totals(singleton INTEGER PRIMARY KEY, row_count INTEGER); INSERT INTO activity_totals VALUES(1,1)")
					}
				}
			} else {
				_, err = db.ExecContext(ctx, `
					INSERT INTO activity (ts_created, model_id, output_tokens)
					VALUES (1, 'legacy', 42);
				`)
			}
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "UPDATE activity SET req_path = '/v1/chat/completions'")
			require.NoError(t, err)
			if tc.private && tc.version == 5 {
				_, err = db.ExecContext(ctx, "UPDATE activity SET input_tokens = 22, cache_tokens = 4096, prompt_per_second = 11")
				require.NoError(t, err)
			}
			if !tc.private && tc.version >= 4 {
				_, err = db.ExecContext(ctx, "UPDATE activity SET reasoning_tokens = 12, task='chat'")
				require.NoError(t, err)
			}
			if !tc.private && tc.version >= 2 {
				_, err = db.ExecContext(ctx, "UPDATE activity SET src = 'ip:127.0.0.1'")
				require.NoError(t, err)
			}
			require.NoError(t, db.Close())

			// Open twice to catch accidental replay of an applied migration.
			for range 2 {
				st, err := New(path, "")
				require.NoError(t, err)
				page, err := st.Activity().List(ctx, store.ActivityQuery{})
				require.NoError(t, err)
				require.Len(t, page.Data, 1)
				tokens := page.Data[0].Tokens
				stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
				require.NoError(t, err)
				require.Equal(t, tokens.GeneratedTokens, stats.TotalGeneratedTokens)
				require.Equal(t, tokens.OutputTokens, stats.TotalOutputTokens)
				require.Equal(t, max(tokens.ReasoningTokens, 0), stats.TotalReasoningTokens)
				require.Equal(t, "chat", page.Data[0].Task)
				require.Equal(t, 1, page.Total)
				require.Equal(t, 42, tokens.GeneratedTokens)
				if tc.private && tc.version == 5 {
					// Preserve the raw historical row. Graphs and Diagnostics
					// use the whole prompt and the complete decode count.
					require.Equal(t, 22, tokens.InputTokens)
					require.Equal(t, 4096, tokens.CachedTokens)
					window := store.ActivityFilter{Start: time.Unix(0, 0), End: time.Unix(300, 0)}
					graph, err := st.Activity().Overview(ctx, window, time.Hour)
					require.NoError(t, err)
					require.EqualValues(t, 4118, graph.Buckets[0].InputTokens)
					require.EqualValues(t, 22, graph.Buckets[0].TimedInputTokens)
					require.EqualValues(t, 42, graph.Buckets[0].OutputTokens)
					require.EqualValues(t, 2000, graph.Buckets[0].PromptMs)
					diagnostics, err := st.Activity().Diagnostics(ctx, window, time.Hour)
					require.NoError(t, err)
					require.Equal(t, store.ActivityTokenRatio{Numerator: 4096, Denominator: 4118}, diagnostics.Buckets[0].Cache)
					require.Equal(t, store.ActivityTokenRatio{Numerator: 12, Denominator: 42}, diagnostics.Buckets[0].Reasoning)
				}
				if tc.private || tc.version >= 4 {
					require.Equal(t, 12, tokens.ReasoningTokens)
					require.Equal(t, 30, tokens.OutputTokens)
				} else {
					require.Equal(t, -1, tokens.ReasoningTokens)
					require.Equal(t, 42, tokens.OutputTokens)
				}
				if !tc.private && tc.version >= 2 {
					require.Equal(t, "ip:127.0.0.1", page.Data[0].Src)
				}
				_, _, err = st.Cache().Get(ctx, "missing")
				require.NoError(t, err)
				require.NoError(t, st.Close())
			}
		})
	}
}

func TestStore_UpdateReasoningTokens(t *testing.T) {
	ctx := context.Background()
	st, err := New("", "")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	entry, err := st.Activity().Insert(ctx, store.ActivityLogEntry{
		Model:    "test",
		Src:      "ip:127.0.0.1",
		Tokens:   store.TokenMetrics{GeneratedTokens: 10, OutputTokens: 10},
		Metadata: map[string]string{"trace": "abc"},
	})
	require.NoError(t, err)
	for _, count := range []int{3, 99, -2} {
		updated, found, err := st.Activity().UpdateReasoningTokens(ctx, entry.ID, count)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, 10, updated.Tokens.GeneratedTokens)
		require.Equal(t, min(max(count, 0), 10), updated.Tokens.ReasoningTokens)
		require.Equal(t, 10-min(max(count, 0), 10), updated.Tokens.OutputTokens)
		require.Equal(t, entry.Src, updated.Src)
		require.Equal(t, entry.Metadata, updated.Metadata)
	}
	_, found, err := st.Activity().UpdateReasoningTokens(ctx, entry.ID+1, 1)
	require.NoError(t, err)
	require.False(t, found)
	stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
	require.NoError(t, err)
	require.Equal(t, 10, stats.TotalGeneratedTokens)
	require.Zero(t, stats.TotalReasoningTokens)
	require.Equal(t, 10, stats.TotalOutputTokens)
}

func TestStore_LegacyActivityTaskBackfill(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "activity.sqlite")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	migrations, err := fs.Sub(migrationFS, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, migrations)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 3)
	require.NoError(t, err)

	cases := []struct{ path, task string }{
		{"/chat/completions", "chat"}, {"/completions", "chat"},
		{"/responses", "chat"}, {"/messages", "chat"},
		{"/messages/count_tokens", "token_count"}, {"/embeddings", "embedding"},
		{"/systemone", "decision"}, {"/v/systemone", "decision"},
		{"/v1/tasks/run", "audio"}, {"/v1/realtime", "realtime"},
		{"/rerank", "rerank"}, {"/reranking", "rerank"},
		{"/upstream/m/props", ""}, {"/custom", ""},
	}
	for _, tc := range cases {
		_, err = db.ExecContext(ctx, "INSERT INTO activity(ts_created, model_id, req_path) VALUES (1, 'old', ?)", tc.path)
		require.NoError(t, err)
	}
	_, err = provider.Up(ctx)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO activity(ts_created, model_id, req_path, task) VALUES (1, 'existing', '/messages', 'custom')")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	st, err := New(path, "")
	require.NoError(t, err)
	defer st.Close()
	page, err := st.Activity().List(ctx, store.ActivityQuery{Sort: "id", Order: "asc"})
	require.NoError(t, err)
	require.Len(t, page.Data, len(cases)+1)
	for i, tc := range cases {
		require.Equal(t, tc.task, page.Data[i].Task, tc.path)
	}
	require.Equal(t, "custom", page.Data[len(cases)].Task)
}
