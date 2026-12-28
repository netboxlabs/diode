package reconciler

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
	"github.com/netboxlabs/diode/diode-server/telemetry"
)

// AutoApplyPolicy decides per-record whether an already-planned change set
// should bypass the OPEN review queue and be applied immediately. Returns
// true to apply, false to leave the row in OPEN for manual review.
type AutoApplyPolicy func(log *reconcilerpb.IngestionLog, cs *changeset.ChangeSet) bool

// IngestionLogProcessorOption is a functional option for IngestionLogProcessor.
type IngestionLogProcessorOption func(*IngestionLogProcessor)

// WithAutoApplyPolicy attaches a per-record auto-apply policy. When set,
// matching records are applied immediately rather than left in OPEN.
//
// Layers on top of the cfg.AutoApplyChangesets default: it only widens
// auto-apply for matching records, never restricts. The boot-time decision
// between IngestionLogProcessor (plan-only) and AutoApplyProcessor (plan +
// apply) is unchanged.
func WithAutoApplyPolicy(policy AutoApplyPolicy) IngestionLogProcessorOption {
	return func(p *IngestionLogProcessor) {
		p.autoApplyPolicy = policy
	}
}

const (
	defaultIngestionLogPollInterval = 100 * time.Millisecond
	defaultIngestionLogIdleInterval = time.Second
	defaultIngestionLogBatchSize    = 100
)

// defaultProcessorGracefulShutdownTimeout bounds how long Stop / parent-ctx
// cancellation waits for in-flight batches to drain before force-canceling
// the work ctx and aborting any still-running HTTP/DB calls. Without this
// window, a canceled batch leaves ingestion_logs rows orphaned in the
// in-progress state (OPEN for plan-only, APPLYING for auto-apply) until
// the next pod restart calls ResetApplyingIngestionLogs.
//
// It stays under the 30s Kubernetes termination grace period, so a drain
// ends before the pod is killed.
//
// Var (not const) so package-internal tests can shrink it.
var defaultProcessorGracefulShutdownTimeout = 20 * time.Second

// BackpressureFunc returns true when the processor should back off to reduce
// Postgres contention (e.g., during heavy Redis stream drain).
type BackpressureFunc func(ctx context.Context) bool

// IngestionLogProcessor polls ingestion_logs for QUEUED rows and generates change sets.
// Applying change sets is handled by a separate ApplyProcessor.
//
// Lifecycle invariants (shared with AutoApplyProcessor):
//
//   - workCtx is detached from the parent ctx so an in-flight batch finishes
//     its HTTP round-trip + DB state updates even when the parent is canceled
//     (e.g., orchestrator restarting this processor for a tenant config update).
//   - pollCtx is a child of workCtx and is the graceful-shutdown signal:
//     canceling it tells workers to exit between batches but lets the current
//     batch run to completion.
//   - Stop() and parent-ctx cancellation both trigger graceful drain via
//     pollCtx cancel, wait up to defaultProcessorGracefulShutdownTimeout for
//     workers to exit naturally, then force-cancel workCtx to abort anything
//     still in flight.
type IngestionLogProcessor struct {
	config       Config
	logger       *slog.Logger
	ops          IngestionProcessorOps
	repo         Repository
	metrics      Metrics
	backpressure BackpressureFunc

	autoApplyPolicy AutoApplyPolicy

	// mx protects the lifecycle fields below: workCancel, pollCancel, done.
	// Set by Start, read by Stop/shutdown/watchParent.
	mx         sync.Mutex
	workCancel context.CancelFunc
	pollCancel context.CancelFunc
	done       chan struct{}

	// coldBranchLogged keeps the cold-cache warning to one line per cold
	// period. The gate is re-evaluated every poll interval by every worker,
	// and a misconfigured client keeps it cold indefinitely.
	coldBranchLogged atomic.Bool
	// unusableBranchLogged does the same for a default branch that is
	// missing or not ready.
	unusableBranchLogged atomic.Bool

	batchSize int32
}

