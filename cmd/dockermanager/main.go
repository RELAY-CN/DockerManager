package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RELAY-CN/DockerManager/internal/control"
)

func main() {
	if err := run(); err != nil {
		slog.Error("DockerManager stopped", "error", err)
		os.Exit(1)
	}
}
func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
func run() error {
	store, err := control.Open(env("DM_DB", "data/control.db"))
	if err != nil {
		return err
	}
	defer store.Close()
	proxies, err := control.ParseTrustedProxies(os.Getenv("DM_TRUSTED_PROXIES"))
	if err != nil {
		return err
	}
	config := control.HTTPConfig{AdminToken: os.Getenv("DM_ADMIN_TOKEN"), ServiceToken: os.Getenv("DM_SERVICE_TOKEN"), PublicURL: env("DM_PUBLIC_URL", "http://127.0.0.1:8080"), WebDir: os.Getenv("DM_WEB_DIR"), TrustedProxies: proxies}
	if err = control.ValidateWebDir(config.WebDir); err != nil {
		return err
	}
	handler, err := control.Handler(control.NewService(store), config)
	if err != nil {
		return err
	}
	certFile, keyFile := os.Getenv("DM_TLS_CERT_FILE"), os.Getenv("DM_TLS_KEY_FILE")
	tlsEnabled, err := tlsFiles(certFile, keyFile)
	if err != nil {
		return err
	}
	addr := env("DM_LISTEN", "127.0.0.1:8080")
	if err = listenPolicy(addr, tlsEnabled, os.Getenv("DM_ALLOW_PLAINTEXT_LISTEN") == "true"); err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fail := make(chan error, 1)
	go func() {
		slog.Info("DockerManager listening", "address", server.Addr, "tls", tlsEnabled)
		if tlsEnabled {
			fail <- server.ListenAndServeTLS(certFile, keyFile)
			return
		}
		fail <- server.ListenAndServe()
	}()
	select {
	case err = <-fail:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(shutdown)
}
