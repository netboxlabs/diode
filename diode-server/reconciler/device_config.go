package reconciler

import (
	"context"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
)

// DeviceConfigSink takes the device configs that entities carry, for example to
// send them to a config store in NetBox. Each entity is a device with its
// config. Enqueue is called on the ingest path, so it must not block.
type DeviceConfigSink interface {
	Enqueue(ctx context.Context, device *diodepb.Entity)
}

// takeDeviceConfig removes every device config from the entity and returns a
// copy of the entity's device, config included, to deliver to the config
// store. It returns nil when the entity is not a device or its config has no
// blob.
//
// NetBox has no field for a device config, so the config is not reconciled.
// It is removed before the entity hash, the ingestion log and the graph, so
// Diode never stores it and a config change alone does not create a new
// ingestion log. Nested devices (a virtual chassis master, the device of an
// interface) lose their config too; only the root device's config is
// delivered.
func takeDeviceConfig(entity *diodepb.Entity) *diodepb.Entity {
	device := entity.GetDevice()
	config := device.GetConfig()
	clearDeviceConfigs(entity.ProtoReflect())
	if device == nil || !hasConfigBlob(config) {
		return nil
	}
	delivered := proto.CloneOf(device)
	delivered.Config = config
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: delivered}}
}

func hasConfigBlob(config *diodepb.DeviceConfig) bool {
	return len(config.GetRunning()) > 0 || len(config.GetStartup()) > 0 || len(config.GetCandidate()) > 0
}

// clearDeviceConfigs clears the config of every device in the message tree.
func clearDeviceConfigs(m protoreflect.Message) {
	if device, ok := m.Interface().(*diodepb.Device); ok {
		device.Config = nil
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					clearDeviceConfigs(mv.Message())
					return true
				})
			}
		case fd.IsList():
			if fd.Message() != nil {
				list := v.List()
				for i := range list.Len() {
					clearDeviceConfigs(list.Get(i).Message())
				}
			}
		case fd.Message() != nil:
			clearDeviceConfigs(v.Message())
		}
		return true
	})
}
