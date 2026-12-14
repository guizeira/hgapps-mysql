// hgapps-mysql is a customer-like test application for the HGApps customers
// cluster: a small customer registry (create, search, edit, delete, CSV export,
// bulk seed) on top of the MySQL database the platform injects.
package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

type app struct {
	db       *sql.DB
	store    *store
	settings dbSettings
	dbErr    error
	schemaOK atomic.Bool // set once migrations are applied
	hostname string
	authUser string
	authPass string
	exec     execConfig
	shells   *shellManager
	pages    pages
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	host, _ := os.Hostname()
	a := &app{hostname: host, pages: loadPages()}
	a.authUser = firstEnv("APP_USER")
	if a.authUser == "" {
		a.authUser = "admin"
	}
	a.authPass = firstEnv("APP_PASSWORD")
	if a.authPass == "" {
		log.Printf("APP_PASSWORD is empty: the app is open to anyone who has the URL")
	}
	a.exec = resolveExec(firstEnv("TENANT_EXEC_ENABLED", "APP_EXEC_ENABLED") == "true", a.authPass != "")
	if a.exec.enabled {
		a.shells = newShellManager(a.exec.shellArgv)
		log.Printf("in-pod exec ENABLED (%s): /shell runs commands in this container", a.exec.shell)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a.settings, a.dbErr = loadSettings()
	if a.dbErr == nil {
		a.db, a.dbErr = openDB(a.settings)
	}
	if a.dbErr == nil {
		a.store = &store{db: a.db, pod: host}
		log.Printf("database %s:%s/%s user=%s tls=%s", a.settings.Host, a.settings.Port, a.settings.Name, a.settings.User, a.settings.TLSMode)
		// Migrate in the background so the probes answer meanwhile; /readyz
		// stays 503 until the schema is in place.
		go func() {
			if err := migrateWithRetry(ctx, a.db); err != nil {
				log.Printf("migration stopped: %v", err)
				return
			}
			a.schemaOK.Store(true)
			log.Printf("schema ready")
		}()
	} else {
		log.Printf("database disabled: %v", a.dbErr)
	}

	port := firstEnv("PORT")
	if port == "" {
		port = "8080"
	}
	// No WriteTimeout: CSV export and seed can legitimately take minutes.
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           a.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	go func() {
		log.Printf("listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	log.Printf("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	if a.db != nil {
		_ = a.db.Close()
	}
}
