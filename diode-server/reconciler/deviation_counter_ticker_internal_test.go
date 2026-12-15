package reconciler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

type tickRecord struct {
	success bool
	overran bool
	seconds float64
}

type fakeTickMetrics struct {
	mu      sync.Mutex
	records []tickRecord
}

func (m *fakeTickMetrics) record(_ context.Context, success, overran bool, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, tickRecord{success, overran, seconds})
}

type foldResult struct {
	sleep time.Duration
	err   error
}

// runTicker runs the ticker until every result was returned once, then stops
// it and returns the log output and the recorded ticks.
func runTicker(t *testing.T, interval time.Duration, results []foldResult) (string, []tickRecord) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	metrics := &fakeTickMetrics{}
	calls := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunDeviationCounterTicker(ctx, logger, interval, func(context.Context) (int64, error) {
			r := results[calls]
			calls++
			time.Sleep(r.sleep)
			if calls == len(results) {
				defer cancel()
			}
			return 1, r.err
		}, metrics.record)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the ticker did not stop")
	}
	require.Equal(t, len(results), calls)
	return logs.String(), metrics.records
}

func TestRunDeviationCounterTicker(t *testing.T) {
	const interval = 20 * time.Millisecond

	t.Run("the ticker folds once per interval until it stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*interval+interval/2)
			defer cancel()
			metrics := &fakeTickMetrics{}
			folds := 0

			RunDeviationCounterTicker(ctx, slog.New(slog.DiscardHandler), interval, func(ctx context.Context) (int64, error) {
				require.NoError(t, ctx.Err(), "folded after the ticker stopped")
				folds++
				return 1, nil
			}, metrics.record)

			require.Equal(t, 3, folds)
			require.Len(t, metrics.records, 3)
		})
	})

	// A tick and the cancellation fall due together here: the ticker
	// fires while the fold runs, and the fold stops the ticker as it returns.
	t.Run("a ticker stopped during a fold does not fold on the tick that fell due meanwhile", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			for range 64 {
				// The deadline only ends a ticker that never folds.
				ctx, cancel := context.WithTimeout(context.Background(), 10*interval)
				folds := 0

				RunDeviationCounterTicker(ctx, slog.New(slog.DiscardHandler), interval, func(ctx context.Context) (int64, error) {
					require.NoError(t, ctx.Err(), "folded after the ticker stopped")
					folds++
					time.Sleep(2 * interval)
					cancel()
					return 1, nil
				}, (&fakeTickMetrics{}).record)

				require.Equal(t, 1, folds)
			}
		})
	})

	t.Run("a fold within the interval records a tick and logs no error", func(t *testing.T) {
		logs, records := runTicker(t, interval, []foldResult{{}, {}})

		require.Len(t, records, 2)
		for _, r := range records {
			require.True(t, r.success)
			require.False(t, r.overran)
			require.Less(t, r.seconds, interval.Seconds())
		}
		require.NotContains(t, logs, "level=ERROR")
		require.Equal(t, 2, strings.Count(logs, `level=DEBUG msg="folded the deviation counter log"`))
		require.Contains(t, logs, "folded=1")
	})

	for _, tc := range []struct {
		name    string
		took    time.Duration
		overran bool
	}{
		{name: "a fold that takes exactly the interval does not overrun", took: interval},
		{name: "a fold that takes a nanosecond longer than the interval overruns", took: interval + time.Nanosecond, overran: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var logs bytes.Buffer
				metrics := &fakeTickMetrics{}

				RunDeviationCounterTicker(ctx, slog.New(slog.NewTextHandler(&logs, nil)), interval, func(context.Context) (int64, error) {
					time.Sleep(tc.took)
					cancel()
					return 1, nil
				}, metrics.record)

				require.Equal(t, []tickRecord{{success: true, overran: tc.overran, seconds: tc.took.Seconds()}}, metrics.records)
				require.Equal(t, tc.overran, strings.Contains(logs.String(), "took longer than the tick interval"))
			})
		})
	}

	// A fold of 3.5 intervals has run longer than the interval at 2 and 3
	// intervals, so it is reported twice while it runs, then once when done.
	t.Run("a fold that outlasts the interval is reported while it runs and when it ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var logs bytes.Buffer
			metrics := &fakeTickMetrics{}

			RunDeviationCounterTicker(ctx, slog.New(slog.NewTextHandler(&logs, nil)), interval, func(context.Context) (int64, error) {
				time.Sleep(3*interval + interval/2)
				cancel()
				return 1, nil
			}, metrics.record)

			require.Equal(t, []tickRecord{
				{success: false, overran: true, seconds: (2 * interval).Seconds()},
				{success: false, overran: true, seconds: (3 * interval).Seconds()},
				{success: true, overran: true, seconds: (3*interval + interval/2).Seconds()},
			}, metrics.records)
			require.Equal(t, 2, strings.Count(logs.String(), "still running after the tick interval"))
			require.Equal(t, 1, strings.Count(logs.String(), "took longer than the tick interval"))
		})
	})

	t.Run("a zero interval ticks every second", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second+time.Second/2)
			defer cancel()
			folds := 0

			RunDeviationCounterTicker(ctx, slog.New(slog.DiscardHandler), 0, func(context.Context) (int64, error) {
				folds++
				return 1, nil
			}, (&fakeTickMetrics{}).record)

			require.Equal(t, 3, folds)
		})
	})

	// runTicker cancels the context while the last fold returns, so that fold
	// fails during shutdown.
	t.Run("a fold that fails because the ticker stops is not reported", func(t *testing.T) {
		logs, records := runTicker(t, interval, []foldResult{{}, {err: context.Canceled}})

		require.Len(t, records, 1)
		require.True(t, records[0].success)
		require.NotContains(t, logs, "level=ERROR")
	})

	t.Run("a database without the counter log skips ticks until it has one", func(t *testing.T) {
		noLog := foldResult{err: ops.ErrNoCounterLog}
		logs, records := runTicker(t, interval, []foldResult{noLog, noLog, {}, {}})

		require.Len(t, records, 2)
		require.True(t, records[0].success)
		require.True(t, records[1].success)
		require.NotContains(t, logs, "level=ERROR")
		require.Equal(t, 1, strings.Count(logs, "level=WARN"))
		require.Contains(t, logs, "has no deviation counter log yet")
		require.Equal(t, 1, strings.Count(logs, "has a deviation counter log now"))
	})

	t.Run("a failed fold logs an error, records a failure and the ticker keeps ticking", func(t *testing.T) {
		logs, records := runTicker(t, interval, []foldResult{{err: errors.New("boom")}, {}})

		require.Len(t, records, 2)
		require.False(t, records[0].success)
		require.True(t, records[1].success)
		require.Contains(t, logs, "level=ERROR")
		require.Contains(t, logs, "boom")
	})
}

