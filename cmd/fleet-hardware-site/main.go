package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/siteapi"
)

const shutdownTimeout = 10 * time.Second

// fleet-hardware-site is a site of real servers that the coordinator reaches
// over the site API, as it reaches the simulator site. It commissions each
// enrolled running host over SSH and its BMC, through the site framework's
// fenced journal. It suits a small site or a development environment: one
// process, one store, and the enrollment and credentials its operator mounts.
func main() {
	var address, stateDir, tokenPath, configPath, credentialDir, keyPath string
	flag.StringVar(&address, "listen-address", "127.0.0.1:8091", "site API listen address")
	flag.StringVar(&stateDir, "state-dir", "/var/lib/fleet/site", "the site store's owner-only directory")
	flag.StringVar(&tokenPath, "runtime-token-file", "", "required file containing the site API bearer token")
	flag.StringVar(&configPath, "config", "", "required JSON enrollment of the servers this site commissions")
	flag.StringVar(&credentialDir, "bmc-credential-dir", "", "required directory of BMC credential files, three per Device name")
	flag.StringVar(&keyPath, "ssh-key-file", "", "required file containing the site's SSH private key")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	fail := func(what string, err error) {
		logger.Error(what, "error", err)
		os.Exit(1)
	}
	if tokenPath == "" || credentialDir == "" || keyPath == "" {
		fail("check flags", errors.New("the token file, BMC credential directory and SSH key file are required"))
	}
	config, err := readConfig(configPath)
	if err != nil {
		fail("load enrollment", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		fail("create the site store", err)
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		fail("restrict the site store", err)
	}
	store, err := site.OpenStore(stateDir, nil)
	if err != nil {
		fail("open the site store", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	results := site.NewResults(store)
	runner := config.runner(store, results, credentialDir, keyPath)
	dispatcher := &siteapi.Dispatcher{Runner: runner, Context: ctx, Logger: logger}
	// The site installs nothing yet, so it declares no delivery method.
	server := &http.Server{
		Addr:              address,
		Handler:           siteapi.Handler(dispatcher, store, results, []custody.OfferedMethod{}, func() (string, error) { return readSecret(tokenPath) }),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	errCh := make(chan error, 1)
	go func() {
		logger.Info("hardware site listening", "address", address, "site", config.Site, "devices", len(config.Devices))
		errCh <- server.ListenAndServe()
	}()
	failed := false
	select {
	case <-ctx.Done():
		logger.Info("shutting down the hardware site")
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("hardware site server failed", "error", err)
			failed = true
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		logger.Error("shut down the hardware site", "error", err)
		failed = true
	}
	// A worker stopped by shutdown stores no result. Its journal keeps what
	// it sent, so the next process never sends it again.
	dispatcher.Wait()
	if failed {
		os.Exit(1)
	}
}