// NewIngestionLogProcessor creates a new ingestion log processor.
func NewIngestionLogProcessor(logger *slog.Logger, cfg Config, repo Repository, ops IngestionProcessorOps, metrics Metrics, backpressure BackpressureFunc, opts ...IngestionLogProcessorOption) *IngestionLogProcessor {
	batchSize := cfg.IngestionLogProcessorBatchSize
	if batchSize <= 0 {
		batchSize = defaultIngestionLogBatchSize
	}
	p := &IngestionLogProcessor{
		config:       cfg,
		logger:       logger,
		ops:          ops,
		repo:         repo,
		metrics:      metrics,
		backpressure: backpressure,
		batchSize:    batchSize,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Name returns the name of the component.
func (p *IngestionLogProcessor) Name() string {
	return "reconciler-ingestion-log-processor"
}

// Start starts polling for QUEUED ingestion logs and processing them.
func (p *IngestionLogProcessor) Start(ctx context.Context) error {
	p.logger.Info("starting component", "name", p.Name())

	workCtx, workCancel := context.WithCancel(context.WithoutCancel(ctx))
	pollCtx, pollCancel := context.WithCancel(workCtx)
	done := make(chan struct{})

	p.mx.Lock()
	p.workCancel = workCancel
	p.pollCancel = pollCancel
	p.done = done
	p.mx.Unlock()

	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		p.watchParent(ctx, done)
	}()

	err := p.pollLoop(pollCtx, workCtx)
	workCancel()
	close(done)
	watchWG.Wait()
	return err
}

// Stop stops the ingestion log processor. Waits up to
// defaultProcessorGracefulShutdownTimeout for in-flight batches to drain, then
// force-cancels the work context.
func (p *IngestionLogProcessor) Stop() error {
	p.logger.Info("stopping component", "name", p.Name())
	p.shutdown()
	return nil
}

// shutdown is the shared graceful-drain path used by both the explicit Stop()
// call and the parent-ctx cancellation path in watchParent.
func (p *IngestionLogProcessor) shutdown() {
	p.mx.Lock()
	pollCancel := p.pollCancel
	workCancel := p.workCancel
	done := p.done
	p.mx.Unlock()

	if pollCancel == nil || done == nil {
		return
	}
	pollCancel()

	select {
	case <-done:
	case <-time.After(defaultProcessorGracefulShutdownTimeout):
		p.logger.Warn("ingestion log processor did not drain within timeout, forcing cancel",
			"name", p.Name(), "timeout", defaultProcessorGracefulShutdownTimeout)
		if workCancel != nil {
			workCancel()
		}
		<-done
	}
}

// watchParent mirrors parent-ctx cancellation onto the shutdown path so that
// orchestrator-driven restarts get the same graceful drain as a direct Stop().
func (p *IngestionLogProcessor) watchParent(parentCtx context.Context, done <-chan struct{}) {
	select {
	case <-parentCtx.Done():
		p.shutdown()
	case <-done:
	}
}

func (p *IngestionLogProcessor) pollLoop(pollCtx, workCtx context.Context) error {
	concurrency := max(p.config.IngestionLogProcessorConcurrency, 1)

	if concurrency == 1 {
		p.pollWorker(pollCtx, workCtx)
		return nil
	}

	var wg sync.WaitGroup
	wg.Add(concurrency)
	for range concurrency {
		go func() {
			defer wg.Done()
			p.pollWorker(pollCtx, workCtx)
		}()
	}
	wg.Wait()
	return nil
}

func (p *IngestionLogProcessor) pollWorker(pollCtx, workCtx context.Context) {
	for {
		// Exit between batches if graceful shutdown has been signaled.
		select {
		case <-pollCtx.Done():
			return
		default:
		}

		if p.backpressure != nil && p.backpressure(pollCtx) {
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogIdleInterval):
				continue
			}
		}

		// A cold default-branch cache is indistinguishable from "no default
		// branch" at the point of use, so claiming work now would plan and
		// apply it against main and bypass the branch's approval boundary.
		// Hold off instead; the refresher is retrying with backoff.
		if !p.ops.HasBranchLoaded() {
			if !p.coldBranchLogged.Swap(true) {
				p.logger.Warn("default branch not yet known; deferring change set generation until it is known")
			}
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogIdleInterval):
				continue
			}
		}
		if p.coldBranchLogged.CompareAndSwap(true, false) {
			p.logger.Info("default branch known; resuming change set generation")
		}

		// Every plan on a default branch that is missing or not ready fails,
		// and planning on main instead would bypass the branch. Hold off until
		// the refresher sees the branch usable or the default branch changes.
		if branch, err := p.ops.DefaultBranch(pollCtx); err == nil && branch != nil && !branch.Usable() {
			if !p.unusableBranchLogged.Swap(true) {
				p.logger.Warn("default branch is not usable; deferring change set generation until it is",
					"branch_name", branch.Name,
					"status", branch.Status,
				)
			}
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogIdleInterval):
				continue
			}
		}
		if p.unusableBranchLogged.CompareAndSwap(true, false) {
			p.logger.Info("default branch usable; resuming change set generation")
		}

		// Claim + process run on workCtx so they survive pollCtx cancel.
		// Only force-cancellation of workCtx (after the drain timeout)
		// aborts them.
		batch, err := p.repo.ClaimQueuedIngestionLogs(workCtx, p.batchSize)
		if err != nil {
			p.logger.Error("failed to claim queued ingestion logs", "error", err)
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogIdleInterval):
				continue
			}
		}

		if len(batch) == 0 {
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogIdleInterval):
				continue
			}
		}

		p.processBatch(workCtx, batch)

		if len(batch) < int(p.batchSize) {
			select {
			case <-pollCtx.Done():
				return
			case <-time.After(defaultIngestionLogPollInterval):
			}
		}
	}
}

