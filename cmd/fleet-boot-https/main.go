// fleet-boot-https serves one pinned UEFI loader to firmware over HTTPS on
// an IP-literal boot address, and its delivery records to the site worker
// over an authenticated listener. With -installer-digest it also serves the
// install windows the worker opens, and with -burnin-digest its burn-in
// windows too. It has no HTTP listener and refuses to start unless the
// loader has its pinned digest, the installer and burn-in files match
// theirs, and the serving certificate chains to the root built into that
// loader. It takes no source address list: the loader is public, each
// install window pins itself to the source that fetches the window's loader
// URL, which carries a boot secret only the worker, the BMC and this
// endpoint hold, and the evidence and window routes are guarded by the
// bearer token. The pin needs the client's real source address, so nothing
// in front of the boot port may rewrite it.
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/tls"

	"go.datum.net/fleet/internal/httpsboot"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		if err := probe(os.Args[2:], time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "fleet-boot-https probe:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-boot-https:", err)
		os.Exit(1)
	}
}

type config struct {
	loader, digest, root, address, cert, key, listen, evidenceListen, tokenFile, healthFile string
	installerDir, installerDigest                                                           string
	burnInDir, burnInDigest                                                                 string
	maxWindows                                                                              int
	healthEvery                                                                             time.Duration
}

