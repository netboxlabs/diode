package reconciler

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// defaultProcessorGracefulShutdownTimeout bounds how long a processor may work
// on the batch it holds after it is asked to stop. Work still running then is
// aborted, which leaves its ingestion_logs rows in the in-progress state.
// ResetApplyingIngestionLogs requeues the APPLYING ones at the next start.
// Nothing requeues the OPEN ones that a plan-only processor claimed.
//
// It stays under the 30s Kubernetes termination grace period and the 30s
// stop_grace_period in docker-compose.yaml, so a drain ends before the
// container is killed.
//
// Var (not const) so package-internal tests can shrink it.
var defaultProcessorGracefulShutdownTimeout = 20 * time.Second

// drainer runs a processor's loop so that a stop lets the batch in hand
// finish. The zero value is ready to use.
type drainer struct {
	// mx protects cancel and done, set by run and read by stop. cancel asks
	// the loop to stop, done closes when run has returned.
	mx     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// run calls loop and returns its result. Cancelling the parent ctx and calling
// stop both cancel the ctx that loop gets: loop must then take no new work and
// return once the work it holds is done. It must do that work with workCtx,
// which stays alive for defaultProcessorGracefulShutdownTimeout after the stop.
func (d *drainer) run(ctx context.Context, logger *slog.Logger, name string, loop func(ctx, workCtx context.Context) error) error {
	logger.Info("starting component", "name", name)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	defer close(done)

	d.mx.Lock()
	d.cancel, d.done = cancel, done
	d.mx.Unlock()

	timeout := defaultProcessorGracefulShutdownTimeout
	workCtx, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	disarm := context.AfterFunc(ctx, func() {
		select {
		case <-workCtx.Done():
		case <-time.After(timeout):
			logger.Warn("component did not finish its work within timeout, forcing cancel", "name", name, "timeout", timeout)
			abort()
		}
	})
	defer disarm()

	return loop(ctx, workCtx)
}

// stop asks the loop to stop and waits until run has returned. It does nothing
// if run was never called.
func (d *drainer) stop(logger *slog.Logger, name string) {
	logger.Info("stopping component", "name", name)

	d.mx.Lock()
	cancel, done := d.cancel, d.done
	d.mx.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