func (p *IngestionLogProcessor) processBatch(ctx context.Context, batch []ops.QueuedIngestionLog) {
	branchID := ""
	if branch, err := p.ops.DefaultBranch(ctx); err == nil && branch != nil {
		branchID = branch.ID
	}

	results := p.ops.BulkPlan(ctx, batch, branchID)
	refreshIfBranchRejected(ctx, p.ops, p.logger, results, func(r ops.BulkGenerateChangeSetResult) error { return r.Err })

	var matched []ops.QueuedIngestionLog
	for i, result := range results {
		item := batch[i]
		metricsCtx := p.metricsContext(ctx, item)

		if result.Err != nil {
			p.logger.Error("error generating changeset", "error", result.Err, "ingestionLogID", item.ID)
			p.metrics.RecordChangeSetCreate(metricsCtx, false, 0)
			continue
		}
		if result.ChangeSet != nil {
			p.metrics.RecordChangeSetCreate(metricsCtx, true, int64(len(result.ChangeSet.Changes)))
		}

		// Zero-change results are already settled by BulkPlan (NO_CHANGES, or
		// the restored prior state for a drift re-check); re-driving them
		// through BulkPlanApply would overwrite that state.
		if p.autoApplyPolicy != nil && result.ChangeSet != nil &&
			len(result.ChangeSet.Changes) > 0 &&
			p.autoApplyPolicy(item.IngestionLog, result.ChangeSet) {
			// Re-drive the log the change set was persisted on: for a drift
			// re-check that is the freshly spawned deviation, not the restored
			// prior (RequeuedFromState deliberately left zero so BulkPlanApply
			// treats it as a regular log).
			matched = append(matched, ops.QueuedIngestionLog{ID: result.IngestionLogID, IngestionLog: item.IngestionLog})
		}
	}

	if len(matched) == 0 {
		return
	}

	// Interim limitation: the policy above was evaluated against the BulkPlan
	// change sets, but BulkPlanApply re-plans server-side and applies the
	// fresh sets in one call — a divergent re-plan can apply changes the
	// policy never approved. Accepted until an apply-only endpoint (no
	// re-plan) exists in the netbox plugin.
	applyResults := p.ops.BulkPlanApply(ctx, matched, branchID)
	refreshIfBranchRejected(ctx, p.ops, p.logger, applyResults, func(r ops.BulkPlanApplyResult) error { return r.PlanErr })
	for i, applyResult := range applyResults {
		item := matched[i]
		metricsCtx := p.metricsContext(ctx, item)
		switch {
		case applyResult.PlanErr != nil:
			p.logger.Error("auto-apply policy matched but re-plan failed",
				"error", applyResult.PlanErr, "ingestionLogID", item.ID)
			p.metrics.RecordChangeSetApply(metricsCtx, false, 0)
		case applyResult.ApplyErr != nil:
			p.logger.Error("auto-apply policy matched but apply failed",
				"error", applyResult.ApplyErr, "ingestionLogID", item.ID)
			p.metrics.RecordChangeSetApply(metricsCtx, false, 0)
		case applyResult.ChangeSet != nil && len(applyResult.ChangeSet.Changes) > 0:
			p.metrics.RecordChangeSetApply(metricsCtx, true, int64(len(applyResult.ChangeSet.Changes)))
		}
	}
}

// refreshIfBranchRejected requests an early default branch refresh when NetBox
// rejected the branch for any result: the cache still holds it as usable, and
// the processors only hold off once a refresh sees it is not.
func refreshIfBranchRejected[T any](ctx context.Context, o IngestionProcessorOps, logger *slog.Logger, results []T, planErr func(T) error) {
	if !slices.ContainsFunc(results, func(r T) bool { return isBranchUnavailable(planErr(r)) }) {
		return
	}
	// A plugin that does not report the branch status cannot show the branch
	// as unusable, so a refresh would not close the gate: it would only spend
	// a request per rejected batch.
	if branch, err := o.DefaultBranch(ctx); err != nil || branch == nil || branch.Status == "" {
		return
	}
	if _, err := o.RefreshDefaultBranch(ctx); err != nil {
		logger.Warn("failed to request a default branch refresh", "error", err)
	}
}

// metricsContext returns ctx annotated with the per-record metric attributes.
func (p *IngestionLogProcessor) metricsContext(ctx context.Context, item ops.QueuedIngestionLog) context.Context {
	return telemetry.ContextWithMetricAttributes(ctx,
		attribute.String(telemetry.AttributeSDKName, item.IngestionLog.GetSdkName()),
		attribute.String(telemetry.AttributeProducerAppName, item.IngestionLog.GetProducerAppName()),
	)
}
