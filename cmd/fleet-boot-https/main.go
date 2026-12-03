// fleet-boot-https serves one pinned, non-installing UEFI loader to firmware
// over HTTPS on an IP-literal boot address, and its delivery records to the
// site worker over an authenticated in-cluster listener. It has no HTTP
// listener and refuses to start unless the loader has its pinned digest and
// the serving certificate chains to the root built into that loader.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/tls"

	"go.datum.net/fleet/internal/httpsboot"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-boot-https:", err)
		os.Exit(1)
	}
}

type config struct {
	loader, digest, root, address, allow, cert, key, listen, evidenceListen, tokenFile string
}

func parseFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("fleet-boot-https", flag.ContinueOnError)
	fs.StringVar(&c.loader, "loader", "/boot/ipxe.efi", "the loader file")
	fs.StringVar(&c.digest, "loader-digest", "", "the loader's pinned digest, sha256:<hex>")
	fs.StringVar(&c.root, "root", "/boot/root.pem", "the PEM root built into the loader")
	fs.StringVar(&c.address, "boot-address", "", "the IPv4 address firmware is armed with")
	fs.StringVar(&c.allow, "allow", "", "comma-separated IPv4 source addresses firmware connects from")
	fs.StringVar(&c.cert, "tls-cert", "/run/boot-tls/tls.crt", "serving certificate")
	fs.StringVar(&c.key, "tls-key", "/run/boot-tls/tls.key", "serving key")
	fs.StringVar(&c.listen, "listen", ":8443", "boot listener")
	fs.StringVar(&c.evidenceListen, "evidence-listen", ":9443", "evidence listener")
	fs.StringVar(&c.tokenFile, "evidence-token-file", "/run/boot-evidence/token", "evidence bearer token file")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() != 0 {
		return c, errors.New("unexpected arguments")
	}
	return c, nil
}

func run(args []string, stdout io.Writer) error {
	c, err := parseFlags(args)
	if err != nil {
		return err
	}
	if err := httpsboot.ListenerAddress(c.listen); err != nil {
		return err
	}
	if err := httpsboot.ListenerAddress(c.evidenceListen); err != nil {
		return err
	}
	address, err := netip.ParseAddr(c.address)
	if err != nil || !address.Is4() {
		return errors.New("-boot-address must be an IPv4 address")
	}
	var allowed []netip.Addr
	for _, value := range strings.Split(c.allow, ",") {
		addr, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil || !addr.Is4() {
			return errors.New("-allow must list IPv4 addresses")
		}
		allowed = append(allowed, addr)
	}
	loader, err := os.ReadFile(c.loader)
	if err != nil {
		return errors.New("the loader is unreadable")
	}
	root, err := os.ReadFile(c.root)
	if err != nil {
		return errors.New("the root is unreadable")
	}
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return errors.New("the evidence token is unreadable")
	}
	encoder := &lockedEncoder{encoder: json.NewEncoder(stdout)}
	server, err := httpsboot.NewServer(loader, c.digest, allowed, nil, func(d httpsboot.Delivery) { encoder.Encode(d) })
	if err != nil {
		return err
	}
	evidence, err := server.EvidenceHandler([]byte(strings.TrimSpace(string(token))))
	if err != nil {
		return err
	}
	reloader, err := httpsboot.NewReloader(c.cert, c.key, nil, func(chain [][]byte) error {
		return httpsboot.VerifyChain(chain, root, address, time.Now())
	})
	if err != nil {
		return err
	}
	fingerprint, err := httpsboot.RootFingerprint(root)
	if err != nil {
		return err
	}
	tlsErrors := log.New(eventWriter{encoder: encoder}, "", 0)
	noH2 := map[string]func(*http.Server, *tls.Conn, http.Handler){}
	boot := &http.Server{Handler: server.BootHandler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10, ErrorLog: tlsErrors, TLSNextProto: noH2}
	ev := &http.Server{Handler: evidence, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10, ErrorLog: tlsErrors, TLSNextProto: noH2}
	bootListener, err := net.Listen("tcp", c.listen)
	if err != nil {
		return err
	}
	evidenceListener, err := net.Listen("tcp", c.evidenceListen)
	if err != nil {
		bootListener.Close()
		return err
	}
	encoder.Encode(map[string]string{"event": "serving", "loaderSHA256": c.digest, "rootSHA256": fingerprint, "bootAddress": address.String(), "instance": server.Snapshot().Instance})
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	errs := make(chan error, 2)
	go func() { errs <- boot.Serve(tls.NewListener(bootListener, httpsboot.BootTLSConfig(reloader))) }()
	go func() { errs <- ev.Serve(tls.NewListener(evidenceListener, httpsboot.EvidenceTLSConfig(reloader))) }()
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	boot.Shutdown(shutdown)
	ev.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

type lockedEncoder struct {
	mu      sync.Mutex
	encoder *json.Encoder
}

func (l *lockedEncoder) Encode(v any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.encoder.Encode(v)
}

// eventWriter turns net/http's error log, mostly TLS handshake failures from
// firmware, into JSON events. Those lines carry addresses and TLS alerts,
// never request content.
type eventWriter struct{ encoder *lockedEncoder }

func (w eventWriter) Write(p []byte) (int, error) {
	w.encoder.Encode(map[string]string{"event": "server-error", "detail": strings.TrimSpace(string(p))})
	return len(p), nil
}
