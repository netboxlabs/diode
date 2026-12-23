package deployfiles_test

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	composeFile     = "../docker/docker-compose.yaml"
	chartQuickstart = "../../charts/diode/scripts/quickstart.sh"
)

type composeService struct {
	Entrypoint  []string `yaml:"entrypoint"`
	Environment []string `yaml:"environment"`
}

// Hydra reads its connection string as a URL, so the values that docker compose hands it need escaping.
// Each service runs as compose wires it: its own entrypoint, with only the variables it declares.
func TestComposeStartsHydraWithTheConfiguredConnectionValues(t *testing.T) {
	user, password, dbName := `hy'dra: "#1`, `p'a/s@s#w: d*&x\"$+=%41?`, `hy'dra db/#1`
	configured := map[string]string{
		"HYDRA_POSTGRES_USER":     " \t" + user + " \r\n",
		"HYDRA_POSTGRES_PASSWORD": " \t" + password + " \r\n",
		"HYDRA_POSTGRES_DB_NAME":  " \t" + dbName + " \r\n",
		"POSTGRES_HOST":           " \tpostgres \r\n",
		"POSTGRES_PORT":           "5433",
	}

	for _, name := range []string{"hydra", "hydra-migrate"} {
		t.Run(name, func(t *testing.T) {
			dsn, args, err := runHydraEntrypoint(t, composeHydraService(t, name), configured)

			require.NoError(t, err)
			conn, err := pgx.ParseConfig(dsn)
			require.NoError(t, err)
			require.Equal(t, user, conn.User, "without the outer white space, as the reconciler sends its own values")
			require.Equal(t, password, conn.Password)
			require.Equal(t, dbName, conn.Database)
			require.Equal(t, "postgres", conn.Host)
			require.EqualValues(t, 5433, conn.Port)
			require.Nil(t, conn.TLSConfig, "sslmode=disable")
			require.Equal(t, "20", conn.RuntimeParams["max_conns"])
			require.Equal(t, "4", conn.RuntimeParams["max_idle_conns"])
			require.Equal(t, "migrate sql up", args, "the arguments reach hydra")
		})
	}
}

// Hydra's driver fills an empty user or database name with a default of its own.
// A host or port that the URL cannot hold makes Hydra print the whole URL, password included.
func TestComposeHydraEntrypointRejectsAValueTheURLCannotHold(t *testing.T) {
	service := composeHydraService(t, "hydra")

	for name, tc := range map[string]struct{ variable, value string }{
		"empty user":             {"HYDRA_POSTGRES_USER", ""},
		"blank database name":    {"HYDRA_POSTGRES_DB_NAME", " \n"},
		"empty host":             {"POSTGRES_HOST", ""},
		"blank host":             {"POSTGRES_HOST", " \t"},
		"host with a space":      {"POSTGRES_HOST", "post gres"},
		"host with a bracket":    {"POSTGRES_HOST", "[::1"},
		"host with a bad escape": {"POSTGRES_HOST", "[fe80::1%eth0]"},
		"host with a percent":    {"POSTGRES_HOST", "post%20gres"},
		"host with an at sign":   {"POSTGRES_HOST", "other@postgres"},
		"host with a slash":      {"POSTGRES_HOST", "postgres/other"},
		"empty port":             {"POSTGRES_PORT", ""},
		"port with a space":      {"POSTGRES_PORT", "5432 "},
		"port that is no number": {"POSTGRES_PORT", "abc"},
	} {
		t.Run(name, func(t *testing.T) {
			configured := map[string]string{
				"HYDRA_POSTGRES_USER": "hydra", "HYDRA_POSTGRES_PASSWORD": "secret", "HYDRA_POSTGRES_DB_NAME": "hydra",
				"POSTGRES_HOST": "postgres", "POSTGRES_PORT": "5432",
			}
			configured[tc.variable] = tc.value

			dsn, _, err := runHydraEntrypoint(t, service, configured)

			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "hydra must not start")
			require.Contains(t, string(exit.Stderr), tc.variable)
			require.NotContains(t, string(exit.Stderr), "secret")
			require.Empty(t, dsn)
		})
	}
}

// The check on the host must not stop a host that a URL can hold.
func TestComposeHydraEntrypointAcceptsEachFormOfHost(t *testing.T) {
	service := composeHydraService(t, "hydra")

	for configuredHost, host := range map[string]string{
		"postgres":           "postgres",
		"my_db-1.example":    "my_db-1.example",
		"10.0.0.1":           "10.0.0.1",
		"[::1]":              "::1",
		"[fe80::1%25eth0]":   "fe80::1%eth0",
		"[fe80::1%25br-lan]": "fe80::1%br-lan",
		"[fe80::1%25wg_0]":   "fe80::1%wg_0",
		"[::ffff:192.0.2.1]": "::ffff:192.0.2.1",
	} {
		t.Run(configuredHost, func(t *testing.T) {
			configured := map[string]string{
				"HYDRA_POSTGRES_USER": "hydra", "HYDRA_POSTGRES_PASSWORD": "secret", "HYDRA_POSTGRES_DB_NAME": "hydra",
				"POSTGRES_HOST": configuredHost, "POSTGRES_PORT": "5432",
			}

			dsn, _, err := runHydraEntrypoint(t, service, configured)

			require.NoError(t, err)
			parsed, err := url.Parse(dsn)
			require.NoError(t, err)
			require.Equal(t, host, parsed.Hostname())
			require.Equal(t, "5432", parsed.Port())
		})
	}
}

