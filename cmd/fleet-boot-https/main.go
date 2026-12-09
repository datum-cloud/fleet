// fleet-boot-https serves one pinned UEFI loader to firmware over HTTPS on
// an IP-literal boot address, and its delivery records to the site worker
// over an authenticated listener. When its image carries an installer it
// also serves the install windows the worker opens, and with a burn-in image
// its burn-in windows too. It takes the loader's, the installer's and the
// burn-in image's digests from the files it serves and names them in its
// serving event. -loader-digest, -installer-digest and -burnin-digest are
// optional assertions: it refuses to start when one names another digest.
// It has no HTTP listener and refuses to start unless the installer and
// burn-in files match their SHA256SUMS and the serving certificate chains
// to the root built into the loader. It takes no source address list: the loader is public, each
// install window pins itself to the source that fetches the window's loader
// URL, which carries a boot secret only the worker, the BMC and this
// endpoint hold, and the evidence and window routes are guarded by the
// bearer token. The pin needs the client's real source address, so nothing
// in front of the boot port may rewrite it. Told to stop, it refuses new
// windows and serves the live ones until they end, for at most
// -drain-timeout: its windows are in memory and end with the process.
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
	"path/filepath"
	"regexp"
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
	installerDirSet, burnInDirSet                                                           bool
	maxWindows                                                                              int
	healthEvery, drainTimeout, drainSettle                                                  time.Duration
	// fromEnv names, per flag, the environment variable its value came from.
	fromEnv map[string]string
}

// envSettings are the settings an environment sets by name: each variable
// is its flag's default. An unset or empty variable leaves the flag's own
// default, and a flag on the command line wins over its variable.
var envSettings = []struct{ flag, env string }{
	{"boot-address", "FLEET_BOOT_ADDRESS"},
	{"max-windows", "FLEET_BOOT_MAX_WINDOWS"},
	{"installer-dir", "FLEET_BOOT_INSTALLER_DIR"},
	{"burnin-dir", "FLEET_BOOT_BURNIN_DIR"},
	{"loader-digest", "FLEET_BOOT_LOADER_DIGEST"},
	{"installer-digest", "FLEET_BOOT_INSTALLER_DIGEST"},
	{"burnin-digest", "FLEET_BOOT_BURNIN_DIGEST"},
}

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// setting is how an error names a setting: its variable when the value
// came from the environment, and its flag otherwise.
func (c config) setting(name string) string {
	if env, ok := c.fromEnv[name]; ok {
		return env
	}
	return "-" + name
}

