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
	chartScriptPath   = "/docker-entrypoint-initdb.d/init_diode_databases.sh"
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

// rolesThatCannotBeCreated makes the init fail part way: the Diode role is created, then the Hydra role exists already.
func rolesThatCannotBeCreated() (diode, hydra role) {
	return role{user: "diode", password: "TOPSECRET-diode", dbName: "diode"},
		role{user: "postgres", password: "TOPSECRET-hydra", dbName: "hydra"}
}

// The init scripts create the roles and databases that the reconciler then opens through PostgresURL,
// so both sides must read one configured value the same way, outer white space included.
func TestComposeInitScriptCreatesWhatPostgresURLConnectsTo(t *testing.T) {
	diode, hydra := hardRole("diode"), hardRole("hydra")

	ctr, err := startPostgres(t, composePostgresRequest(t, diode, hydra), acceptsConnections())

	require.NoError(t, err, "the init script must finish for PostgreSQL to start")
	t.Run("diode", func(t *testing.T) { requireLogin(t, ctr, diode) })
	t.Run("hydra", func(t *testing.T) { requireLogin(t, ctr, hydra) })
	t.Run("health check", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		exitCode, output, err := ctr.Exec(ctx, []string{"sh", "-c", readComposePostgres(t).Healthcheck.Test}, tcexec.Multiplexed())

		require.NoError(t, err)
		report, err := io.ReadAll(output)
		require.NoError(t, err)
		require.Zero(t, exitCode, "services that wait for a healthy postgres do not start: %s", report)
	})
	// Last, because it ends the container. Docker kills a container that ignores the stop signal, which is exit code 137.
	t.Run("stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		grace := 15 * time.Second

		require.NoError(t, ctr.Stop(ctx, &grace))

		state, err := ctr.State(ctx)
		require.NoError(t, err)
		require.Zero(t, state.ExitCode, "PostgreSQL must get the stop signal and shut down itself")
	})
}

func TestChartInitScriptCreatesWhatPostgresURLConnectsTo(t *testing.T) {
	diode, hydra := hardRole("diode"), hardRole("hydra")

	ctr, err := startPostgres(t, chartPostgresRequest(t, diode, hydra), acceptsConnections())

	require.NoError(t, err, "the init script must finish for PostgreSQL to start")
	t.Run("diode", func(t *testing.T) { requireLogin(t, ctr, diode) })
	t.Run("hydra", func(t *testing.T) { requireLogin(t, ctr, hydra) })
}

// PostgreSQL and psql print the failed statement by default, and CREATE USER holds the password.
func TestInitScriptErrorDoesNotPrintAPassword(t *testing.T) {
	diode, hydra := rolesThatCannotBeCreated()
	requests := map[string]func() testcontainers.ContainerRequest{
		"compose": func() testcontainers.ContainerRequest { return composePostgresRequest(t, diode, hydra) },
		"chart":   func() testcontainers.ContainerRequest { return chartPostgresRequest(t, diode, hydra) },
	}

	for name, request := range requests {
		t.Run(name, func(t *testing.T) {
			ctr, err := startPostgres(t, request(), hasStopped())

			require.NoError(t, err)
			logs := readLogs(t, ctr)
			require.Contains(t, logs, `role "postgres" already exists`, "the cause is in the log")
			require.NotContains(t, logs, "TOPSECRET")
		})
	}
}

// The PostgreSQL image skips the init scripts when the data directory exists, and compose restarts a service that failed.
// Without a check, the restart after a failed first init serves a database that lacks a role.
func TestComposeInitScriptFailureStopsTheNextStart(t *testing.T) {
	diode, hydra := rolesThatCannotBeCreated()
	ctr, err := startPostgres(t, composePostgresRequest(t, diode, hydra), hasStopped())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The data directory is a volume of the container, so it is still there, as it is when compose restarts the service.
	err = ctr.Start(ctx)

	require.NoError(t, err, "PostgreSQL must stop again, not serve the half-made database")
	state, err := ctr.State(ctx)
	require.NoError(t, err)
	require.NotZero(t, state.ExitCode)
	require.Contains(t, readLogs(t, ctr), "the first database init did not finish")
}

