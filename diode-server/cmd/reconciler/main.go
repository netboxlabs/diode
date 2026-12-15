package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/getsentry/sentry-go"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx to database/sql compatibility
	"github.com/kelseyhightower/envconfig"
	"github.com/pressly/goose/v3"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"

	"github.com/netboxlabs/diode/diode-server/authutil"
	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/entitymatcher"
	"github.com/netboxlabs/diode/diode-server/graph"
	"github.com/netboxlabs/diode/diode-server/matching"
	"github.com/netboxlabs/diode/diode-server/migrator"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	"github.com/netboxlabs/diode/diode-server/pprof"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/server"
	"github.com/netboxlabs/diode/diode-server/telemetry"
	diodetls "github.com/netboxlabs/diode/diode-server/tls"
	"github.com/netboxlabs/diode/diode-server/version"
)

const (
	applicationName = "diode-reconciler" // used by sentry

	// used by open telemetry metrics
	telemetryServiceName = "netboxlabs/diode/reconciler"
)

func main() {
	ctx := context.Background()
	s := server.New(ctx, applicationName, version.Release())

	defer s.Recover(sentry.CurrentHub())

	var cfg reconciler.Config
	if err := envconfig.Process("", &cfg); err != nil {
		s.Logger().Error("failed to load the reconciler configuration", "error", err)
		os.Exit(1)
	}

	if cfg.PProfAddr != "" {
		go pprof.Listen(ctx, s.Logger(), cfg.PProfAddr)
	}

	// Set default telemetry configuration if not provided
	if cfg.Telemetry.ServiceName == "" {
		cfg.Telemetry.ServiceName = telemetryServiceName
	}

	// Initialize telemetry
	shutdown, err := telemetry.Setup(ctx, cfg.Telemetry)
	if err != nil {
		s.Logger().Error("failed to initialize telemetry", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := shutdown(ctx); err != nil {
			s.Logger().Error("failed to shutdown telemetry", "error", err)
		}
	}()

	meter := otel.GetMeterProvider().Meter(telemetryServiceName)
	metricRecorder, err := reconciler.NewMetricRecorder(meter, cfg.Telemetry.Environment)
	if err != nil {
		s.Logger().Error("failed to create ingester metrics", "error", err)
		os.Exit(1)
	}

	metricRecorder.SetServiceInfo(ctx, fmt.Sprintf("%s.%s", version.GetBuildVersion(), version.GetBuildCommit()))

	dbURL, err := cfg.PostgresURL()
	if err != nil {
		s.Logger().Error("failed to build the PostgreSQL connection string", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	if cfg.MigrationEnabled {
		if err := runDBMigrations(ctx, s.Logger(), dbURL); err != nil {
			s.Logger().Error("failed to run db migrations", "error", err)
			metricRecorder.RecordServiceStartupAttempt(ctx, false)
			os.Exit(1)
		}
	}

	redisOptions, err := diodetls.NewRedisOptions(diodetls.RedisParams{
		Host:     cfg.RedisHost,
		Port:     cfg.RedisPort,
		Username: cfg.RedisUsername,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
		TLS:      &cfg.RedisTLS,
	})
	if err != nil {
		s.Logger().Error("failed to create Redis options", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}
	redisClient := redis.NewClient(&redisOptions)

	if _, err := redisClient.Ping(ctx).Result(); err != nil {
		s.Logger().Error("failed to connect to redis", "redis", redisClient.String(), "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	// The stream client shares the same connection settings; only the DB
	// differs, so copy the options rather than rebuilding the TLS config.
	redisStreamOptions := redisOptions
	redisStreamOptions.DB = cfg.RedisStreamDB
	redisStreamClient := redis.NewClient(&redisStreamOptions)

	if _, err := redisStreamClient.Ping(ctx).Result(); err != nil {
		s.Logger().Error("failed to connect to redis stream", "redisStream", redisStreamClient.String(), "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	dbPool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		s.Logger().Error("failed to connect to postgres database", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}
	defer dbPool.Close()

	// pgxpool.New opens no connection, and with migrations off nothing else has opened one.
	if err := dbPool.Ping(ctx); err != nil {
		s.Logger().Error("failed to connect to postgres database", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	repository := postgres.NewRepository(dbPool)

	// Initialize graph Service if graph DB feature is enabled
	var graphServiceOpt reconciler.ProcessorOption
	if cfg.EnableGraphDB {
		s.Logger().Info("graph DB feature enabled, initializing graph Service")

		// Load matching configuration if provided
		var matchingConfig *matching.Config
		if cfg.EntityMatchingConfigPath != "" {
			var err error
			matchingConfig, err = matching.LoadMatchingConfig(cfg.EntityMatchingConfigPath)
			if err != nil {
				s.Logger().Warn("failed to load entity matching config, using defaults",
					"path", cfg.EntityMatchingConfigPath,
					"error", err)
			} else {
				s.Logger().Info("loaded entity matching configuration",
					"path", cfg.EntityMatchingConfigPath)
			}
		}

		// Create graph repository adapter
		graphRepo := postgres.NewGraphRepository(dbPool)

		// Create graph Service with repository
		var opts []graph.Option
		if matchingConfig != nil {
			opts = append(opts, graph.WithMatchingConfig(matchingConfig))

			// Create entity matcher for confidence-based matching
			matcherConfig := &matching.EntityMatchingConfig{
				Rules:          matchingConfig.GetFinalRules(),
				GlobalMinConf:  matching.MatchConfidence(matchingConfig.GlobalSettings.DefaultMinConfidence),
				EnableFallback: true,
				CacheResults:   true,
				MaxCacheSize:   1000,
			}
			entityMatcher := entitymatcher.NewMatcher(graphRepo, matcherConfig, s.Logger())
			opts = append(opts, graph.WithEntityMatcher(entityMatcher))
		}
		graphService := graph.NewService(graphRepo, s.Logger(), opts...)

		graphServiceOpt = reconciler.WithGraphService(graphService)
	}

	diodeToNetBoxMaxRetries := 3

	nbClient, err := netboxdiodeplugin.NewClient(
		netboxdiodeplugin.ClientOptions{
			Logger:            s.Logger(),
			BaseURL:           cfg.NetBoxDiodePluginAPIBaseURL,
			ClientID:          cfg.DiodeToNetBoxClientID,
			ClientSecret:      cfg.DiodeToNetBoxClientSecret,
			TokenURL:          cfg.DiodeAuthTokenURL,
			RateLimitRPS:      cfg.DiodeToNetBoxRateLimiterRPS,
			RateLimitBurstRPS: cfg.DiodeToNetBoxRateLimiterBurst,
			MaxRetries:        diodeToNetBoxMaxRetries,
		})
	if err != nil {
		s.Logger().Error("failed to create netbox diode plugin client", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	ops := reconciler.NewOps(repository, nbClient, s.Logger(), nil, reconciler.WithBranchMetrics(metricRecorder))
	ops.Start(ctx)

	// Build processor options
	var processorOpts []reconciler.ProcessorOption
	if graphServiceOpt != nil {
		processorOpts = append(processorOpts, graphServiceOpt)
	}

	ingestionProcessor, err := reconciler.NewIngestionProcessor(ctx, s.Logger(), cfg, redisClient, redisStreamClient, reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup, ops, metricRecorder, processorOpts...)
	if err != nil {
		s.Logger().Error("failed to instantiate ingestion processor", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	if err := s.RegisterComponent(ingestionProcessor); err != nil {
		s.Logger().Error("failed to register ingestion processor", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	// Route to one of the two processors based on AUTO_APPLY_CHANGESETS:
	//   - false: IngestionLogProcessor handles plan only, leaves rows in OPEN for manual review.
	//   - true:  AutoApplyProcessor combines plan + apply in one /bulk-plan-apply round-trip,
	//            never producing intermediate OPEN rows. ResetApplyingIngestionLogs at startup
	//            recovers rows stuck in APPLYING from a previous crash.
	//
	// Both processors take a backpressure function so they yield to the Redis
	// consume loop when the ingest stream is backed up — avoids competing for
	// Postgres + NetBox capacity while the consume loop is still draining.
	backpressure := reconciler.NewStreamLengthBackpressure(s.Logger(), redisStreamClient, reconciler.DefaultRedisStreamID, cfg.IngestionLogProcessorBackpressureThreshold)
	if cfg.AutoApplyChangesets {
		if err := repository.ResetApplyingIngestionLogs(ctx); err != nil {
			s.Logger().Error("failed to reset applying ingestion logs", "error", err)
		}
		autoApplyProcessor := reconciler.NewAutoApplyProcessor(s.Logger(), cfg, repository, ops, metricRecorder, backpressure)
		if err := s.RegisterComponent(autoApplyProcessor); err != nil {
			s.Logger().Error("failed to register auto-apply processor", "error", err)
			metricRecorder.RecordServiceStartupAttempt(ctx, false)
			os.Exit(1)
		}
	} else {
		ingestionLogProcessor := reconciler.NewIngestionLogProcessor(s.Logger(), cfg, repository, ops, metricRecorder, backpressure)
		if err := s.RegisterComponent(ingestionLogProcessor); err != nil {
			s.Logger().Error("failed to register ingestion log processor", "error", err)
			metricRecorder.RecordServiceStartupAttempt(ctx, false)
			os.Exit(1)
		}
	}

	// The counter triggers append to a log; this ticker folds it into the
	// deviation counters.
	if cfg.DeviationCounterTickInterval <= 0 {
		s.Logger().Error("DEVIATION_COUNTER_TICK_INTERVAL must be a positive duration", "value", cfg.DeviationCounterTickInterval)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}
	counterTicker := reconciler.NewDeviationCounterTicker(s.Logger(), cfg.DeviationCounterTickInterval,
		repository.FoldIngestionLogStateObjectTypeCountsLog, metricRecorder.RecordDeviationCounterTick)
	if err := s.RegisterComponent(counterTicker); err != nil {
		s.Logger().Error("failed to register deviation counter ticker", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	authorizer := authutil.NewContextAuthorizer(s.Logger())
	gRPCServer, err := reconciler.NewServer(ctx, s.Logger(), repository, serverInterceptors(authorizer, s.Logger())...)
	if err != nil {
		s.Logger().Error("failed to instantiate gRPC server", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	if err := s.RegisterComponent(gRPCServer); err != nil {
		s.Logger().Error("failed to register gRPC server", "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}

	telemetry.ServePrometheusMetricsIfNecessary(cfg.Telemetry, s.Logger())

	metricRecorder.RecordServiceStartupAttempt(ctx, true)

	if err := s.Run(); err != nil {
		s.Logger().Error("server failure", "serverName", s.Name(), "error", err)
		metricRecorder.RecordServiceStartupAttempt(ctx, false)
		os.Exit(1)
	}
}

func runDBMigrations(ctx context.Context, logger *slog.Logger, dbURL string) error {
	dbDialect := "postgres"
	db, err := goose.OpenDBWithDriver(dbDialect, dbURL)
	if err != nil {
		return fmt.Errorf("failed to open connection to database: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			logger.Error("failed to close connection to database", "error", err)
		}
	}()

	m, err := migrator.NewMigrator(logger, "postgres", db, "/etc/diode/migrations", "")
	if err != nil {
		return fmt.Errorf("failed to create migrator: %v", err)
	}
	if err := m.Run(ctx, migrator.OperationUp); err != nil {
		return err
	}

	return nil
}

func serverInterceptors(authorizer authutil.Authorizer, logger *slog.Logger) []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		authutil.NewUnverifiedJWTInterceptor(logger),
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			// TODO: this is applied to all rpcs but could be checked per rpc
			// if the permissions differ (all are reads currently)
			if err := authorizer.RequireScopes(ctx, []string{authutil.ScopeDiodeRead}); err != nil {
				return nil, err
			}

			return handler(ctx, req)
		},
	}
}
