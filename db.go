package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

type dbSettings struct {
	Host, Port, Name, User, Password string
	TLSMode                          string // required (default), verify-ca, verify-identity, disabled
	CAFile                           string
}

// firstEnv returns the first non-empty variable among keys.
func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func loadSettings() (dbSettings, error) {
	s := dbSettings{
		Host:     firstEnv("DATABASE_HOST", "DB_HOST", "MYSQL_HOST"),
		Port:     firstEnv("DATABASE_PORT", "DB_PORT", "MYSQL_PORT"),
		Name:     firstEnv("DATABASE_NAME", "DB_DATABASE", "DB_NAME", "MYSQL_DATABASE"),
		User:     firstEnv("DATABASE_USERNAME", "DB_USERNAME", "DB_USER", "MYSQL_USER"),
		Password: firstEnv("DATABASE_PASSWORD", "DB_PASSWORD", "MYSQL_PASSWORD"),
		TLSMode:  strings.ToLower(firstEnv("DB_TLS_MODE")),
		CAFile:   firstEnv("DB_CA_FILE"),
	}
	// Fall back to DATABASE_URL (mysql://user:pass@host:port/db?ssl-mode=REQUIRED).
	if s.Host == "" {
		if raw := firstEnv("DATABASE_URL", "DB_URL", "MYSQL_URL"); raw != "" {
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "mysql" {
				return s, errors.New("DATABASE_URL is not a mysql:// URL")
			}
			s.Host, s.Port = u.Hostname(), u.Port()
			s.Name = strings.TrimPrefix(u.Path, "/")
			if u.User != nil {
				s.User = u.User.Username()
				s.Password, _ = u.User.Password()
			}
			if s.TLSMode == "" {
				s.TLSMode = tlsModeFromSSLMode(u.Query().Get("ssl-mode"))
			}
		}
	}
	if s.Port == "" {
		s.Port = "3306"
	}
	if s.TLSMode == "" {
		s.TLSMode = "required"
	}
	if s.Host == "" || s.User == "" || s.Name == "" {
		return s, errors.New("database not configured: set DATABASE_HOST/NAME/USERNAME/PASSWORD (or DATABASE_URL)")
	}
	return s, nil
}

// tlsModeFromSSLMode maps a MySQL ssl-mode (DISABLED, PREFERRED, REQUIRED,
// VERIFY_CA, VERIFY_IDENTITY) to DB_TLS_MODE; empty means the default.
func tlsModeFromSSLMode(m string) string {
	switch strings.ToLower(strings.ReplaceAll(m, "_", "-")) {
	case "disabled":
		return "disabled"
	case "verify-ca":
		return "verify-ca"
	case "verify-identity":
		return "verify-identity"
	default: // preferred and required both encrypt here
		return ""
	}
}

func (s dbSettings) tlsConfig() (*tls.Config, error) {
	switch s.TLSMode {
	case "disabled":
		return nil, nil
	case "required":
		// Encrypt without verifying the server certificate (same as ssl-mode=REQUIRED).
		return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, nil
	case "verify-ca", "verify-identity":
		if s.CAFile == "" {
			return nil, fmt.Errorf("DB_TLS_MODE=%s needs DB_CA_FILE", s.TLSMode)
		}
		pem, err := os.ReadFile(s.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read DB_CA_FILE: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("DB_CA_FILE has no PEM certificate")
		}
		if s.TLSMode == "verify-identity" {
			return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: s.Host}, nil
		}
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // chain is verified below, hostname is not
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("mysql server sent no certificate")
				}
				inter := x509.NewCertPool()
				for _, c := range cs.PeerCertificates[1:] {
					inter.AddCert(c)
				}
				_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter})
				return err
			},
		}, nil
	default:
		return nil, fmt.Errorf("invalid DB_TLS_MODE %q (required, verify-ca, verify-identity, disabled)", s.TLSMode)
	}
}

func openDB(s dbSettings) (*sql.DB, error) {
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(s.Host, s.Port)
	cfg.User = s.User
	cfg.Passwd = s.Password
	cfg.DBName = s.Name
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	// TIMESTAMP columns come back in the session time zone; pin it to UTC so
	// ParseTime with Loc=UTC is right whatever the server default is.
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	// RowsAffected counts matched rows, so an UPDATE with no change is not "not found".
	cfg.ClientFoundRows = true
	tlsCfg, err := s.tlsConfig()
	if err != nil {
		return nil, err
	}
	if tlsCfg != nil {
		if err := mysql.RegisterTLSConfig("app", tlsCfg); err != nil {
			return nil, err
		}
		cfg.TLSConfig = "app"
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

// migrations are applied in order and recorded in schema_migrations.
var migrations = []string{
	`CREATE TABLE IF NOT EXISTS customers (
  id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
  name VARCHAR(120) NOT NULL,
  email VARCHAR(190) NOT NULL,
  phone VARCHAR(30) NOT NULL DEFAULT '',
  birth_date DATE NULL,
  city VARCHAR(80) NOT NULL DEFAULT '',
  state CHAR(2) NOT NULL DEFAULT '',
  plan VARCHAR(20) NOT NULL DEFAULT 'free',
  active BOOLEAN NOT NULL DEFAULT TRUE,
  notes TEXT NULL,
  created_by_pod VARCHAR(255) NOT NULL DEFAULT '',
  created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  UNIQUE KEY uq_customers_email (email),
  KEY idx_customers_name (name),
  KEY idx_customers_state_city (state, city)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci`,
}

// migrateLock serializes migrations across replicas starting together.
const migrateLock = "hgapps_mysql_migrate"

func migrate(ctx context.Context, db *sql.DB) error {
	// GET_LOCK is per session, so hold one connection for the whole run.
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 30)", migrateLock).Scan(&got); err != nil {
		return err
	}
	if !got.Valid || got.Int64 != 1 {
		return errors.New("timed out waiting for the migration lock")
	}
	defer conn.ExecContext(context.Background(), "DO RELEASE_LOCK(?)", migrateLock) //nolint:errcheck

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
  version INT NOT NULL PRIMARY KEY,
  applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
) ENGINE=InnoDB`); err != nil {
		return err
	}
	var current int
	if err := conn.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&current); err != nil {
		return err
	}
	for i := current; i < len(migrations); i++ {
		version := i + 1
		// DDL commits implicitly in MySQL, so keep each statement idempotent.
		if _, err := conn.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", version, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", version); err != nil {
			return err
		}
		log.Printf("migration %d applied", version)
	}
	return nil
}

// migrateWithRetry keeps trying (backoff capped at 30s) until it succeeds or
// ctx is cancelled; the pod stays not-ready meanwhile.
func migrateWithRetry(ctx context.Context, db *sql.DB) error {
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		runCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := migrate(runCtx, db)
		cancel()
		if err == nil {
			return nil
		}
		log.Printf("migrate attempt %d: %v (retry in %s)", attempt, err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func isDuplicate(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}
