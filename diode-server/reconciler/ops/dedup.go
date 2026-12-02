package ops

import (
	"context"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
)

// DuplicatePolicy tells BulkMarkDuplicates which priors to requeue for
// re-plan. The zero value requeues every APPLIED, FAILED and NO_CHANGES
// prior, so a re-ingested entity is re-checked against NetBox.
type DuplicatePolicy struct {
	// SkipApplied assumes Diode is the only writer to NetBox: an APPLIED or
	// NO_CHANGES prior whose latest change set is on BranchID (a prior with
	// no change set counts as main) is not requeued, so the re-ingested
	// entity is skipped without a NetBox call. FAILED priors are requeued
	// either way.
	SkipApplied bool
	// BranchID is the current default branch schema id, "" for main.
	BranchID string
}

// DedupRepository is the repository surface available inside a dedup
// transaction (see reconciler.Repository.WithDedupLocks): finding prior
// ingestion logs by entity hash, inserting new ones, and incrementing
// duplicate bookkeeping. All calls run on the same transaction, which holds
// per-entity-hash advisory locks so concurrent same-entity batches serialize
// instead of racing the find-prior -> insert window.
type DedupRepository interface {
	FindPriorIngestionLogByEntityHash(ctx context.Context, entityHash string) (*int32, *reconcilerpb.IngestionLog, error)
	FindPriorIngestionLogsByEntityHashes(ctx context.Context, entityHashes []string) (map[string]*PriorIngestionLog, error)
	CreateIngestionLog(ctx context.Context, ingestionLog *reconcilerpb.IngestionLog, sourceMetadata []byte, entityHash string) (*int32, error)
	BulkCreateIngestionLogs(ctx context.Context, logs []*reconcilerpb.IngestionLog, sourceMetadata [][]byte, entityHashes []string) (map[string]int32, error)
	// BulkMarkDuplicates increments duplicate bookkeeping by the per-ID amount
	// and requeues drift-eligible rows (APPLIED/FAILED/NO_CHANGES -> QUEUED,
	// narrowed by policy). Returns requeued flag by ingestion log ID.
	BulkMarkDuplicates(ctx context.Context, increments map[int32]int32, policy DuplicatePolicy) (map[int32]bool, error)
}
