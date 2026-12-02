package reconciler_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/andybalholm/brotli"
	"github.com/kelseyhightower/envconfig"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	pluginmocks "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	reconops "github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

func int32Ptr(i int32) *int32 { return &i }

func testCompressBrotli(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, 1)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// createConsumerGroup creates the ingestion consumer group at the start of
// the stream before the processor starts. The processor creates it at "$"
// (new entries only), so an entry added before its goroutine gets there
// would never be delivered.
func createConsumerGroup(ctx context.Context, t *testing.T, client *redis.Client) {
	t.Helper()
	require.NoError(t, client.XGroupCreateMkStream(ctx,
		reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup, "0").Err())
}

func TestNewIngestionProcessor(t *testing.T) {
	ctx := context.Background()
	s := miniredis.RunT(t)
	defer s.Close()

	setupEnv(s.Addr())
	defer teardownEnv()
	var cfg reconciler.Config
	envconfig.MustProcess("", &cfg)

	mockRepository := mocks.NewRepository(t)

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: false}))

	mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
	mockMetrics := mocks.NewMetrics(t)

	redisClient := redis.NewClient(&redis.Options{
		Addr: s.Addr(),
		DB:   0,
	})
	defer func() {
		_ = redisClient.Close()
	}()
	redisStreamClient := redis.NewClient(&redis.Options{
		Addr: s.Addr(),
		DB:   1,
	})
	defer func() {
		_ = redisStreamClient.Close()
	}()

	ops := reconciler.NewOps(mockRepository, mockNetBoxClient, logger, nil)
	processor, err := reconciler.NewIngestionProcessor(ctx, logger, cfg, redisClient, redisStreamClient, reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup, ops, mockMetrics)
	require.NoError(t, err)
	require.NotNil(t, processor)

	err = processor.Stop()
	require.NoError(t, err)
}

