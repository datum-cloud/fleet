// fleet-bmc-relay pairs site gateways with BMC session connectors. Sites
// connect outbound and hold a route open; a connector asks for the route and
// the relay splices the two. The stream between them is end-to-end
// encrypted, so the relay cannot read Redfish traffic and holds no BMC
// credential. Routes live in memory: run one replica.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/bmcsession/relay"
)

func main() {
	var (
		listen          = flag.String("listen", ":7443", "address of the relay's TLS listener")
		certFile        = flag.String("tls-cert", "/etc/fleet/bmc-relay/tls/tls.crt", "PEM certificate of the relay's TLS listener, reloaded when it changes")
		keyFile         = flag.String("tls-key", "/etc/fleet/bmc-relay/tls/tls.key", "PEM key of the relay's TLS listener, reloaded when it changes")
		tokensDir       = flag.String("site-tokens", "/etc/fleet/bmc-relay/site-tokens", "directory with one file per site, named for the site, holding its registration token")
		maxRoutes       = flag.Int("max-routes", relay.DefaultMaxRoutes, "most routes held at once")
		maxRoutesSite   = flag.Int("max-routes-per-site", relay.DefaultMaxRoutesPerSite, "most routes one site holds at once")
		maxConns        = flag.Int("max-connections", relay.DefaultMaxConns, "most open connections")
		prefaceTimeout  = flag.Duration("preface-timeout", relay.DefaultPrefaceTimeout, "time a connection has to complete TLS and send its preface")
		shutdownTimeout = flag.Duration("shutdown-timeout", 30*time.Second, "time spliced streams have to end after a stop signal")
	)
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*listen, *certFile, *keyFile, *tokensDir, *shutdownTimeout, &relay.Server{
		Tokens:           relay.DirTokens(*tokensDir),
		MaxRoutes:        *maxRoutes,
		MaxRoutesPerSite: *maxRoutesSite,
		MaxConns:         *maxConns,
		PrefaceTimeout:   *prefaceTimeout,
		Logger:           logger,
	}, logger); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-bmc-relay:", err)
		os.Exit(1)
	}
}

func run(listen, certFile, keyFile, tokensDir string, shutdownTimeout time.Duration, server *relay.Server, logger *slog.Logger) error {
	if info, err := os.Stat(tokensDir); err != nil || !info.IsDir() {
		return fmt.Errorf("site token directory %s is not readable", tokensDir)
	}
	certs := &relay.CertificateFiles{Cert: certFile, Key: keyFile}
	if err := certs.Load(); err != nil {
		return fmt.Errorf("load the TLS certificate: %w", err)
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- server.Serve(tls.NewListener(l, relay.ServerTLS(certs.GetCertificate))) }()
	logger.Info("relay listening", "address", l.Addr().String())
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	logger.Info("relay stopping", "timeout", shutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if err := <-served; !errors.Is(err, relay.ErrServerClosed) {
		return err
	}
	return nil
}
