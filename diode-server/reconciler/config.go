package reconciler

import (
	"cmp"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/netboxlabs/diode/diode-server/telemetry"
	"github.com/netboxlabs/diode/diode-server/tls"
)

// DefaultDeviationCounterTickInterval is the deviation counter tick interval
// when DEVIATION_COUNTER_TICK_INTERVAL is unset.
const DefaultDeviationCounterTickInterval = DeviationCounterTickInterval(time.Second)

// DeviationCounterTickInterval is how often the reconciler folds the
// deviation counter log into the deviation counters. A Config built without
// envconfig has the zero value, which means DefaultDeviationCounterTickInterval.
type DeviationCounterTickInterval time.Duration

// Decode reads DEVIATION_COUNTER_TICK_INTERVAL for envconfig. A value that is
// not a positive duration is an error, so the reconciler does not start: the
// counters would stop moving.
func (i *DeviationCounterTickInterval) Decode(value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return err
	}
	if d <= 0 {
		return fmt.Errorf("must be a positive duration, got %s", value)
	}
	*i = DeviationCounterTickInterval(d)
	return nil
}

// Get returns the interval, or DefaultDeviationCounterTickInterval for the
// zero value.
func (i DeviationCounterTickInterval) Get() time.Duration {
	return time.Duration(cmp.Or(i, DefaultDeviationCounterTickInterval))
}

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

	// DeviationCounterTickInterval is how often the reconciler folds the
	// deviation counter log into the counters, so they lag by about this much.
	// A fold that takes longer is logged as an error. The default tag repeats
	// DefaultDeviationCounterTickInterval: change both together.
	DeviationCounterTickInterval DeviationCounterTickInterval `envconfig:"DEVIATION_COUNTER_TICK_INTERVAL" default:"1s"`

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

// PostgresURL is the connection string for the configured PostgreSQL database.
// Every value is escaped, so no character in a value is read as URL syntax.
// Space, tab, LF, CR, VT and FF at either end of a value are dropped: a value read from a file
// often carries a line ending, and pgx's key=value form drops them from an unquoted value.
// The host and port travel in the query, because a Unix socket path cannot sit in the URL authority.
// The database name travels there too, because pgx drops leading slashes from the URL path.
//
// An empty host, user or database name is an error. Each would otherwise fall back to a default
// (localhost, the OS user, the database named after the user), and the reconciler would migrate
// whatever database that reached.
//
// An empty SSL mode is sent as prefer. pgx reads a missing mode that way, so naming it changes no
// install: rejecting it would stop an install that works, and disable would turn its TLS off.
//
// A port outside 1 to 65535 is an error. An unset POSTGRES_PORT is read as 0, which pgx rejects
// only when the reconciler migrates or connects.
func (c Config) PostgresURL() (string, error) {
	host := trimASCIISpace(c.PostgresHost)
	user := trimASCIISpace(c.PostgresUser)
	dbName := trimASCIISpace(c.PostgresDBName)

	var empty []string
	for _, required := range []struct{ variable, value string }{
		{"POSTGRES_HOST", host},
		{"POSTGRES_USER", user},
		{"POSTGRES_DB_NAME", dbName},
	} {
		if required.value == "" {
			empty = append(empty, required.variable)
		}
	}
	if len(empty) > 0 {
		return "", fmt.Errorf("PostgreSQL connection settings are empty, set each one: %s", strings.Join(empty, ", "))
	}
	if c.PostgresPort < 1 || c.PostgresPort > 65535 {
		return "", fmt.Errorf("POSTGRES_PORT is %d, set a port from 1 to 65535", c.PostgresPort)
	}

	sslMode := trimASCIISpace(c.PostgresSSLMode)
	if sslMode == "" {
		sslMode = "prefer"
	}

	return (&url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(user, trimASCIISpace(c.PostgresPassword)),
		RawQuery: url.Values{
			"host":    {host},
			"port":    {strconv.Itoa(c.PostgresPort)},
			"dbname":  {dbName},
			"sslmode": {sslMode},
		}.Encode(),
	}).String(), nil
}

func trimASCIISpace(value string) string {
	return strings.Trim(value, " \t\n\v\f\r")
}
