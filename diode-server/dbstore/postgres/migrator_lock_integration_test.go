//go:build integration_test

package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/netboxlabs/diode/diode-server/migrator"
)

// Replicas that start together all run the migrations. Each run must wait
// for the one before it and then find nothing left to apply, so every run
// succeeds and every migration is recorded once. The test migration is slow
// and not idempotent, so a run that does not wait fails.
func TestConcurrentMigrationRunsApplyEachMigrationOnce(t *testing.T) {
	ctx := context.Background()

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_USER": "diode", "POSTGRES_PASSWORD": "diode", "POSTGRES_DB": "diode"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	host, err := ctr.Host(ctx)
	require.NoError(t, err)
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://diode:diode@%s:%s/diode?sslmode=disable", host, port.Port())

	const runs = 3
	errs := make([]error, runs)
	var wg sync.WaitGroup
	for i := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = db.Close() }()
			m, err := migrator.NewMigrator(slog.Default(), "postgres", db, "testdata/slow_migrations", "")
			if err != nil {
				errs[i] = err
				return
			}
			errs[i] = m.Run(ctx, migrator.OperationUp)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "run %d", i)
	}

	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var duplicated int
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM (SELECT version_id FROM goose_db_version GROUP BY version_id HAVING COUNT(*) > 1) d`).Scan(&duplicated))
	require.Zero(t, duplicated, "migrations recorded more than once")
}
