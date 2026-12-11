// hgapps-mysql is a minimal test application for the HGApps customers cluster.
// It reads the database contract injected by the platform (DATABASE_* or DB_*,
// with DATABASE_URL as fallback), connects to MySQL over TLS and exposes a few
// endpoints to check connectivity, TLS and read/write access.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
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
			if m := strings.ToLower(u.Query().Get("ssl-mode")); m == "disabled" && s.TLSMode == "" {
				s.TLSMode = "disabled"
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

func (s dbSettings) tlsConfig() (*tls.Config, error) {
	switch s.TLSMode {
	case "disabled":
		return nil, nil
	case "required":
		// Encrypt without verifying the server certificate (the preprod MySQL
		// uses a self-signed certificate; same as ssl-mode=REQUIRED).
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
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 10 * time.Second
	cfg.WriteTimeout = 10 * time.Second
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
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

const schema = `CREATE TABLE IF NOT EXISTS notes (
  id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
  body VARCHAR(500) NOT NULL,
  pod VARCHAR(255) NOT NULL,
  created_at TIMESTAMP(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

type app struct {
	db       *sql.DB
	settings dbSettings
	dbErr    error
	hostname string
}

type dbInfo struct {
	Host           string `json:"host"`
	Port           string `json:"port"`
	Database       string `json:"database"`
	User           string `json:"user"`
	TLSMode        string `json:"tls_mode"`
	Version        string `json:"version,omitempty"`
	ServerHostname string `json:"server_hostname,omitempty"`
	CurrentUser    string `json:"current_user,omitempty"`
	SSLVersion     string `json:"ssl_version,omitempty"`
	SSLCipher      string `json:"ssl_cipher,omitempty"`
	SecureRequired string `json:"require_secure_transport,omitempty"`
	LatencyMS      int64  `json:"ping_latency_ms,omitempty"`
	Notes          int64  `json:"notes,omitempty"`
	Error          string `json:"error,omitempty"`
}

type note struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	Pod       string    `json:"pod"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *app) info(ctx context.Context) dbInfo {
	i := dbInfo{Host: a.settings.Host, Port: a.settings.Port, Database: a.settings.Name, User: a.settings.User, TLSMode: a.settings.TLSMode}
	if a.dbErr != nil {
		i.Error = a.dbErr.Error()
		return i
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	// A single connection so the session status matches the query.
	conn, err := a.db.Conn(ctx)
	if err != nil {
		i.Error = err.Error()
		return i
	}
	defer conn.Close()
	if err := conn.PingContext(ctx); err != nil {
		i.Error = err.Error()
		return i
	}
	i.LatencyMS = time.Since(start).Milliseconds()
	var name string
	row := conn.QueryRowContext(ctx, "SELECT VERSION(), @@hostname, CURRENT_USER(), @@require_secure_transport")
	if err := row.Scan(&i.Version, &i.ServerHostname, &i.CurrentUser, &i.SecureRequired); err != nil {
		i.Error = err.Error()
		return i
	}
	_ = conn.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_version'").Scan(&name, &i.SSLVersion)
	_ = conn.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &i.SSLCipher)
	_ = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM notes").Scan(&i.Notes)
	return i
}

func (a *app) listNotes(ctx context.Context) ([]note, error) {
	if a.dbErr != nil {
		return nil, a.dbErr
	}
	rows, err := a.db.QueryContext(ctx, "SELECT id, body, pod, created_at FROM notes ORDER BY id DESC LIMIT 20")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []note{}
	for rows.Next() {
		var n note
		if err := rows.Scan(&n.ID, &n.Body, &n.Pod, &n.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (a *app) addNote(ctx context.Context, body string) error {
	if a.dbErr != nil {
		return a.dbErr
	}
	body = strings.TrimSpace(body)
	if body == "" {
		body = "ping at " + time.Now().UTC().Format(time.RFC3339)
	}
	if len(body) > 500 {
		body = body[:500]
	}
	_, err := a.db.ExecContext(ctx, "INSERT INTO notes (body, pod) VALUES (?, ?)", body, a.hostname)
	return err
}

var page = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>hgapps-mysql</title>
<style>
body{font-family:system-ui,sans-serif;max-width:860px;margin:2rem auto;padding:0 1rem;color:#1f2328}
h1{font-size:1.4rem}table{border-collapse:collapse;width:100%;margin:1rem 0}
td,th{border:1px solid #d0d7de;padding:.35rem .6rem;text-align:left;font-size:.9rem}
th{background:#f6f8fa;width:30%}.ok{color:#1a7f37;font-weight:600}.err{color:#cf222e;font-weight:600}
form{display:flex;gap:.5rem}input[type=text]{flex:1;padding:.4rem}button{padding:.4rem .9rem}
code{background:#f6f8fa;padding:.1rem .3rem}
</style></head><body>
<h1>hgapps-mysql test app</h1>
<p>Pod <code>{{.Pod}}</code> &mdash; status:
{{if .Info.Error}}<span class="err">database error</span>{{else}}<span class="ok">connected</span>{{end}}</p>
<table>
<tr><th>Host</th><td>{{.Info.Host}}:{{.Info.Port}}</td></tr>
<tr><th>Database / user</th><td>{{.Info.Database}} / {{.Info.User}}</td></tr>
<tr><th>TLS mode (client)</th><td>{{.Info.TLSMode}}</td></tr>
{{if .Info.Error}}<tr><th>Error</th><td class="err">{{.Info.Error}}</td></tr>{{else}}
<tr><th>Server version</th><td>{{.Info.Version}}</td></tr>
<tr><th>Server hostname</th><td>{{.Info.ServerHostname}}</td></tr>
<tr><th>CURRENT_USER()</th><td>{{.Info.CurrentUser}}</td></tr>
<tr><th>Session TLS</th><td>{{if .Info.SSLCipher}}{{.Info.SSLVersion}} / {{.Info.SSLCipher}}{{else}}<span class="err">not encrypted</span>{{end}}</td></tr>
<tr><th>require_secure_transport</th><td>{{.Info.SecureRequired}}</td></tr>
<tr><th>Ping latency</th><td>{{.Info.LatencyMS}} ms</td></tr>
<tr><th>Rows in notes</th><td>{{.Info.Notes}}</td></tr>{{end}}
</table>
<form method="post" action="/notes"><input type="text" name="body" maxlength="500" placeholder="Write a note (empty = timestamp)"><button>Insert</button></form>
{{if .NotesErr}}<p class="err">{{.NotesErr}}</p>{{end}}
<table><tr><th>id</th><th>body</th><th>pod</th><th>created_at (UTC)</th></tr>
{{range .Notes}}<tr><td>{{.ID}}</td><td>{{.Body}}</td><td>{{.Pod}}</td><td>{{.CreatedAt.UTC.Format "2006-01-02 15:04:05.000"}}</td></tr>{{end}}
</table>
<p>JSON: <a href="/api/db">/api/db</a> &middot; <a href="/api/notes">/api/notes</a> &middot; probes <a href="/healthz">/healthz</a> <a href="/readyz">/readyz</a></p>
</body></html>`))

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if a.dbErr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error", "error": a.dbErr.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := a.db.PingContext(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "error", "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/db", func(w http.ResponseWriter, r *http.Request) {
		i := a.info(r.Context())
		code := http.StatusOK
		if i.Error != "" {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, i)
	})
	mux.HandleFunc("GET /api/notes", func(w http.ResponseWriter, r *http.Request) {
		n, err := a.listNotes(r.Context())
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, n)
	})
	mux.HandleFunc("POST /api/notes", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in)
		if err := a.addNote(r.Context(), in.Body); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"status": "created"})
	})
	mux.HandleFunc("POST /notes", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := a.addNote(r.Context(), r.FormValue("body")); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		data := struct {
			Pod      string
			Info     dbInfo
			Notes    []note
			NotesErr string
		}{Pod: a.hostname, Info: a.info(r.Context())}
		if n, err := a.listNotes(r.Context()); err != nil {
			data.NotesErr = err.Error()
		} else {
			data.Notes = n
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(w, data); err != nil {
			log.Printf("render: %v", err)
		}
	})
	return logRequests(mux)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

// migrate creates the schema, retrying while the database is unreachable.
func migrate(db *sql.DB) error {
	var err error
	for attempt := 1; attempt <= 10; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err = db.ExecContext(ctx, schema)
		cancel()
		if err == nil {
			return nil
		}
		log.Printf("migrate attempt %d: %v", attempt, err)
		time.Sleep(time.Duration(attempt) * time.Second)
	}
	return err
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	host, _ := os.Hostname()
	a := &app{hostname: host}

	a.settings, a.dbErr = loadSettings()
	if a.dbErr == nil {
		a.db, a.dbErr = openDB(a.settings)
	}
	if a.dbErr == nil {
		log.Printf("database %s:%s/%s user=%s tls=%s", a.settings.Host, a.settings.Port, a.settings.Name, a.settings.User, a.settings.TLSMode)
		// Migrate in the background so the HTTP probes answer meanwhile.
		go func() {
			if err := migrate(a.db); err != nil {
				log.Printf("migration failed: %v", err)
				return
			}
			log.Printf("schema ready")
		}()
	} else {
		log.Printf("database disabled: %v", a.dbErr)
	}

	port := firstEnv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{Addr: ":" + port, Handler: a.routes(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
	if a.db != nil {
		_ = a.db.Close()
	}
}