func parseFlags(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("fleet-boot-https", flag.ContinueOnError)
	fs.StringVar(&c.loader, "loader", "/boot/ipxe.efi", "the loader file")
	fs.StringVar(&c.digest, "loader-digest", "", "the loader's pinned digest, sha256:<hex>")
	fs.StringVar(&c.root, "root", "/boot/root.pem", "the PEM root built into the loader")
	fs.StringVar(&c.address, "boot-address", "", "the IPv4 address firmware is armed with")
	fs.StringVar(&c.cert, "tls-cert", "/run/boot-tls/tls.crt", "serving certificate")
	fs.StringVar(&c.key, "tls-key", "/run/boot-tls/tls.key", "serving key")
	fs.StringVar(&c.listen, "listen", ":8443", "boot listener")
	fs.StringVar(&c.evidenceListen, "evidence-listen", ":9443", "evidence listener")
	fs.StringVar(&c.tokenFile, "evidence-token-file", "/run/boot-evidence/token", "evidence bearer token file")
	fs.StringVar(&c.healthFile, "health-file", "/run/health/state", "where the serving certificate's health is written for the probe")
	fs.StringVar(&c.installerDir, "installer-dir", "/boot/installer", "the directory holding the installer's vmlinuz, installer.cpio.gz and SHA256SUMS")
	fs.StringVar(&c.installerDigest, "installer-digest", "", "the installer SHA256SUMS's pinned digest, sha256:<hex>; installs are off without it")
	fs.StringVar(&c.burnInDir, "burnin-dir", "/boot/burnin", "the directory holding the burn-in image's vmlinuz, burnin.cpio.gz and SHA256SUMS")
	fs.StringVar(&c.burnInDigest, "burnin-digest", "", "the burn-in SHA256SUMS's pinned digest, sha256:<hex>; burn-in windows are refused without it")
	fs.IntVar(&c.maxWindows, "max-windows", httpsboot.DefaultMaxWindows, "the most windows, install and burn-in together, open at once")
	fs.DurationVar(&c.healthEvery, "health-interval", 10*time.Second, "how often the serving certificate is re-checked")
	for _, removed := range []string{"allow", "evidence-allow"} {
		fs.Func(removed, "removed: the endpoint takes no source address list", func(string) error {
			return errors.New("the flag is removed: the endpoint takes no source address list")
		})
	}
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() != 0 {
		return c, errors.New("unexpected arguments")
	}
	var unpaired error
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "burnin-dir" && c.burnInDigest == "" {
			unpaired = errors.New("-burnin-dir needs -burnin-digest")
		}
	})
	if unpaired != nil {
		return c, unpaired
	}
	if c.burnInDigest != "" && c.installerDigest == "" {
		return c, errors.New("-burnin-digest needs -installer-digest")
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
	var options []httpsboot.Option
	if c.installerDigest != "" {
		installer, err := httpsboot.LoadInstaller(c.installerDir, c.installerDigest)
		if err != nil {
			return err
		}
		var burnIn *httpsboot.Installer
		if c.burnInDigest != "" {
			if burnIn, err = httpsboot.LoadBurnIn(c.burnInDir, c.burnInDigest); err != nil {
				return err
			}
		}
		options = append(options, httpsboot.WithInstalls(httpsboot.InstallOptions{BootAddress: address, RootPEM: root, Installer: installer, BurnIn: burnIn, MaxWindows: c.maxWindows,
			Event: func(event map[string]string) { encoder.Encode(event) }}))
	} else if c.maxWindows != httpsboot.DefaultMaxWindows {
		return errors.New("-max-windows needs -installer-digest")
	}
	server, err := httpsboot.NewServer(loader, c.digest, nil, func(d httpsboot.Delivery) { encoder.Encode(d) }, options...)
	if err != nil {
		return err
	}
	evidence, err := server.EvidenceHandler([]byte(strings.TrimSpace(string(token))))
	if err != nil {
		return err
	}
	public, err := server.PublicHandler(evidence)
	if err != nil {
		return err
	}
	if c.healthEvery <= 0 || c.healthEvery > time.Minute {
		return errors.New("-health-interval must be positive and at most a minute")
	}
	reloader, err := httpsboot.NewReloader(c.cert, c.key, nil, func(chain [][]byte, at time.Time) error {
		return httpsboot.VerifyChain(chain, root, address, at)
	}, func(event map[string]string) { encoder.Encode(event) })
	if err != nil {
		return err
	}
	health := reloader.Refresh()
	if err := writeHealth(c.healthFile, health, time.Now()); err != nil {
		return err
	}
	fingerprint, err := httpsboot.RootFingerprint(root)
	if err != nil {
		return err
	}
	tlsErrors := log.New(eventWriter{encoder: encoder}, "", 0)
	noH2 := map[string]func(*http.Server, *tls.Conn, http.Handler){}
	boot := &http.Server{Handler: public, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 120 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10, ErrorLog: tlsErrors, TLSNextProto: noH2}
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
	serving := map[string]string{"event": "serving", "loaderSHA256": c.digest, "rootSHA256": fingerprint, "bootAddress": address.String(), "instance": server.Instance(), "notAfter": health.NotAfter.UTC().Format(time.RFC3339)}
	if c.installerDigest != "" {
		serving["installerSHA256SUMS"] = c.installerDigest
		serving["maxWindows"] = strconv.Itoa(c.maxWindows)
	}
	if c.burnInDigest != "" {
		serving["burnInSHA256SUMS"] = c.burnInDigest
	}
	encoder.Encode(serving)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	errs := make(chan error, 3)
	go func() { errs <- boot.Serve(tls.NewListener(bootListener, httpsboot.BootTLSConfig(reloader))) }()
	go func() { errs <- ev.Serve(tls.NewListener(evidenceListener, httpsboot.EvidenceTLSConfig(reloader))) }()
	go func() { errs <- watch(ctx, reloader, c.healthFile, c.healthEvery) }()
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

// watch re-checks the serving pair and writes its health for the probe. A
// served pair that no longer verifies, such as one past its NotAfter, stops
// the process: the restart then refuses to start until a valid pair is
// mounted, which shows as a crash loop instead of a Ready pod that firmware
// cannot verify.
func watch(ctx context.Context, reloader *httpsboot.Reloader, file string, every time.Duration) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		health := reloader.Refresh()
		if err := writeHealth(file, health, time.Now()); err != nil {
			return err
		}
		if health.Invalid {
			return errors.New("the served certificate no longer verifies: " + health.Reason)
		}
	}
}

type healthRecord struct {
	httpsboot.Health
	At time.Time `json:"at"`
}

func writeHealth(file string, health httpsboot.Health, at time.Time) error {
	data, err := json.Marshal(healthRecord{Health: health, At: at.UTC()})
	if err != nil {
		return err
	}
	temporary := file + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return errors.New("the health file is not writable")
	}
	return os.Rename(temporary, file)
}

// probe is the container's readiness check. It reads the health file the
// server writes and opens no connection, so routine probes add no TLS
// handshake to the logs and expose nothing on the network.
func probe(args []string, now time.Time) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	file := fs.String("health-file", "/run/health/state", "the server's health file")
	maxAge := fs.Duration("max-age", 30*time.Second, "how old the health may be")
	if err := fs.Parse(args); err != nil {
		return err
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return errors.New("no health recorded")
	}
	var record healthRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return errors.New("the health file is unreadable")
	}
	switch {
	case now.Sub(record.At) > *maxAge || record.At.After(now.Add(time.Minute)):
		return errors.New("the health is stale")
	case !record.Ready:
		return errors.New("not ready: " + record.Reason)
	}
	return nil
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