// An override file can point Hydra at another PostgreSQL by setting DSN, as it could when this file set DSN itself.
func TestComposeHydraEntrypointKeepsADSNFromAnOverrideFile(t *testing.T) {
	override := "postgres://ext:pw@managed.example:5432/ext?sslmode=require"

	for _, name := range []string{"hydra", "hydra-migrate"} {
		t.Run(name, func(t *testing.T) {
			service := composeHydraService(t, name)
			service.Environment = append(service.Environment, "DSN="+override)
			configured := map[string]string{
				"HYDRA_POSTGRES_USER": "hydra", "HYDRA_POSTGRES_PASSWORD": "secret", "HYDRA_POSTGRES_DB_NAME": "hydra",
				"POSTGRES_HOST": "postgres", "POSTGRES_PORT": "5432", "DSN": override,
			}

			dsn, args, err := runHydraEntrypoint(t, service, configured)

			require.NoError(t, err)
			require.Equal(t, override, dsn)
			require.Equal(t, "migrate sql up", args)
		})
	}
}

func composeHydraService(t *testing.T, name string) composeService {
	t.Helper()
	source, err := os.ReadFile(composeFile)
	require.NoError(t, err)
	var compose struct {
		Services map[string]composeService `yaml:"services"`
	}
	require.NoError(t, yaml.Unmarshal(source, &compose))
	require.Contains(t, compose.Services, name)
	return compose.Services[name]
}

// runHydraEntrypoint runs the service's entrypoint with a stand-in for hydra that prints its DSN and its arguments.
func runHydraEntrypoint(t *testing.T, service composeService, configured map[string]string) (dsn, args string, err error) {
	t.Helper()
	require.Len(t, service.Entrypoint, 4, "a shell, -c, the script and the name the script runs under")
	// Compose turns $$ into $ before it starts the container.
	script := strings.ReplaceAll(service.Entrypoint[2], "$$", "$")
	stubDir := t.TempDir()
	stub := "#!/bin/sh\nprintf '%s\\n%s' \"$DSN\" \"$*\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "hydra"), []byte(stub), 0o700))

	cmd := exec.Command(service.Entrypoint[0], service.Entrypoint[1], script, service.Entrypoint[3], "migrate", "sql", "up")
	cmd.Env = []string{"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH")}
	for _, variable := range service.Environment {
		key, _, _ := strings.Cut(variable, "=")
		if value, found := configured[key]; found {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	out, err := cmd.Output()
	dsn, args, _ = strings.Cut(string(out), "\n")
	return dsn, args, err
}

func TestChartQuickstartStoresAHydraDSNThatCarriesTheHydraPassword(t *testing.T) {
	// The stand-in for the random secret also fills the client secrets, which the script writes as JSON.
	password := `p@ss#w%41:d'&x?`

	arguments, out, err := runChartQuickstart(t, password, nil)

	require.NoError(t, err, out)
	require.Contains(t, arguments, "--from-literal=hydra-password="+password+"\n", "the password of the hydra role")
	var dsn string
	for _, argument := range strings.Split(arguments, "\n") {
		if value, found := strings.CutPrefix(argument, "--from-literal=dsn="); found {
			dsn = value
		}
	}
	conn, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, password, conn.Password)
	require.Equal(t, "hydra", conn.User)
	require.Equal(t, "hydra", conn.Database)
	require.Equal(t, "diode-postgresql.diode.svc.cluster.local", conn.Host)
}

func TestChartQuickstartStoresNoHydraDSNWhenThePasswordCannotBeEncoded(t *testing.T) {
	arguments, out, err := runChartQuickstart(t, "secret", map[string]string{"od": "#!/bin/sh\nexit 1\n"})

	require.Error(t, err, out)
	require.NotContains(t, arguments, "--from-literal=dsn=")
}

// runChartQuickstart runs the script as an operator runs it, with stand-ins for kubectl and for the random secrets.
// It returns the arguments of every kubectl call that changes the cluster, one to a line.
func runChartQuickstart(t *testing.T, generatedSecret string, moreStubs map[string]string) (arguments, out string, err error) {
	t.Helper()
	script, err := filepath.Abs(chartQuickstart)
	require.NoError(t, err)
	stubDir := t.TempDir()
	calls := filepath.Join(stubDir, "kubectl-arguments")
	stubs := map[string]string{
		// No secret exists yet, and the last read of the OAuth2 secret returns nothing.
		"kubectl": "#!/bin/sh\ncase \"$*\" in *jsonpath*) exit 0 ;; esac\nif [ \"$1\" = get ]; then exit 1; fi\nprintf '%s\\n' \"$@\" >> \"$KUBECTL_ARGUMENTS\"\n",
		"base64":  "#!/bin/sh\nif [ \"${1:-}\" = -d ]; then exec cat; fi\ncat > /dev/null\nprintf '%s\\n' \"$GENERATED_SECRET\"\n",
	}
	for name, stub := range moreStubs {
		stubs[name] = stub
	}
	for name, stub := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(stubDir, name), []byte(stub), 0o700))
	}
	cmd := exec.Command("bash", script, "diode")
	// The script writes client-credentials.json to its working directory.
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KUBECTL_ARGUMENTS=" + calls,
		"GENERATED_SECRET=" + generatedSecret,
	}

	combined, err := cmd.CombinedOutput()

	recorded, readErr := os.ReadFile(calls)
	if readErr != nil && !os.IsNotExist(readErr) {
		require.NoError(t, readErr)
	}
	return string(recorded), string(combined), err
}