func parseFlags(args []string, getenv func(string) string) (config, error) {
	c := config{fromEnv: map[string]string{}}
	fs := flag.NewFlagSet("fleet-boot-https", flag.ContinueOnError)
	fs.StringVar(&c.loader, "loader", "/boot/ipxe.efi", "the loader file")
	fs.StringVar(&c.digest, "loader-digest", "", "asserts the loader's digest, sha256:<hex>: the endpoint refuses to start on another")
	fs.StringVar(&c.root, "root", "/boot/root.pem", "the PEM root built into the loader")
	fs.StringVar(&c.address, "boot-address", "", "the IPv4 address firmware is armed with")
	fs.StringVar(&c.cert, "tls-cert", "/run/boot-tls/tls.crt", "serving certificate")
	fs.StringVar(&c.key, "tls-key", "/run/boot-tls/tls.key", "serving key")
	fs.StringVar(&c.listen, "listen", ":8443", "boot listener")
	fs.StringVar(&c.evidenceListen, "evidence-listen", ":9443", "evidence listener")
	fs.StringVar(&c.tokenFile, "evidence-token-file", "/run/boot-evidence/token", "evidence bearer token file")
	fs.StringVar(&c.healthFile, "health-file", "/run/health/state", "where the serving certificate's health is written for the probe")
	fs.StringVar(&c.installerDir, "installer-dir", "/boot/installer", "the directory holding the installer's vmlinuz, installer.cpio.gz and SHA256SUMS; installs are off when the default is absent, or when this is empty")
	fs.StringVar(&c.installerDigest, "installer-digest", "", "asserts the installer SHA256SUMS's digest, sha256:<hex>: the endpoint refuses to start on another")
	fs.StringVar(&c.burnInDir, "burnin-dir", "/boot/burnin", "the directory holding the burn-in image's vmlinuz, burnin.cpio.gz and SHA256SUMS; burn-in windows are refused when the default is absent, or when this is empty")
	fs.StringVar(&c.burnInDigest, "burnin-digest", "", "asserts the burn-in SHA256SUMS's digest, sha256:<hex>: the endpoint refuses to start on another")
	fs.IntVar(&c.maxWindows, "max-windows", httpsboot.DefaultMaxWindows, "the most windows, install and burn-in together, open at once")
	fs.DurationVar(&c.healthEvery, "health-interval", 10*time.Second, "how often the serving certificate is re-checked")
	fs.DurationVar(&c.drainTimeout, "drain-timeout", httpsboot.DefaultDrainTimeout, "the longest a stopping endpoint waits for its live windows to end; the Pod's termination grace period must cover it")
	fs.DurationVar(&c.drainSettle, "drain-settle", httpsboot.DefaultDrainSettle, "how long a stopping endpoint keeps answering after its last window ended")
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
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	for _, setting := range envSettings {
		value := getenv(setting.env)
		if explicit[setting.flag] || value == "" {
			continue
		}
		if err := fs.Set(setting.flag, value); err != nil {
			return c, fmt.Errorf("%s must be a whole number, not %q", setting.env, value)
		}
		c.fromEnv[setting.flag] = setting.env
	}
	// A directory named by a flag or a variable must hold its image.
	_, installerFromEnv := c.fromEnv["installer-dir"]
	_, burnInFromEnv := c.fromEnv["burnin-dir"]
	c.installerDirSet, c.burnInDirSet = explicit["installer-dir"] || installerFromEnv, explicit["burnin-dir"] || burnInFromEnv
	if c.maxWindows < 1 || c.maxWindows > httpsboot.MaxWindowsLimit {
		return c, fmt.Errorf("%s must be 1 to %d", c.setting("max-windows"), httpsboot.MaxWindowsLimit)
	}
	if c.drainTimeout <= 0 || c.drainSettle < 0 || c.drainSettle > c.drainTimeout {
		return c, errors.New("-drain-timeout must be positive and -drain-settle between zero and it")
	}
	for name, digest := range map[string]string{"loader-digest": c.digest, "installer-digest": c.installerDigest, "burnin-digest": c.burnInDigest} {
		if digest != "" && !sha256Digest.MatchString(digest) {
			return c, errors.New(c.setting(name) + " must be sha256:<64 lowercase hex>")
		}
	}
	return c, nil
}

func run(args []string, stdout io.Writer) error {
	c, err := parseFlags(args, os.Getenv)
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
		return errors.New(c.setting("boot-address") + " must be an IPv4 address")
	}
	content, err := readContent(c)
	if err != nil {
		return err
	}
	loader, loaderDigest, installer, burnIn := content.loader, content.loaderDigest, content.installer, content.burnIn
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
	switch {
	case installer != nil:
		options = append(options, httpsboot.WithInstalls(httpsboot.InstallOptions{BootAddress: address, RootPEM: root, Installer: installer, BurnIn: burnIn, MaxWindows: c.maxWindows,
			Event: func(event map[string]string) { encoder.Encode(event) }}))
	case c.maxWindows != httpsboot.DefaultMaxWindows:
		return errors.New(c.setting("max-windows") + " needs an installer")
	}
	server, err := httpsboot.NewServer(loader, loaderDigest, nil, func(d httpsboot.Delivery) { encoder.Encode(d) }, options...)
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
	serving := map[string]string{"event": "serving", "loaderSHA256": loaderDigest, "rootSHA256": fingerprint, "bootAddress": address.String(), "instance": server.Instance(), "notAfter": health.NotAfter.UTC().Format(time.RFC3339)}
	if installer != nil {
		serving["installerSHA256SUMS"] = installer.Digest
		serving["maxWindows"] = strconv.Itoa(c.maxWindows)
	}
	if burnIn != nil {
		serving["burnInSHA256SUMS"] = burnIn.Digest
	}
	encoder.Encode(serving)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// The watch outlives the signal: a draining endpoint still serves, so it
	// still re-checks its certificate and still writes its health.
	watching, stopWatching := context.WithCancel(context.Background())
	defer stopWatching()
	errs := make(chan error, 3)
	go func() { errs <- boot.Serve(tls.NewListener(bootListener, httpsboot.BootTLSConfig(reloader))) }()
	go func() { errs <- ev.Serve(tls.NewListener(evidenceListener, httpsboot.EvidenceTLSConfig(reloader))) }()
	go func() { errs <- watch(watching, reloader, c.healthFile, c.healthEvery) }()
	select {
	case <-ctx.Done():
		// A second signal stops the process at once.
		cancel()
		err = drain(server, c.drainTimeout, c.drainSettle, time.Second, errs, func(event map[string]string) { encoder.Encode(event) })
	case err = <-errs:
	}
	stopWatching()
	shutdown, stop := context.WithTimeout(context.Background(), shutdownTimeout)
	defer stop()
	boot.Shutdown(shutdown)
	ev.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// shutdownTimeout is how long requests in flight get once the endpoint has
