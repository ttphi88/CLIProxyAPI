// Command reqlog-api serves the read-only CPA traffic API for agents. It runs
// as its own container from the CPA image; see internal/reqlogapi.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the TZ zone for the docs in a minimal image

	"github.com/router-for-me/CLIProxyAPI/v8/internal/reqlogapi"
	log "github.com/sirupsen/logrus"
)

func main() {
	if err := run(); err != nil {
		log.Errorf("reqlog-api: %v", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := reqlogapi.ConfigFromEnv()
	if err != nil {
		return err
	}
	srv, err := reqlogapi.New(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if errClose := srv.Close(); errClose != nil {
			log.Errorf("reqlog-api: close: %v", errClose)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	httpSrv := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if errShutdown := httpSrv.Shutdown(shutdownCtx); errShutdown != nil {
			log.Errorf("reqlog-api: shutdown: %v", errShutdown)
		}
	}()
	log.Infof("reqlog-api: listening on %s, docs at %s/", cfg.Listen, cfg.BaseURL)
	if err = httpSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
