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
	"syscall"
	"time"
)

type app struct {
	db       *sql.DB
	store    *store
	settings dbSettings
	dbErr    error
	hostname string
	authUser string
	authPass string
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

	a.settings, a.dbErr = loadSettings()
	if a.dbErr == nil {
		a.db, a.dbErr = openDB(a.settings)
	}
	if a.dbErr == nil {
		a.store = &store{db: a.db, pod: host}
		log.Printf("database %s:%s/%s user=%s tls=%s", a.settings.Host, a.settings.Port, a.settings.Name, a.settings.User, a.settings.TLSMode)
		// Migrate in the background so the HTTP probes answer meanwhile.
		go func() {
			if err := migrateWithRetry(a.db); err != nil {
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
