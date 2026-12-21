package reconciler

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	mnp "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	mr "github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

func deviceEntity(name string, config *diodepb.DeviceConfig) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name:   new(name),
		Site:   &diodepb.Site{Name: "Site A"},
		Config: config,
	}}}
}

func TestTakeDeviceConfig(t *testing.T) {
	t.Run("root config is delivered and removed", func(t *testing.T) {
		config := &diodepb.DeviceConfig{Running: []byte("hostname leaf1\n"), Startup: []byte("hostname leaf1\n")}
		entity := deviceEntity("leaf1", config)

		delivery := takeDeviceConfig(entity)

		require.Nil(t, entity.GetDevice().GetConfig())
		require.NotNil(t, delivery)
		require.Equal(t, "leaf1", delivery.GetDevice().GetName())
		require.Equal(t, "Site A", delivery.GetDevice().GetSite().GetName())
		require.Equal(t, []byte("hostname leaf1\n"), delivery.GetDevice().GetConfig().GetRunning())
		require.Equal(t, []byte("hostname leaf1\n"), delivery.GetDevice().GetConfig().GetStartup())
	})

	t.Run("nested device configs are removed from the entity and the delivery", func(t *testing.T) {
		master := &diodepb.Device{Name: new("stack-1"), Config: &diodepb.DeviceConfig{Running: []byte("master")}}
		entity := deviceEntity("stack-2", &diodepb.DeviceConfig{Running: []byte("member")})
		entity.GetDevice().VirtualChassis = &diodepb.VirtualChassis{Name: "stack", Master: master}
		entity.GetDevice().PrimaryIp4 = &diodepb.IPAddress{
			Address: "192.0.2.1/24",
			AssignedObject: &diodepb.IPAddress_AssignedObjectInterface{AssignedObjectInterface: &diodepb.Interface{
				Name:   "mgmt0",
				Device: &diodepb.Device{Name: new("stack-2"), Config: &diodepb.DeviceConfig{Running: []byte("nested")}},
			}},
		}

		delivery := takeDeviceConfig(entity)

		require.Equal(t, []byte("member"), delivery.GetDevice().GetConfig().GetRunning())
		for _, e := range []*diodepb.Entity{entity, delivery} {
			require.Nil(t, e.GetDevice().GetVirtualChassis().GetMaster().GetConfig())
			require.Nil(t, e.GetDevice().GetPrimaryIp4().GetAssignedObjectInterface().GetDevice().GetConfig())
		}
		require.Nil(t, entity.GetDevice().GetConfig())
	})

	t.Run("a config without a blob is removed and not delivered", func(t *testing.T) {
		entity := deviceEntity("leaf1", &diodepb.DeviceConfig{})
		require.Nil(t, takeDeviceConfig(entity))
		require.Nil(t, entity.GetDevice().GetConfig())
	})

	t.Run("a device without config is unchanged", func(t *testing.T) {
		entity := deviceEntity("leaf1", nil)
		require.Nil(t, takeDeviceConfig(entity))
		require.Equal(t, "leaf1", entity.GetDevice().GetName())
	})

	t.Run("other entities lose nested device configs", func(t *testing.T) {
		entity := &diodepb.Entity{Entity: &diodepb.Entity_Interface{Interface: &diodepb.Interface{
			Name:   "eth0",
			Device: &diodepb.Device{Name: new("leaf1"), Config: &diodepb.DeviceConfig{Running: []byte("x")}},
		}}}
		require.Nil(t, takeDeviceConfig(entity))
		require.Nil(t, entity.GetInterface().GetDevice().GetConfig())
	})
}

// A config change alone must not change the entity hash, or each new config
// would create a new ingestion log for the device.
func TestTakeDeviceConfigKeepsEntityHash(t *testing.T) {
	fp := entityhash.NewEntityFingerprinter()
	hash := func(e *diodepb.Entity) string {
		h, err := fp.GenerateEntityHash(e)
		require.NoError(t, err)
		return h
	}

	a := deviceEntity("leaf1", &diodepb.DeviceConfig{Running: []byte("v1")})
	b := deviceEntity("leaf1", &diodepb.DeviceConfig{Running: []byte("v2")})
	require.NotEqual(t, hash(a), hash(b), "the hash covers the config, so it must be removed first")

	takeDeviceConfig(a)
	takeDeviceConfig(b)
	require.Equal(t, hash(a), hash(b))
	require.Equal(t, hash(deviceEntity("leaf1", nil)), hash(a))
}

