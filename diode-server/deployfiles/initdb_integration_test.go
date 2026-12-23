//go:build integration_test

package deployfiles_test

import (
	"context"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
	"gopkg.in/yaml.v3"

	"github.com/netboxlabs/diode/diode-server/reconciler"
)

const (
	chartInitTemplate = "../../charts/diode/templates/diode-postgresql-initdb-scriptsconfigmap.yaml"
	chartSecretsDir   = "/opt/bitnami/postgresql/secrets"
	initScriptPath    = "/docker-entrypoint-initdb.d/01-init-databases.sh"
)

type role struct{ user, password, dbName string }

// hardRole has the characters that break a value pasted into SQL or folded by an unquoted identifier.
// The = makes libpq read a database name as a list of connection settings.
func hardRole(name string) role {
	return role{
		user:     name + ` Us'er "=#1`,
		password: name + ` p'a/s@s#w d*&x\"$`,
		dbName:   name + ` D'b "=#1`,
	}
}

// padded is the value as a file or an environment variable can hold it, with white space that is not part of it.
func padded(value string) string {
	return " \t" + value + " \r\n"
}

// The init scripts create the roles and databases that the reconciler then opens through PostgresURL,
// so both sides must read one configured value the same way, outer white space included.
func TestComposeInitScriptCreatesWhatPostgresURLConnectsTo(t *testing.T) {
	roles := map[string]role{"DIODE": hardRole("diode"), "HYDRA": hardRole("hydra")}
	env := map[string]string{"POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "admin"}
	for prefix, configured := range roles {
		env[prefix+"_POSTGRES_USER"] = padded(configured.user)
		env[prefix+"_POSTGRES_PASSWORD"] = padded(configured.password)
		env[prefix+"_POSTGRES_DB_NAME"] = padded(configured.dbName)
	}

	ctr := startPostgres(t, env, containerFile(composeInitScript(t), initScriptPath, 0o755))

	for prefix, configured := range roles {
		t.Run(prefix, func(t *testing.T) { requireLogin(t, ctr, configured) })
	}
	t.Run("health check", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		exitCode, output, err := ctr.Exec(ctx, []string{"sh", "-c", composePostgresHealthCheck(t)}, tcexec.Multiplexed())

		require.NoError(t, err)
		report, err := io.ReadAll(output)
		require.NoError(t, err)
		require.Zero(t, exitCode, "services that wait for a healthy postgres do not start: %s", report)
	})
}

func TestChartInitScriptCreatesWhatPostgresURLConnectsTo(t *testing.T) {
	roles := map[string]role{"diode": hardRole("diode"), "hydra": hardRole("hydra")}
	secrets := map[string]string{"postgres-username": "postgres", "postgres-database": "postgres", "postgres-password": "admin"}
	for name, configured := range roles {
		secrets[name+"-username"] = padded(configured.user)
		secrets[name+"-password"] = padded(configured.password)
		secrets[name+"-database"] = padded(configured.dbName)
	}
	files := []testcontainers.ContainerFile{containerFile(chartInitScript(t), initScriptPath, 0o755)}
	for name, value := range secrets {
		files = append(files, containerFile(value+"\n", chartSecretsDir+"/"+name, 0o644))
	}

	ctr := startPostgres(t, map[string]string{"POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "admin"}, files...)

	for name, configured := range roles {
		t.Run(name, func(t *testing.T) { requireLogin(t, ctr, configured) })
	}
}

// composeInitScript returns the script that the compose file hands the postgres service in POSTGRES_INIT_SCRIPT.
func composeInitScript(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile(composeFile)
	require.NoError(t, err)
	var compose struct {
		Services map[string]composeService `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(source, &compose))
	for _, variable := range compose.Services["postgres"].Environment {
		if script, found := strings.CutPrefix(variable, "POSTGRES_INIT_SCRIPT="); found {
			// Compose turns $$ into $ before it starts the container.
			return strings.ReplaceAll(script, "$$", "$")
		}
	}
	require.Fail(t, "the postgres service sets no POSTGRES_INIT_SCRIPT")
	return ""
}

// composePostgresHealthCheck returns the shell command that decides whether the postgres service is healthy.
func composePostgresHealthCheck(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile(composeFile)
	require.NoError(t, err)
	var compose struct {
		Services struct {
			Postgres struct {
				Healthcheck struct {
					Test string `yaml:"test"`
				} `yaml:"healthcheck"`
			} `yaml:"postgres"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(source, &compose))
	require.NotEmpty(t, compose.Services.Postgres.Healthcheck.Test)
	// Compose turns $$ into $ before it starts the container.
	return strings.ReplaceAll(compose.Services.Postgres.Healthcheck.Test, "$$", "$")
}

// chartInitScript returns the script that the chart template holds, as the ConfigMap mount presents it.
func chartInitScript(t *testing.T) string {
	t.Helper()
	template, err := os.ReadFile(chartInitTemplate)
	require.NoError(t, err)
	_, body, found := strings.Cut(string(template), "  init_diode_databases.sh: |\n")
	require.True(t, found)
	body, _, found = strings.Cut(body, "{{- end }}")
	require.True(t, found)
	require.NotContains(t, body, "{{", "the script holds no template action, so the file text is the rendered text")
	return regexp.MustCompile(`(?m)^ {4}`).ReplaceAllString(body, "")
}

func containerFile(content, path string, mode int64) testcontainers.ContainerFile {
	return testcontainers.ContainerFile{Reader: strings.NewReader(content), ContainerFilePath: path, FileMode: mode}
}

func startPostgres(t *testing.T, env map[string]string, files ...testcontainers.ContainerFile) testcontainers.Container {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          env,
			Files:        files,
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})

	t.Cleanup(func() {
		if ctr != nil {
			require.NoError(t, testcontainers.TerminateContainer(ctr))
		}
	})
	require.NoError(t, err, "the init script must finish for PostgreSQL to start")
	return ctr
}

func requireLogin(t *testing.T, ctr testcontainers.Container, configured role) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	host, err := ctr.Host(ctx)
	require.NoError(t, err)
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	portNumber, err := strconv.Atoi(port.Port())
	require.NoError(t, err)
	dbURL, err := reconciler.Config{
		PostgresHost:     host,
		PostgresPort:     portNumber,
		PostgresUser:     padded(configured.user),
		PostgresPassword: padded(configured.password),
		PostgresDBName:   padded(configured.dbName),
		PostgresSSLMode:  "disable",
	}.PostgresURL()
	require.NoError(t, err)

	conn, err := pgx.Connect(ctx, dbURL)

	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close(ctx)) }()
	var user, dbName string
	require.NoError(t, conn.QueryRow(ctx, "select current_user, current_database()").Scan(&user, &dbName))
	require.Equal(t, configured.user, user)
	require.Equal(t, configured.dbName, dbName)
}
