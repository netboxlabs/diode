package graph

import (
	"context"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
)

// Request groups the entities of one ingestion request. Entities of a request
// often share nested entities (for example the device role of every interface
// of a device). A Request processes such a shared entity, and its subtree,
// once: later entities reuse the node that an earlier entity committed, and
// only link it to their own node.
//
// A Request is not safe for concurrent use, and must not be used concurrently
// with other calls on its Service.
type Request struct {
	svc      *Service
	metadata map[string]any
	nodes    map[string]*Node // committed nodes, keyed by "nodeType:contentHash"
}

// NewRequest starts a Request with the request-level metadata (for example
// run_id) of an ingestion request.
func (s *Service) NewRequest(metadata map[string]any) *Request {
	return &Request{
		svc:      s,
		metadata: metadata,
		nodes:    make(map[string]*Node),
	}
}

// UpsertEntity upserts one entity of the request in its own transaction, like
// Service.UpsertEntity, and reuses the nodes that earlier entities of the
// request committed.
func (r *Request) UpsertEntity(ctx context.Context, entity *diodepb.Entity) (*Node, error) {
	return r.svc.upsertEntity(ctx, r, entity)
}
