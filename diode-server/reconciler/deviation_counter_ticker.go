package reconciler

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// FoldFunc moves the deviation counter log into the counters, all of it inside
// Postgres, and returns how many log entries it moved.
type FoldFunc func(context.Context) (int64, error)

// RecordTickFunc records one fold: whether it succeeded, whether it took longer
// than the tick interval, and how long it took.
type RecordTickFunc func(ctx context.Context, success, overran bool, seconds float64)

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

// RunDeviationCounterTicker calls fold every interval until ctx is done; a
// zero interval means one second. A fold that fails or takes longer than
// interval is logged as an error, and every fold is passed to record. A fold
// still running after interval is reported once per interval while it runs,
// as a warning and a failed tick. Folds never overlap: of the ticks that fall
// due during a slow fold, one is kept and the rest dropped.
//
// A tick whose fold reports ops.ErrNoCounterLog is skipped: the database has
// not been migrated yet, and the triggers still update the counters
// themselves. Such ticks are neither recorded nor logged as errors; a warning
// marks when skipping starts and an info line when it stops.
func RunDeviationCounterTicker(ctx context.Context, logger *slog.Logger, interval time.Duration, fold FoldFunc, record RecordTickFunc) {
	interval = cmp.Or(interval, time.Second)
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

// tick folds once and reports the outcome. A fold that fails because ctx was
// cancelled meanwhile is shutdown, not a failure, and is not reported.
func (l *foldLoop) tick(ctx context.Context) {
	start := time.Now()
	done, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		l.watch(ctx, start, done)
	}()
	folded, err := l.fold(ctx)
	close(done)
	<-watched
	took := time.Since(start)
	if err != nil && ctx.Err() != nil {
		return
	}
	if l.skipped(err) {
		return
	}
	l.report(ctx, folded, err, took)
}

// watch reports a fold that has run longer than the interval, once per
// interval until done closes: a warning, and a failed tick. A fold that waits
// on a lock has no deadline, and the other replicas' folds skip while it
// holds the fold lock, so this is how a stuck fold shows.
func (l *foldLoop) watch(ctx context.Context, start time.Time, done <-chan struct{}) {
	t := time.NewTicker(l.interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			running := time.Since(start)
			if running <= l.interval {
				continue
			}
			l.logger.Warn("the deviation counter fold is still running after the tick interval",
				"running", running, "interval", l.interval)
			l.record(ctx, false, true, running.Seconds())
		}
	}
}

// skipped reports whether the tick found no counter log, and logs when
// skipping starts and when it stops.
func (l *foldLoop) skipped(err error) bool {
	if errors.Is(err, ops.ErrNoCounterLog) {
		if !l.skipping {
			l.logger.Warn("the database has no deviation counter log yet; skipping deviation counter ticks until it is migrated")
			l.skipping = true
		}
		return true
	}
	if l.skipping {
		l.logger.Info("the database has a deviation counter log now; folding it on every tick")
		l.skipping = false
	}
	return false
}

// report records the fold and logs a failure or an overrun as an error.
func (l *foldLoop) report(ctx context.Context, folded int64, err error, took time.Duration) {
	overran := took > l.interval
	l.record(ctx, err == nil, overran, took.Seconds())
	switch {
	case err != nil:
		l.logger.Error("failed to fold the deviation counter log", "error", err, "duration", took)
	case overran:
		l.logger.Error("folding the deviation counter log took longer than the tick interval",
			"duration", took, "interval", l.interval, "folded", folded)
	default:
		l.logger.Debug("folded the deviation counter log", "duration", took, "folded", folded)
	}
}
