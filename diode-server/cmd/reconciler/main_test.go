package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

const runAsReconcilerEnv = "DIODE_RECONCILER_TEST_RUN_AS_RECONCILER"

// TestMain lets a test start this binary again as the reconciler, so the test reads a real exit code.
func TestMain(m *testing.M) {
	if os.Getenv(runAsReconcilerEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestReconcilerExitsNonZeroOnAnInvalidConfigValue(t *testing.T) {
	tests := map[string]struct {
		variable string
		change   func(env map[string]string)
	}{
		"a port that is not a number": {
			variable: "POSTGRES_PORT",
			change:   func(env map[string]string) { env["POSTGRES_PORT"] = "abc" },
		},
		"a required value that is unset": {
			variable: "DIODE_AUTH_TOKEN_URL",
			change:   func(env map[string]string) { delete(env, "DIODE_AUTH_TOKEN_URL") },
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			tt.change(env)

			exitCode, output := runReconciler(t, env)

			require.Equal(t, 1, exitCode, output)
			require.Contains(t, output, tt.variable)
		})
	}
}

// With migrations off, nothing else opens a PostgreSQL connection before the reconciler serves.
func TestReconcilerExitsNonZeroWhenPostgresDoesNotAnswer(t *testing.T) {
	redisServer := miniredis.RunT(t)
	env := validEnv()
	env["REDIS_HOST"] = redisServer.Host()
	env["REDIS_PORT"] = redisServer.Port()
	env["MIGRATION_ENABLED"] = "false"
	env["POSTGRES_PORT"] = closedPort(t)

	exitCode, output := runReconciler(t, env)

	require.Equal(t, 1, exitCode, output)
	require.Contains(t, output, "failed to connect to postgres database")
	require.NotContains(t, output, "secret")
}

// closedPort returns a local TCP port that refuses connections.
func closedPort(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	return port
}

func validEnv() map[string]string {
	return map[string]string{
		"POSTGRES_HOST":                    "127.0.0.1",
		"POSTGRES_PORT":                    "5432",
		"POSTGRES_DB_NAME":                 "diode",
		"POSTGRES_USER":                    "diode",
		"POSTGRES_PASSWORD":                "secret",
		"NETBOX_DIODE_PLUGIN_API_BASE_URL": "http://127.0.0.1:1/api/plugins/diode",
		"DIODE_AUTH_TOKEN_URL":             "http://127.0.0.1:1/token",
		"DIODE_TO_NETBOX_CLIENT_ID":        "client",
		"DIODE_TO_NETBOX_CLIENT_SECRET":    "client-secret",
	}
}

// runReconciler runs the reconciler with only the given environment and returns its exit code and output.
func runReconciler(t *testing.T, env map[string]string) (int, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = []string{runAsReconcilerEnv + "=1"}
	for variable, value := range env {
		cmd.Env = append(cmd.Env, variable+"="+value)
	}

	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "the reconciler did not exit: %s", output)

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(output)
	}
	require.NoError(t, err)
	return 0, string(output)
}
