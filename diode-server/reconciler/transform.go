package reconciler

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"

	"github.com/redpanda-data/benthos/v4/public/bloblang"
	"github.com/redpanda-data/benthos/v4/public/service"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
)

// transformer rewrites ingested entities with a Bloblang script. The script
// sees one entity at a time as protobuf JSON (proto field names) and mutates
// it in place.
type transformer struct {
	exec   *bloblang.Executor
	logger *slog.Logger
}

// newTransformer compiles the Bloblang script at path. An empty path returns
// a nil transformer, which leaves entities unchanged.
func newTransformer(path string, logger *slog.Logger) (*transformer, error) {
	if path == "" {
		return nil, nil
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading transform script: %w", err)
	}
	exec, err := bloblang.Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("compiling transform script %s: %w", path, err)
	}
	return &transformer{exec: exec, logger: logger}, nil
}

// apply replaces the entities of req with their transformed form. The script
// can read the request's producer app name as @producer_app_name.
func (t *transformer) apply(req *diodepb.IngestRequest) {
	if t == nil {
		return
	}
	out := make([]*diodepb.Entity, 0, len(req.GetEntities()))
	for i, e := range req.GetEntities() {
		transformed, err := t.entity(e, req.GetProducerAppName())
		if err != nil {
			// The entity itself is not logged: it can carry a device config
			// with credentials.
			t.logger.Error("transform failed, keeping the entity unchanged",
				"request_id", req.GetId(), "index", i, "error", err)
			out = append(out, e)
			continue
		}
		out = append(out, transformed...)
	}
	req.Entities = out
}

// entity runs the script on one entity. The script's root may be one entity,
// an array of entities, or deleted (no entity).
func (t *transformer) entity(e *diodepb.Entity, producerAppName string) ([]*diodepb.Entity, error) {
	in, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("encoding entity: %w", err)
	}
	msg := service.NewMessage(in)
	msg.MetaSetMut("producer_app_name", producerAppName)
	res, err := msg.BloblangMutate(t.exec)
	if err != nil {
		return nil, fmt.Errorf("running script: %w", err)
	}
	if res == nil {
		return nil, nil
	}
	root, err := res.AsStructured()
	if err != nil {
		return nil, fmt.Errorf("reading script result: %w", err)
	}
	items, ok := root.([]any)
	if !ok {
		items = []any{root}
	}
	out := make([]*diodepb.Entity, 0, len(items))
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("encoding script result: %w", err)
		}
		var decoded diodepb.Entity
		if err := protojson.Unmarshal(b, &decoded); err != nil {
			return nil, fmt.Errorf("decoding script result: %w", err)
		}
		out = append(out, &decoded)
	}
	return out, nil
}
