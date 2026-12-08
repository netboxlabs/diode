package reconciler

import (
	"time"

	"github.com/netboxlabs/diode/diode-server/telemetry"
	"github.com/netboxlabs/diode/diode-server/tls"
)

// Config is the configuration for the reconciler service
type Config struct {
	GRPCPort                      int    `envconfig:"GRPC_PORT" default:"8081"`
	PProfAddr                     string `envconfig:"PPROF_ADDR"`
	RedisHost                     string `envconfig:"REDIS_HOST" default:"127.0.0.1"`
	RedisPort                     string `envconfig:"REDIS_PORT" default:"6379"`
	RedisUsername                 string `envconfig:"REDIS_USERNAME" default:""`
	RedisPassword                 string `envconfig:"REDIS_PASSWORD" default:""`
	RedisDB                       int    `envconfig:"REDIS_DB" default:"0"`
	RedisStreamDB                 int    `envconfig:"REDIS_STREAM_DB" default:"1"`
	MigrationEnabled              bool   `envconfig:"MIGRATION_ENABLED" default:"true"`
	AutoApplyChangesets           bool   `envconfig:"AUTO_APPLY_CHANGESETS" default:"true"`
	DiodeToNetBoxRateLimiterRPS   int    `envconfig:"DIODE_TO_NETBOX_RATE_LIMITER_RPS" default:"20"`
	DiodeToNetBoxRateLimiterBurst int    `envconfig:"DIODE_TO_NETBOX_RATE_LIMITER_BURST" default:"1"`
	PostgresHost                  string `envconfig:"POSTGRES_HOST"`
	PostgresPort                  int    `envconfig:"POSTGRES_PORT"`
	PostgresDBName                string `envconfig:"POSTGRES_DB_NAME"`
	PostgresUser                  string `envconfig:"POSTGRES_USER"`
	PostgresPassword              string `envconfig:"POSTGRES_PASSWORD"`
	PostgresSSLMode               string `envconfig:"POSTGRES_SSL_MODE" default:"disable"`

	NetBoxDiodePluginAPIBaseURL    string `envconfig:"NETBOX_DIODE_PLUGIN_API_BASE_URL" required:"true"`
	NetBoxDiodePluginSkipTLSVerify bool   `envconfig:"NETBOX_DIODE_PLUGIN_SKIP_TLS_VERIFY" default:"false"`
	DiodeAuthTokenURL              string `envconfig:"DIODE_AUTH_TOKEN_URL" required:"true"`
	DiodeToNetBoxClientID          string `envconfig:"DIODE_TO_NETBOX_CLIENT_ID" required:"true"`
	DiodeToNetBoxClientSecret      string `envconfig:"DIODE_TO_NETBOX_CLIENT_SECRET" required:"true"`

	RedisTLS  tls.Config       `envconfig:"REDIS_TLS"`
	Telemetry telemetry.Config `envconfig:"TELEMETRY"`

	IngestionLogProcessorBatchSize             int32 `envconfig:"INGESTION_LOG_PROCESSOR_BATCH_SIZE" default:"100"`
	IngestionLogProcessorConcurrency           int   `envconfig:"INGESTION_LOG_PROCESSOR_CONCURRENCY" default:"1"`
	IngestionLogProcessorBackpressureThreshold int64 `envconfig:"INGESTION_LOG_PROCESSOR_BACKPRESSURE_THRESHOLD" default:"100"`

	AutoApplyProcessorBatchSize   int32 `envconfig:"AUTO_APPLY_PROCESSOR_BATCH_SIZE" default:"100"`
	AutoApplyProcessorConcurrency int   `envconfig:"AUTO_APPLY_PROCESSOR_CONCURRENCY" default:"1"`

	// Device config delivery: device configs are always removed from entities
	// at intake. When enabled, they are sent to the NetBox Diode plugin, which
	// hands them to the config store installed in NetBox.
	DeviceConfigDeliveryEnabled bool `envconfig:"DEVICE_CONFIG_DELIVERY_ENABLED" default:"false"`
	// DeviceConfigDeliveryQueueBytes bounds the memory of configs waiting to be sent.
	DeviceConfigDeliveryQueueBytes int64 `envconfig:"DEVICE_CONFIG_DELIVERY_QUEUE_BYTES" default:"67108864"`
	// DeviceConfigDeliveryBatchBytes bounds one request; keep it under NetBox's
	// DATA_UPLOAD_MAX_MEMORY_SIZE (2.5 MB by default) and any proxy body limit.
	// Larger configs are dropped. A request refused as too large is split, and
	// the bound is lowered until restart.
	DeviceConfigDeliveryBatchBytes int `envconfig:"DEVICE_CONFIG_DELIVERY_BATCH_BYTES" default:"2000000"`
	// DeviceConfigDeliveryCooldown is how long sending stops when NetBox has no
	// config store or the plugin has no device-configs endpoint.
	DeviceConfigDeliveryCooldown time.Duration `envconfig:"DEVICE_CONFIG_DELIVERY_COOLDOWN" default:"10m"`

	// Experimental
	EnableGraphDB bool `envconfig:"ENABLE_GRAPH_DB" default:"false"`

	// Entity matching configuration file path (only used when graph DB is enabled)
	// If empty, default matching rules are used
	EntityMatchingConfigPath string `envconfig:"ENTITY_MATCHING_CONFIG_PATH" default:""`

	// GraphSnapshotHistoryRetentionDays is how many days the graph keeps
	// snapshot history: which ingestion metadata (for example run_id) saw which
	// entity state. graph.Service.ListEntities metadata filters find nothing
	// older. 0 keeps it forever. Only used when graph DB is enabled.
	GraphSnapshotHistoryRetentionDays uint16 `envconfig:"GRAPH_SNAPSHOT_HISTORY_RETENTION_DAYS" default:"7"`
}