// drained or given up.
const shutdownTimeout = 10 * time.Second

// drainer is the part of httpsboot.Server a stopping endpoint uses.
type drainer interface {
	StartDrain()
	LiveWindows() int
	Drain(ctx context.Context, interval, settle time.Duration) int
}

// drain is what the endpoint does when it is told to stop. A new process
// would hold none of this one's windows, so every install and burn-in in
// flight would fail. It refuses new windows, keeps serving the live ones
// until the last has ended and settle has passed, and gives up after timeout
// with windows still live. It returns early with the error of a listener or
// of the certificate watch that stopped.
// errDrainTimeout ends a drain that gave up. The process exits non-zero
// then, so an exit that abandoned live windows is told from a clean one.
var errDrainTimeout = errors.New("the drain ran out before the endpoint's windows ended")

func drain(server drainer, timeout, settle, interval time.Duration, errs <-chan error, event func(map[string]string)) error {
	server.StartDrain()
	event(map[string]string{"event": "draining", "liveWindows": strconv.Itoa(server.LiveWindows()), "timeout": timeout.String()})
	ctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	drained := make(chan int, 1)
	go func() { drained <- server.Drain(ctx, interval, settle) }()
	select {
	case live := <-drained:
		if live > 0 {
			event(map[string]string{"event": "drain-timeout", "liveWindows": strconv.Itoa(live)})
			return fmt.Errorf("%w with %d still live", errDrainTimeout, live)
		}
		event(map[string]string{"event": "drained"})
		return nil
	case err := <-errs:
		return err
	}
}

// content is what the endpoint serves and the digests it derived from it.
type content struct {
	loader            []byte
	loaderDigest      string
	installer, burnIn *httpsboot.Installer
}

// readContent reads the loader and the images, derives their digests and
// refuses a digest flag that asserts another.
func readContent(c config) (content, error) {
	loader, err := os.ReadFile(c.loader)
	if err != nil {
		return content{}, errors.New("the loader is unreadable")
	}
	served := content{loader: loader, loaderDigest: httpsboot.Digest(loader)}
	if c.digest != "" && c.digest != served.loaderDigest {
		return content{}, errors.New("the loader does not have the digest " + c.setting("loader-digest") + " asserts")
	}
	if served.installer, err = loadImage(c, "installer", c.installerDir, c.installerDigest, c.installerDirSet, httpsboot.LoadInstaller); err != nil {
		return content{}, err
	}
	if served.burnIn, err = loadImage(c, "burnin", c.burnInDir, c.burnInDigest, c.burnInDirSet, httpsboot.LoadBurnIn); err != nil {
		return content{}, err
	}
	if served.burnIn != nil && served.installer == nil {
		return content{}, errors.New("a burn-in image needs an installer: the endpoint serves burn-in windows only beside install windows")
	}
	return served, nil
}

// loadImage loads the installer or the burn-in image from dir, or returns
// nil when the endpoint does not serve it: dir is empty, or it is the
// default, was not named and does not exist. A directory that was named, or
// whose digest is asserted, must hold the image.
func loadImage(c config, name, dir, assert string, named bool, load func(dir, wantDigest string) (*httpsboot.Installer, error)) (*httpsboot.Installer, error) {
	if dir == "" {
		if assert != "" {
			return nil, errors.New(c.setting(name+"-digest") + " needs " + c.setting(name+"-dir"))
		}
		return nil, nil
	}
	if !named && assert == "" {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	setting := c.setting(name + "-dir")
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%s must be an absolute directory, not %q", setting, dir)
	}
	image, err := load(dir, assert)
	if err != nil {
		return nil, fmt.Errorf("%s names %s: %w", setting, dir, err)
	}
	return image, nil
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