type fakeDeviceConfigSink struct {
	entities []*diodepb.Entity
}

func (f *fakeDeviceConfigSink) Enqueue(_ context.Context, device *diodepb.Entity) {
	f.entities = append(f.entities, device)
}

// At intake, the stored ingestion log never carries the config, and the sink
// gets it when there is one.
func TestCreateIngestionLogsTakesDeviceConfig(t *testing.T) {
	for _, withSink := range []bool{true, false} {
		t.Run(map[bool]string{true: "with sink", false: "without sink"}[withSink], func(t *testing.T) {
			ctx := context.Background()
			mockNbClient := new(mnp.NetBoxAPI)
			mockRepository := new(mr.Repository)
			mockMetrics := mr.NewMetrics(t)
			logger := slog.New(slog.DiscardHandler)

			p := &IngestionProcessor{
				logger:  logger,
				ops:     NewOps(mockRepository, mockNbClient, logger, nil),
				metrics: mockMetrics,
			}
			sink := &fakeDeviceConfigSink{}
			if withSink {
				p.deviceConfigs = sink
			}

			var stored []*reconcilerpb.IngestionLog
			var hashes []string
			mockNbClient.On("GetDefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
			mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
				RunAndReturn(func(_ context.Context, _ []string, fn func(ops.DedupRepository) error) error {
					return fn(mockRepository)
				})
			mockRepository.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(map[string]*ops.PriorIngestionLog{}, nil)
			mockRepository.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
				func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, h []string) map[string]int32 {
					stored = append(stored, logs...)
					hashes = append(hashes, h...)
					result := make(map[string]int32, len(logs))
					for _, log := range logs {
						result[log.Id] = 1
					}
					return result
				}, nil)
			mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return()

			for _, running := range []string{"v1", "v2"} {
				errs := p.CreateIngestionLogs(ctx, &diodepb.IngestRequest{
					Id:       "req-" + running,
					Entities: []*diodepb.Entity{deviceEntity("leaf1", &diodepb.DeviceConfig{Running: []byte(running)})},
				}, 1)
				require.Empty(t, errs)
			}

			require.Len(t, stored, 2)
			for _, log := range stored {
				require.Nil(t, log.GetEntity().GetDevice().GetConfig())
				require.Equal(t, "leaf1", log.GetEntity().GetDevice().GetName())
			}
			require.Equal(t, hashes[0], hashes[1], "a config change alone keeps the entity hash")

			if withSink {
				// In arrival order, so the store sees v1 then v2.
				require.Len(t, sink.entities, 2)
				for i, want := range []string{"v1", "v2"} {
					require.Equal(t, "leaf1", sink.entities[i].GetDevice().GetName())
					require.Equal(t, []byte(want), sink.entities[i].GetDevice().GetConfig().GetRunning())
				}
			} else {
				require.Empty(t, sink.entities)
			}
		})
	}
}

// A device_config entity names no device, so it is refused, not stored.
func TestCreateIngestionLogsRefusesDeviceConfigEntity(t *testing.T) {
	mockNbClient := new(mnp.NetBoxAPI)
	mockRepository := new(mr.Repository)
	logger := slog.New(slog.DiscardHandler)
	p := &IngestionProcessor{logger: logger, ops: NewOps(mockRepository, mockNbClient, logger, nil)}
	mockNbClient.On("GetDefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)

	errs := p.CreateIngestionLogs(context.Background(), &diodepb.IngestRequest{
		Entities: []*diodepb.Entity{{Entity: &diodepb.Entity_DeviceConfig{DeviceConfig: &diodepb.DeviceConfig{Running: []byte("x")}}}},
	}, 1)

	require.Len(t, errs, 1)
	require.ErrorContains(t, errs[0], "names no device")
	mockRepository.AssertNotCalled(t, "BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
