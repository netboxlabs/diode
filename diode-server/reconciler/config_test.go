package reconciler

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// The reconciler hands PostgresURL to pgxpool and, through goose, to pgx's database/sql driver.
// Both parse it with pgx, so the values pgx reads back must be the values that were configured.
func TestConfigPostgresURLCarriesEveryValueAsConfigured(t *testing.T) {
	values := map[string]string{
		"plain":                          "secret",
		"at colon slash":                 "p@ss:w/rd",
		"percent and escape":             "p%41ss%",
		"space":                          "pass word",
		"quote inside":                   "pa'ss",
		"quote first":                    "'pass",
		"quote last":                     "pass'",
		"quote and space":                "it's a pass",
		"double quote":                   `pa"ss`,
		"backslash":                      `pa\ss`,
		"every character together":       "p@ss:w/rd%41 'q' \"x\" \\ #?&=+",
		"query and fragment marks":       "p#ss?sslmode=disable&x=1",
		"empty":                          "",
		"non-breaking space at each end": "\u00a0pass\u00a0",
	}
	parsers := map[string]func(string) (*pgx.ConnConfig, error){
		"pgx": pgx.ParseConfig,
		"pgxpool": func(dsn string) (*pgx.ConnConfig, error) {
			poolConfig, err := pgxpool.ParseConfig(dsn)
			if err != nil {
				return nil, err
			}
			return poolConfig.ConnConfig, nil
		},
	}

	for name, value := range values {
		cfg := Config{
			PostgresHost:     "db.example.com",
			PostgresPort:     5433,
			PostgresDBName:   "dio" + value,
			PostgresUser:     "us" + value,
			PostgresPassword: value,
			PostgresSSLMode:  "disable",
		}
		for parserName, parse := range parsers {
			t.Run(name+"/"+parserName, func(t *testing.T) {
				conn, err := parse(postgresURL(t, cfg))

				require.NoError(t, err)
				require.Equal(t, "db.example.com", conn.Host)
				require.EqualValues(t, 5433, conn.Port)
				require.Equal(t, cfg.PostgresUser, conn.User)
				require.Equal(t, cfg.PostgresPassword, conn.Password)
				require.Equal(t, cfg.PostgresDBName, conn.Database)
				require.Nil(t, conn.TLSConfig, "sslmode=disable")
			})
		}
	}
}

func TestConfigPostgresURLAppliesTheSSLMode(t *testing.T) {
	cfg := Config{PostgresHost: "db.example.com", PostgresPort: 5432, PostgresDBName: "diode", PostgresUser: "diode", PostgresSSLMode: "require"}

	conn, err := pgx.ParseConfig(postgresURL(t, cfg))

	require.NoError(t, err)
	require.NotNil(t, conn.TLSConfig)
	require.Empty(t, conn.Fallbacks, "require has no fallback, prefer and an unset mode fall back to plain text")
}

func TestConfigPostgresURLCarriesTheHostAsConfigured(t *testing.T) {
	hosts := []string{"db.example.com", "10.0.0.5", "::1", "fe80::1%eth0", "/var/run/postgresql", "/cloudsql/proj:region:inst"}

	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			cfg := Config{PostgresHost: host, PostgresPort: 5433, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "disable"}

			conn, err := pgx.ParseConfig(postgresURL(t, cfg))

			require.NoError(t, err)
			require.Equal(t, host, conn.Host)
			require.EqualValues(t, 5433, conn.Port)
		})
	}
}

