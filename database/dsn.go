package database

import (
	"net"
	"net/url"

	"github.com/ariesmaulana/ars-kit/config"
)

// DSN builds a PostgreSQL connection string from config.
// Falls back to "public" schema when DBSchema is empty and "disable" when DBSSLMode is empty.
func DSN(cfg *config.Config) string {
	return DSNWithSchema(cfg, cfg.DBSchema)
}

// DSNWithSchema builds a PostgreSQL connection string for the given schema,
// properly escaping credentials and applying the configured SSL mode.
func DSNWithSchema(cfg *config.Config, schema string) string {
	if schema == "" {
		schema = "public"
	}
	sslMode := cfg.DBSSLMode
	if sslMode == "" {
		sslMode = "disable"
	}

	host := cfg.DBHost
	if cfg.DBPort != "" {
		host = net.JoinHostPort(cfg.DBHost, cfg.DBPort)
	}

	q := url.Values{}
	q.Set("sslmode", sslMode)
	q.Set("search_path", schema)

	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.DBUser, cfg.DBPass),
		Host:     host,
		Path:     "/" + cfg.DBName,
		RawQuery: q.Encode(),
	}
	return u.String()
}
