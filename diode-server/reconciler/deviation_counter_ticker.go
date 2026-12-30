package reconciler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// FoldFunc moves about maxEntries of the oldest deviation counter log
// entries into the counters, in one transaction inside Postgres, and returns
// how many entries it moved.
type FoldFunc func(ctx context.Context, maxEntries int32) (int64, error)

// RecordTickFunc records one tick's folding: whether it succeeded, whether it
// took longer than the tick interval, and how long it took.
type RecordTickFunc func(ctx context.Context, success, overran bool, seconds float64)

const (
	// foldBatchSize caps one fold, so that every fold ends in a bounded time
	// (about 0.3 s for a full batch) and commits its progress, whatever the
	// size of the log.
	foldBatchSize = 100_000
	// foldBatchTimeout ends a fold that hangs, on a connection that never
	// answers; a full batch takes a fraction of it. The fold rolls back, and
	// the next tick folds its entries again.
	foldBatchTimeout = 30 * time.Second
)

// DeviationCounterTicker is the server component that folds the deviation
// counter log on a ticker.
type DeviationCounterTicker struct {
	logger   *slog.Logger
	interval time.Duration
	fold     FoldFunc
	record   RecordTickFunc
	stop     chan struct{}
	stopOnce sync.Once
}

// NewDeviationCounterTicker returns a component that calls fold every interval.
func NewDeviationCounterTicker(logger *slog.Logger, interval time.Duration, fold FoldFunc, record RecordTickFunc) *DeviationCounterTicker {
	return &DeviationCounterTicker{logger: logger, interval: interval, fold: fold, record: record, stop: make(chan struct{})}
}

// Name returns the name of the component.
func (t *DeviationCounterTicker) Name() string {
	return "reconciler-deviation-counter-ticker"
}

// Start folds on every tick until Stop is called or ctx is done.
func (t *DeviationCounterTicker) Start(ctx context.Context) error {
	t.logger.Info("starting component", "name", t.Name(), "interval", t.interval)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-t.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	RunDeviationCounterTicker(ctx, t.logger, t.interval, t.fold, t.record)
	return nil
}

// Stop ends Start, also when it comes first.
func (t *DeviationCounterTicker) Stop() error {
	t.logger.Info("stopping component", "name", t.Name())
	t.stopOnce.Do(func() { close(t.stop) })
	return nil
}

// RunDeviationCounterTicker folds the counter log every interval until ctx is
// done. The interval must be positive. A tick folds batches of about
// foldBatchSize entries until one comes back short or the interval has
// passed; each batch commits on its own. Every tick is passed to record once.
// A tick that fails or takes longer than interval is logged as an error. Ticks
// never overlap: of the ticks that fall due during a slow one, one is kept and
// the rest dropped, so a backlog drains without pause.
//
// A tick whose fold reports ops.ErrNoCounterLog is skipped: the database has
// not been migrated yet, and the triggers still update the counters
// themselves. Such ticks are neither recorded nor logged as errors; a warning
// marks when skipping starts and an info line when it stops.
func RunDeviationCounterTicker(ctx context.Context, logger *slog.Logger, interval time.Duration, fold FoldFunc, record RecordTickFunc) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	l := &foldLoop{logger: logger, interval: interval, fold: fold, record: record}
	for waitForTick(ctx, ticker.C) {
		l.tick(ctx)
	}
}

// waitForTick blocks until the next tick and reports whether to fold on it:
// false once ctx is done, also when a tick and the cancellation are ready together.
func waitForTick(ctx context.Context, ticks <-chan time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-ticks:
		return ctx.Err() == nil
	}
}

type foldLoop struct {
	logger   *slog.Logger
	interval time.Duration
	fold     FoldFunc
	record   RecordTickFunc
	skipping bool
}

// tick folds the log and reports the outcome. A fold that fails because ctx
// was cancelled meanwhile is shutdown, not a failure, and is not reported.
func (l *foldLoop) tick(ctx context.Context) {
	start := time.Now()
	folded, err := l.drain(ctx, start)
	took := time.Since(start)
	if err != nil && ctx.Err() != nil {
		return
	}
	if l.skipped(err) {
		return
	}
	l.report(ctx, folded, err, took)
}

// drain folds batches until one comes back short, one fails, or the interval
// has passed since start. It checks the clock between batches, so a batch is
// never cut short and its progress is kept.
func (l *foldLoop) drain(ctx context.Context, start time.Time) (int64, error) {
	var total int64
	for {
		folded, err := l.foldBatch(ctx)
		total += folded
		if err != nil || folded < foldBatchSize || time.Since(start) >= l.interval {
			return total, err
		}
	}
}

// foldBatch folds one batch within foldBatchTimeout.
func (l *foldLoop) foldBatch(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, foldBatchTimeout)
	defer cancel()
	return l.fold(ctx, foldBatchSize)
}

// skipped reports whether the tick found no counter log, and logs when
// skipping starts and when it stops. Only a fold that succeeds shows that the
// database has the log.
func (l *foldLoop) skipped(err error) bool {
	if errors.Is(err, ops.ErrNoCounterLog) {
		if !l.skipping {
			l.logger.Warn("the database has no deviation counter log yet; skipping deviation counter ticks until it is migrated")
			l.skipping = true
		}
		return true
	}
	if l.skipping && err == nil {
		l.logger.Info("the database has a deviation counter log now; folding it on every tick")
		l.skipping = false
	}
	return false
}

// report records the tick and logs a failure or an overrun as an error.
func (l *foldLoop) report(ctx context.Context, folded int64, err error, took time.Duration) {
	overran := took > l.interval
	l.record(ctx, err == nil, overran, took.Seconds())
	switch {
	case err != nil:
		l.logger.Error("failed to fold the deviation counter log", "error", err, "duration", took, "folded", folded)
	case overran:
		l.logger.Error("folding the deviation counter log took longer than the tick interval",
			"duration", took, "interval", l.interval, "folded", folded)
	default:
		l.logger.Debug("folded the deviation counter log", "duration", took, "folded", folded)
	}
}
