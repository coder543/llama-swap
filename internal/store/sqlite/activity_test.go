package sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mostlygeek/llama-swap/internal/store"
)

// Every sort key the store package accepts must map to a SQL column here, and
// nothing outside that whitelist may be sortable.
func TestActivity_SortColumnsCoverStoreKeys(t *testing.T) {
	keys := store.ActivitySortKeys()
	for _, key := range keys {
		if _, ok := activitySortColumns[key]; !ok {
			t.Errorf("store sort key %q has no SQL column", key)
		}
	}
	if len(activitySortColumns) != len(keys) {
		t.Errorf("activitySortColumns has %d entries, store has %d keys", len(activitySortColumns), len(keys))
	}
	for key := range activitySortColumns {
		if !store.ValidActivitySortKey(key) {
			t.Errorf("SQL sort column key %q is not a store sort key", key)
		}
	}
}

func TestActivity_TotalsAndHistograms(t *testing.T) {
	st, err := New("")
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	ctx := t.Context()
	repo := st.Activity()

	// With one model, the uncached filtered queries provide a reference for
	// both the materialized totals and the cached histograms.
	check := func(count int) store.ActivityStats {
		t.Helper()
		page, err := repo.List(ctx, store.ActivityQuery{Limit: 1})
		require.NoError(t, err)
		require.Equal(t, count, page.Total)
		require.Equal(t, count, page.TotalPages)

		want, err := repo.Stats(ctx, store.ActivityStatsQuery{Model: "m"})
		require.NoError(t, err)
		got, err := repo.Stats(ctx, store.ActivityStatsQuery{})
		require.NoError(t, err)
		require.Equal(t, want, got)
		return got
	}

	check(0)
	entry, err := repo.Insert(ctx, store.ActivityLogEntry{Model: "m", Tokens: store.TokenMetrics{
		InputTokens: 11, GeneratedTokens: 20, OutputTokens: 20, CachedTokens: -1,
		PromptPerSecond: 123, TokensPerSecond: 45,
	}})
	require.NoError(t, err)
	first := check(1)
	require.Zero(t, first.TotalCacheTokens)
	// Callers must not be able to mutate either the cached result or its bins.
	first.PromptHistogram.Bins[0] = 99
	first.GenerationHistogram.Min = 10
	cached := check(1)
	cached.GenerationHistogram.Bins[0] = 99
	cached.PromptHistogram.Max = 10

	_, found, err := repo.UpdateReasoningTokens(ctx, entry.ID, 8)
	require.NoError(t, err)
	require.True(t, found)
	updated := check(1)
	require.Equal(t, 8, updated.TotalReasoningTokens)
	require.Equal(t, 12, updated.TotalOutputTokens)

	_, err = repo.Insert(ctx, store.ActivityLogEntry{Model: "m", Tokens: store.TokenMetrics{CachedTokens: 7}})
	require.NoError(t, err)
	require.Equal(t, 7, check(2).TotalCacheTokens)
	_, err = repo.Insert(ctx, store.ActivityLogEntry{Model: "m", Tokens: store.TokenMetrics{TokensPerSecond: 135}})
	require.NoError(t, err)
	require.Equal(t, 90.0, check(3).GenerationHistogram.P50)

	require.NoError(t, repo.Prune(ctx, 2))
	pruned := check(2)
	require.Equal(t, 3, pruned.TotalRequests)
	require.Nil(t, pruned.PromptHistogram)
	require.Equal(t, 135.0, pruned.GenerationHistogram.P50)

	_, err = st.db.ExecContext(ctx, "UPDATE activity SET prompt_per_second = 25, cache_tokens = -1 WHERE id = 2")
	require.NoError(t, err)
	changed := check(2)
	require.Zero(t, changed.TotalCacheTokens)
	require.Equal(t, 25.0, changed.PromptHistogram.P50)
}

func TestActivity_ConcurrentStats(t *testing.T) {
	st, ctx := seedFilterActivity(t)
	_, err := st.db.ExecContext(ctx, "UPDATE activity SET prompt_per_second = 25, tokens_per_second = 10")
	require.NoError(t, err)
	for range 8 {
		t.Run("reader", func(t *testing.T) {
			t.Parallel()
			stats, err := st.Activity().Stats(ctx, store.ActivityStatsQuery{})
			require.NoError(t, err)
			require.Equal(t, []int{5}, stats.PromptHistogram.Bins)
			require.Equal(t, []int{5}, stats.GenerationHistogram.Bins)
			stats.PromptHistogram.Bins[0] = 0
		})
	}
}
