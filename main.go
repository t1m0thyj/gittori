// Gittori backs up GitHub repositories on a schedule and serves a dashboard
// for configuring, browsing and monitoring the backups.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	password := os.Getenv("DASHBOARD_PASSWORD")
	if password == "" {
		log.Print("warning: DASHBOARD_PASSWORD is not set, so anyone who can reach this port can read the backups and change settings")
	}
	configDir := env("CONFIG_DIR", "/config")
	dataDir := env("DATA_DIR", "/data")

	store, err := OpenStore(filepath.Join(configDir, "gittori.json"))
	if err != nil {
		log.Fatal(err)
	}
	logDir := filepath.Join(configDir, "logs")
	for _, dir := range []string{logDir, dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatal(err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backup := NewBackup(ctx, store, NewGitHub(env("GITHUB_API_URL", "https://api.github.com")), dataDir, logDir)
	backup.defaultToken = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	os.Unsetenv("GITHUB_TOKEN") // git processes don't need to see it
	backup.RestoreRepos()
	go backup.RunSchedule()

	server := &http.Server{
		Addr:              env("LISTEN_ADDR", ":8080"),
		Handler:           NewWeb(store, backup, password),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(shutdownCtx)
	}()

	log.Printf("listening on %s", server.Addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	backup.Wait()
}