func TestDeviationCounterTicker(t *testing.T) {
	const interval = 20 * time.Millisecond
	fold := func(context.Context) (int64, error) { return 1, nil }

	t.Run("it is named after the reconciler", func(t *testing.T) {
		ticker := NewDeviationCounterTicker(slog.New(slog.DiscardHandler), interval, fold, (&fakeTickMetrics{}).record)
		require.Equal(t, "reconciler-deviation-counter-ticker", ticker.Name())
	})

	t.Run("it folds on every tick until it is stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			metrics := &fakeTickMetrics{}
			ticker := NewDeviationCounterTicker(slog.New(slog.DiscardHandler), interval, fold, metrics.record)
			done := make(chan error, 1)
			go func() { done <- ticker.Start(context.Background()) }()

			time.Sleep(3*interval + interval/2)
			require.NoError(t, ticker.Stop())
			require.NoError(t, <-done)
			require.Len(t, metrics.records, 3)
		})
	})

	t.Run("it stops when its context ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), interval+interval/2)
			defer cancel()
			metrics := &fakeTickMetrics{}

			require.NoError(t, NewDeviationCounterTicker(slog.New(slog.DiscardHandler), interval, fold, metrics.record).Start(ctx))
			require.Len(t, metrics.records, 1)
		})
	})

	t.Run("a stop that comes before the start ends it without a fold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			metrics := &fakeTickMetrics{}
			ticker := NewDeviationCounterTicker(slog.New(slog.DiscardHandler), interval, fold, metrics.record)
			require.NoError(t, ticker.Stop())
			require.NoError(t, ticker.Stop())

			require.NoError(t, ticker.Start(context.Background()))
			require.Empty(t, metrics.records)
		})
	})
}