func TestConfigPostgresURLRejectsAnEmptyRequiredValue(t *testing.T) {
	complete := Config{PostgresHost: "db.example.com", PostgresPort: 5432, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "disable"}
	variables := map[string]func(*Config, string){
		"POSTGRES_HOST":    func(c *Config, value string) { c.PostgresHost = value },
		"POSTGRES_USER":    func(c *Config, value string) { c.PostgresUser = value },
		"POSTGRES_DB_NAME": func(c *Config, value string) { c.PostgresDBName = value },
	}

	for variable, set := range variables {
		for name, empty := range map[string]string{"empty": "", "only whitespace": " \t\n\v\f\r"} {
			t.Run(variable+"/"+name, func(t *testing.T) {
				cfg := complete
				set(&cfg, empty)

				dsn, err := cfg.PostgresURL()

				require.Empty(t, dsn)
				require.ErrorContains(t, err, variable)
				for other := range variables {
					if other != variable {
						require.NotContains(t, err.Error(), other)
					}
				}
				require.NotContains(t, err.Error(), "secret")
			})
		}
	}

	t.Run("names every empty variable", func(t *testing.T) {
		_, err := Config{PostgresPort: 5432, PostgresPassword: "secret", PostgresSSLMode: "disable"}.PostgresURL()

		for variable := range variables {
			require.ErrorContains(t, err, variable)
		}
	})
}

func TestConfigPostgresURLAllowsAnEmptyPassword(t *testing.T) {
	cfg := Config{PostgresHost: "db.example.com", PostgresPort: 5432, PostgresDBName: "diode", PostgresUser: "diode", PostgresSSLMode: "disable"}

	conn, err := pgx.ParseConfig(postgresURL(t, cfg))

	require.NoError(t, err)
	require.Empty(t, conn.Password)
}

func postgresURL(t *testing.T, cfg Config) string {
	t.Helper()
	dsn, err := cfg.PostgresURL()
	require.NoError(t, err)
	return dsn
}

// pgx's key=value form drops ASCII whitespace at either end of an unquoted value, so a value that
// carries some, such as a line ending read from a file, must build the same connection string without it.
func TestConfigPostgresURLIgnoresASCIIWhitespaceAtEitherEnd(t *testing.T) {
	trimmed := Config{PostgresHost: "db.example.com", PostgresPort: 5433, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "require"}
	whitespace := map[string]string{"space": " ", "tab": "\t", "LF": "\n", "CR": "\r", "VT": "\v", "FF": "\f", "CRLF": "\r\n", "all six": " \t\n\v\f\r"}
	sides := map[string]func(value, edge string) string{
		"leading":  func(value, edge string) string { return edge + value },
		"trailing": func(value, edge string) string { return value + edge },
		"both":     func(value, edge string) string { return edge + value + edge },
	}

	for name, edge := range whitespace {
		for side, pad := range sides {
			t.Run(name+"/"+side, func(t *testing.T) {
				cfg := Config{
					PostgresHost:     pad(trimmed.PostgresHost, edge),
					PostgresPort:     trimmed.PostgresPort,
					PostgresDBName:   pad(trimmed.PostgresDBName, edge),
					PostgresUser:     pad(trimmed.PostgresUser, edge),
					PostgresPassword: pad(trimmed.PostgresPassword, edge),
					PostgresSSLMode:  pad(trimmed.PostgresSSLMode, edge),
				}

				require.Equal(t, postgresURL(t, trimmed), postgresURL(t, cfg))
			})
		}
	}
}

func TestConfigPostgresURLKeepsWhitespaceInsideAValue(t *testing.T) {
	cfg := Config{PostgresHost: "db.example.com", PostgresPort: 5433, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "s e\tc\nr\re\vt\fs", PostgresSSLMode: "disable"}

	conn, err := pgx.ParseConfig(postgresURL(t, cfg))

	require.NoError(t, err)
	require.Equal(t, cfg.PostgresPassword, conn.Password)
}

func TestConfigPostgresURLCarriesASlashInTheDatabaseName(t *testing.T) {
	for _, name := range []string{"/diode", "//diode", "dio/de", "diode/", "/"} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{PostgresHost: "db.example.com", PostgresPort: 5433, PostgresDBName: name, PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "disable"}

			conn, err := pgx.ParseConfig(postgresURL(t, cfg))

			require.NoError(t, err)
			require.Equal(t, name, conn.Database)
		})
	}
}
