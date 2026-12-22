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
		"plain":                      "secret",
		"at colon slash":             "p@ss:w/rd",
		"percent and escape":         "p%41ss%",
		"space":                      "pass word",
		"quote inside":               "pa'ss",
		"quote first":                "'pass",
		"quote last":                 "pass'",
		"quote and space":            "it's a pass",
		"double quote":               `pa"ss`,
		"backslash":                  `pa\ss`,
		"every character together":   "p@ss:w/rd%41 'q' \"x\" \\ #?&=+",
		"query and fragment marks":   "p#ss?sslmode=disable&x=1",
		"empty":                      "",
		"leading and trailing space": " pass ",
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
				conn, err := parse(cfg.PostgresURL())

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

	conn, err := pgx.ParseConfig(cfg.PostgresURL())

	require.NoError(t, err)
	require.NotNil(t, conn.TLSConfig)
}

func TestConfigPostgresURLCarriesTheHostAsConfigured(t *testing.T) {
	hosts := []string{"db.example.com", "10.0.0.5", "::1", "fe80::1%eth0", "/var/run/postgresql", "/cloudsql/proj:region:inst"}

	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			cfg := Config{PostgresHost: host, PostgresPort: 5433, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "disable"}

			conn, err := pgx.ParseConfig(cfg.PostgresURL())

			require.NoError(t, err)
			require.Equal(t, host, conn.Host)
			require.EqualValues(t, 5433, conn.Port)
		})
	}
}

func TestConfigPostgresURLParsesWithoutAHost(t *testing.T) {
	cfg := Config{PostgresPort: 5432, PostgresDBName: "diode", PostgresUser: "diode", PostgresPassword: "secret", PostgresSSLMode: "disable"}

	_, err := pgx.ParseConfig(cfg.PostgresURL())

	require.NoError(t, err)
}