func TestIngestionProcessorStart(t *testing.T) {
	s := miniredis.RunT(t)
	s.DB(1)
	defer s.Close()

	setupEnv(s.Addr())
	defer teardownEnv()
	var cfg reconciler.Config
	envconfig.MustProcess("", &cfg)

	mockRepository := mocks.NewRepository(t)

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx := context.Background()

	mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
	mockMetrics := mocks.NewMetrics(t)

	redisClient := redis.NewClient(&redis.Options{
		Addr: s.Addr(),
		DB:   0,
	})
	defer func() {
		_ = redisClient.Close()
	}()
	redisStreamClient := redis.NewClient(&redis.Options{
		Addr: s.Addr(),
		DB:   1,
	})
	defer func() {
		_ = redisStreamClient.Close()
	}()

	ops := reconciler.NewOps(mockRepository, mockNetBoxClient, logger, nil)
	processor, err := reconciler.NewIngestionProcessor(ctx, logger, cfg, redisClient, redisStreamClient, reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup, ops, mockMetrics)
	require.NoError(t, err)
	require.NotNil(t, processor)

	ingestReq := &diodepb.IngestRequest{
		Id:                 "test-request-id",
		ProducerAppName:    "test-app",
		ProducerAppVersion: "1.0",
		SdkName:            "test-sdk",
		SdkVersion:         "1.0",
		Entities: []*diodepb.Entity{
			{
				Entity: &diodepb.Entity_Manufacturer{
					Manufacturer: &diodepb.Manufacturer{
						Name: "test-manufacturer",
					},
				},
			},
			{
				Entity: &diodepb.Entity_Platform{
					Platform: &diodepb.Platform{
						Name: "test-platform",
						Manufacturer: &diodepb.Manufacturer{
							Name: "test-manufacturer",
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_DeviceType{
					DeviceType: &diodepb.DeviceType{
						Model: "test-model",
						Manufacturer: &diodepb.Manufacturer{
							Name: "test-manufacturer",
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_DeviceRole{
					DeviceRole: &diodepb.DeviceRole{
						Name: "test-device-role",
					},
				},
			},
			{
				Entity: &diodepb.Entity_Site{
					Site: &diodepb.Site{
						Name: "test-site-name",
					},
				},
			},
			{
				Entity: &diodepb.Entity_Device{
					Device: &diodepb.Device{
						Name: strPtr("test-device-name"),
						Site: &diodepb.Site{
							Name: "test-site-name",
						},
						DeviceType: &diodepb.DeviceType{
							Model: "test-model",
							Manufacturer: &diodepb.Manufacturer{
								Name: "test-manufacturer",
							},
						},
						Platform: &diodepb.Platform{
							Name: "test-platform",
							Manufacturer: &diodepb.Manufacturer{
								Name: "test-manufacturer",
							},
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_Interface{
					Interface: &diodepb.Interface{
						Name: "test-interface",
						Device: &diodepb.Device{
							Name: strPtr("test-device-name"),
							Site: &diodepb.Site{
								Name: "test-site-name",
							},
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_IpAddress{
					IpAddress: &diodepb.IPAddress{
						Address: "192.168.0.1/32",
						AssignedObject: &diodepb.IPAddress_AssignedObjectInterface{
							AssignedObjectInterface: &diodepb.Interface{
								Name: "test-interface",
								Device: &diodepb.Device{
									Name: strPtr("test-device-name"),
									Site: &diodepb.Site{
										Name: "test-site-name",
									},
								},
							},
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_Prefix{
					Prefix: &diodepb.Prefix{
						Prefix: "192.168.0.0/32",
						Scope: &diodepb.Prefix_ScopeSite{
							ScopeSite: &diodepb.Site{
								Name: "test-site-name",
							},
						},
					},
				},
			},
			{
				Entity: &diodepb.Entity_ClusterGroup{
					ClusterGroup: &diodepb.ClusterGroup{
						Name: "test-cluster-group",
					},
				},
			},
			{
				Entity: &diodepb.Entity_ClusterType{
					ClusterType: &diodepb.ClusterType{
						Name: "test-cluster-type",
					},
				},
			},
			{
				Entity: &diodepb.Entity_Cluster{
					Cluster: &diodepb.Cluster{
						Name: "test-cluster",
					},
				},
			},
			{
				Entity: &diodepb.Entity_VirtualMachine{
					VirtualMachine: &diodepb.VirtualMachine{
						Name: "test-vm",
					},
				},
			},
			{
				Entity: &diodepb.Entity_VmInterface{
					VmInterface: &diodepb.VMInterface{
						Name: "test-vm-interface",
					},
				},
			},
			{
				Entity: &diodepb.Entity_VirtualDisk{
					VirtualDisk: &diodepb.VirtualDisk{
						Name: "test-virtual-disk",
					},
				},
			},
		},
	}
	reqBytes, err := proto.Marshal(ingestReq)
	assert.NoError(t, err)
	compressedReq := testCompressBrotli(t, reqBytes)

	// Start processor in a separate goroutine
	createConsumerGroup(ctx, t, redisStreamClient)
	go func() {
		err := processor.Start(ctx)
		assert.NoError(t, err)
	}()

	mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []string, fn func(reconops.DedupRepository) error) error {
			return fn(mockRepository)
		})
	mockRepository.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(map[string]*reconops.PriorIngestionLog{}, nil)
	mockRepository.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) map[string]int32 {
			result := make(map[string]int32, len(logs))
			for i, log := range logs {
				result[log.Id] = int32(i + 1)
			}
			return result
		}, nil)
	// GetDefaultBranch is only called by Ops's background refresher (started
	// via ops.Start). This test does not start the refresher, so the consume
	// loop reads from a cold cache and never hits the mock.

	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return()

	// Add a compressed message to the Redis stream
	streamID := reconciler.DefaultRedisStreamID
	err = redisStreamClient.XAdd(context.Background(), &redis.XAddArgs{
		Stream: streamID,
		Values: map[string]interface{}{
			"request":      string(compressedReq),
			"encoding":     "br",
			"ingestion_ts": "1720425600",
		},
	}).Err()
	assert.NoError(t, err)

	// Wait for the stream to be empty (message processed)
	timeout := time.After(2 * time.Second)
	for {
		streamLen, err := redisStreamClient.XLen(context.Background(), streamID).Result()
		assert.NoError(t, err)
		if streamLen == 0 {
			break
		}
		select {
		case <-timeout:
			t.Fatal("timeout waiting for stream to be empty")
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Stop the processor
	err = processor.Stop()
	assert.NoError(t, err)
	mockRepository.AssertExpectations(t)
	mockNetBoxClient.AssertExpectations(t)
}

func TestIngestionProcessor_DuplicateHandling(t *testing.T) {
	tests := []struct {
		name             string
		existingLogState reconcilerpb.State
		expectRequeued   bool
		expectSkipped    bool
	}{
		{
			name:             "duplicate of IGNORED",
			existingLogState: reconcilerpb.State_IGNORED,
		},
		{
			name:             "duplicate of QUEUED",
			existingLogState: reconcilerpb.State_QUEUED,
		},
		{
			name:             "duplicate of OPEN",
			existingLogState: reconcilerpb.State_OPEN,
		},
		{
			name:             "duplicate of FAILED",
			existingLogState: reconcilerpb.State_FAILED,
			expectRequeued:   true,
		},
		{
			name:             "duplicate of APPLIED",
			existingLogState: reconcilerpb.State_APPLIED,
			expectRequeued:   true,
		},
		{
			name:             "duplicate of NO_CHANGES",
			existingLogState: reconcilerpb.State_NO_CHANGES,
			expectRequeued:   true,
		},
		{
			name:             "duplicate of APPLIED, skipped as previously applied",
			existingLogState: reconcilerpb.State_APPLIED,
			expectSkipped:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s := miniredis.RunT(t)
			s.DB(1)
			defer s.Close()

			setupEnv(s.Addr())
			defer teardownEnv()
			var cfg reconciler.Config
			envconfig.MustProcess("", &cfg)

			logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

			mockOps := mocks.NewIngestionProcessorOps(t)
			mockMetrics := mocks.NewMetrics(t)

			redisClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 0})
			defer func() {
				_ = redisClient.Close()
			}()
			redisStreamClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 1})
			defer func() {
				_ = redisStreamClient.Close()
			}()

			testEntity := &diodepb.Entity{
				Entity: &diodepb.Entity_Site{
					Site: &diodepb.Site{
						Name: "test-site-name",
					},
				},
			}

			existingLogID := int32(100)

			existingLog := &reconcilerpb.IngestionLog{
				Id:         "existing-log-id",
				ObjectType: "dcim.site",
				State:      tt.existingLogState,
				Entity:     testEntity,
			}

			if tt.expectRequeued {
				existingLog.State = reconcilerpb.State_QUEUED
			}

			duplicateResult := &reconops.CreateIngestionLogResult{
				ID:           existingLogID,
				IngestionLog: existingLog,
				WasDuplicate: true,
				Requeued:     tt.expectRequeued,
				Skipped:      tt.expectSkipped,
			}

			mockOps.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
			mockOps.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]*reconops.CreateIngestionLogResult{duplicateResult}, nil)

			mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return()
			mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return()
			if tt.expectRequeued {
				mockMetrics.On("RecordIngestionLogRequeue", mock.Anything).Return()
			}
			if tt.expectSkipped {
				mockMetrics.On("RecordIngestionLogSkip", mock.Anything).Return()
			}

			processor, err := reconciler.NewIngestionProcessor(
				ctx, logger, cfg, redisClient, redisStreamClient,
				reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup,
				mockOps, mockMetrics)
			require.NoError(t, err)

			createConsumerGroup(ctx, t, redisStreamClient)
			go func() {
				err := processor.Start(ctx)
				assert.NoError(t, err)
			}()

			ingestReq := &diodepb.IngestRequest{
				Id:       "test-request-id",
				Entities: []*diodepb.Entity{testEntity},
			}
			reqBytes, err := proto.Marshal(ingestReq)
			require.NoError(t, err)
			compressedReq := testCompressBrotli(t, reqBytes)

			streamID := reconciler.DefaultRedisStreamID
			err = redisStreamClient.XAdd(ctx, &redis.XAddArgs{
				Stream: streamID,
				Values: map[string]interface{}{
					"request":      string(compressedReq),
					"encoding":     "br",
					"ingestion_ts": "1720425600",
				},
			}).Err()
			require.NoError(t, err)

			timeout := time.After(2 * time.Second)
			for {
				streamLen, err := redisStreamClient.XLen(ctx, streamID).Result()
				require.NoError(t, err)
				if streamLen == 0 {
					break
				}
				select {
				case <-timeout:
					t.Fatal("timeout waiting for stream to be empty")
				default:
				}
				time.Sleep(100 * time.Millisecond)
			}

			err = processor.Stop()
			require.NoError(t, err)

			mockOps.AssertExpectations(t)
			mockMetrics.AssertExpectations(t)
		})
	}
}

// The bulk ingest path dedups on the hashes computed per entity here. Two
// entities that address different NetBox objects through
// metadata.source_match must get different dedup keys; a new run_id alone
// must not.
func TestIngestionProcessor_DedupKeysFollowSourceMatch(t *testing.T) {
	ctx := context.Background()
	s := miniredis.RunT(t)
	s.DB(1)
	defer s.Close()

	setupEnv(s.Addr())
	defer teardownEnv()
	var cfg reconciler.Config
	envconfig.MustProcess("", &cfg)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockMetrics := mocks.NewMetrics(t)

	redisClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 0})
	defer func() { _ = redisClient.Close() }()
	redisStreamClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 1})
	defer func() { _ = redisStreamClient.Close() }()

	device := func(netboxID int, runID string) *diodepb.Entity {
		md, err := structpb.NewStruct(map[string]any{
			"source_match": map[string]any{"netbox_id": netboxID},
			"run_id":       runID,
		})
		require.NoError(t, err)
		return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
			Name: strPtr("edge-01"), Metadata: md,
		}}}
	}

	hashes := make(chan []string, 1)
	mockOps.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	mockOps.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { hashes <- args.Get(3).([]string) }).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) []*reconops.CreateIngestionLogResult {
			results := make([]*reconops.CreateIngestionLogResult, len(logs))
			for i, l := range logs {
				results[i] = &reconops.CreateIngestionLogResult{ID: int32(i + 1), IngestionLog: l}
			}
			return results
		}, nil)
	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return().Maybe()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return().Maybe()

	processor, err := reconciler.NewIngestionProcessor(
		ctx, logger, cfg, redisClient, redisStreamClient,
		reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup,
		mockOps, mockMetrics)
	require.NoError(t, err)
	createConsumerGroup(ctx, t, redisStreamClient)
	go func() {
		assert.NoError(t, processor.Start(ctx))
	}()
	defer func() { require.NoError(t, processor.Stop()) }()

	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id:       "test-request-id",
		Entities: []*diodepb.Entity{device(914, "run-1"), device(1164, "run-1"), device(914, "run-2")},
	})
	require.NoError(t, err)
	require.NoError(t, redisStreamClient.XAdd(ctx, &redis.XAddArgs{
		Stream: reconciler.DefaultRedisStreamID,
		Values: map[string]any{
			"request":      string(testCompressBrotli(t, reqBytes)),
			"encoding":     "br",
			"ingestion_ts": "1720425600",
		},
	}).Err())

	select {
	case got := <-hashes:
		require.Len(t, got, 3)
		assert.NotEqual(t, got[0], got[1], "a new netbox_id must get its own dedup key")
		assert.Equal(t, got[0], got[2], "a new run_id alone must keep the dedup key")
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for BulkCreateIngestionLogs")
	}
}