// composePostgres is the postgres service as the compose file wires it, with $$ already turned into $ as compose does.
type composePostgres struct {
	Command     []string `yaml:"command"`
	Environment []string `yaml:"environment"`
	Healthcheck struct {
		Test string `yaml:"test"`
	} `yaml:"healthcheck"`
}

func readComposePostgres(t *testing.T) composePostgres {
	t.Helper()
	source, err := os.ReadFile(composeFile)
	require.NoError(t, err)
	var compose struct {
		Services struct {
			Postgres composePostgres `yaml:"postgres"`
		} `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(strings.ReplaceAll(string(source), "$$", "$")), &compose))
	service := compose.Services.Postgres
	require.NotEmpty(t, service.Command)
	require.NotEmpty(t, service.Healthcheck.Test)
	return service
}

// composePostgresRequest runs the service's own command with the variables it declares, so the init script
// reaches the container the way compose hands it over.
func composePostgresRequest(t *testing.T, diode, hydra role) testcontainers.ContainerRequest {
	t.Helper()
	service := readComposePostgres(t)
	configured := map[string]string{
		"POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "admin",
		"DIODE_POSTGRES_USER": padded(diode.user), "DIODE_POSTGRES_PASSWORD": padded(diode.password), "DIODE_POSTGRES_DB_NAME": padded(diode.dbName),
		"HYDRA_POSTGRES_USER": padded(hydra.user), "HYDRA_POSTGRES_PASSWORD": padded(hydra.password), "HYDRA_POSTGRES_DB_NAME": padded(hydra.dbName),
	}
	env := map[string]string{}
	for _, variable := range service.Environment {
		key, value, _ := strings.Cut(variable, "=")
		if key == "POSTGRES_INIT_SCRIPT" {
			env[key] = value
		} else if value, found := configured[key]; found {
			env[key] = value
		}
	}
	require.Contains(t, env, "POSTGRES_INIT_SCRIPT")
	return testcontainers.ContainerRequest{Cmd: service.Command, Env: env}
}

// chartPostgresRequest mounts the chart's script and the secret files it reads.
func chartPostgresRequest(t *testing.T, diode, hydra role) testcontainers.ContainerRequest {
	t.Helper()
	secrets := map[string]string{
		"postgres-username": "postgres", "postgres-database": "postgres", "postgres-password": "admin",
		"diode-username": padded(diode.user), "diode-password": padded(diode.password), "diode-database": padded(diode.dbName),
		"hydra-username": padded(hydra.user), "hydra-password": padded(hydra.password), "hydra-database": padded(hydra.dbName),
	}
	files := []testcontainers.ContainerFile{containerFile(chartInitScript(t), chartScriptPath, 0o755)}
	for name, value := range secrets {
		files = append(files, containerFile(value+"\n", chartSecretsDir+"/"+name, 0o644))
	}
	return testcontainers.ContainerRequest{
		Env:   map[string]string{"POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "admin"},
		Files: files,
	}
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

// acceptsConnections waits for the second start: the image starts PostgreSQL once for the init and once to serve.
func acceptsConnections() wait.Strategy {
	return wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute)
}

func hasStopped() wait.Strategy {
	return wait.ForExit().WithExitTimeout(time.Minute)
}

// startPostgres starts the request in the PostgreSQL image of the compose file and removes the container after the test.
func startPostgres(t *testing.T, request testcontainers.ContainerRequest, started wait.Strategy) (testcontainers.Container, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	request.Image = "postgres:16-alpine"
	request.ExposedPorts = []string{"5432/tcp"}
	request.WaitingFor = started

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: request, Started: true})

	t.Cleanup(func() {
		if ctr != nil {
			require.NoError(t, testcontainers.TerminateContainer(ctr))
		}
	})
	return ctr, err
}

func readLogs(t *testing.T, ctr testcontainers.Container) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reader, err := ctr.Logs(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close()) }()
	logs, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(logs)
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
