// fleet-boot-https serves one pinned UEFI loader to firmware over HTTPS on
// an IP-literal boot address, and its delivery records to the site worker
// over an authenticated listener. When its image carries an installer it
// also serves the install windows the worker opens, and with a burn-in image
// its burn-in windows too. It takes the loader's, the installer's and the
// burn-in image's digests from the files it serves and names them in its
// serving event. Its image also carries the boot files of the generations
// before its own, under -previous-dir in directories named by their digest.
// It verifies each against that name at start, serves a window the loader
// and the image whose digests the window's open named, from whichever
// generation holds them, and answers 503 for one it does not hold. -loader-digest, -installer-digest and -burnin-digest are
// optional assertions: it refuses to start when one names another digest.
// It has no HTTP listener and refuses to start unless the installer and
// burn-in files match their SHA256SUMS and the serving certificate chains
// to the root built into the loader. It takes no source address list: the loader is public, each
// install window pins itself to the source that fetches the window's loader
// URL, which carries a boot secret only the worker, the BMC and this
// endpoint hold, and the evidence and window routes are guarded by bearer
// tokens, each site's own or one that sites share. The pin needs the client's real source address, so nothing
// in front of the boot port may rewrite it.
//
// It keeps its windows in the Kubernetes API of the cluster it runs in, in
// the namespace -windows-namespace names, so several processes serve one
// boot address and any of them answers for any window. A process that has
// not loaded the windows, or cannot read the API for an answer that needs
// it, answers 503 and never that a window is missing. Told to stop, it
// turns unready, keeps serving for -shutdown-delay so that whatever still
// routes to it is answered, finishes the requests in flight and exits: the
// windows stay open and the other processes serve them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"crypto/tls"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	clusterconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/apistore"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		if err := probe(os.Args[2:], time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "fleet-boot-https probe:", err)
			os.Exit(1)
		}
		return
	}
	encoder := newEncoder(os.Stdout)
	// The process has one global logger, so it is set here and not by serve.
	ctrllog.SetLogger(encoder.logger())
	if err := run(os.Args[1:], encoder); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-boot-https:", err)
		os.Exit(1)
	}
}

type config struct {
	loader, digest, root, address, cert, key, listen, evidenceListen, tokenFile, healthFile string
	installerDir, installerDigest                                                           string
	burnInDir, burnInDigest                                                                 string
	previousDir                                                                             string
	installerDirSet, burnInDirSet, previousDirSet                                           bool
	maxWindows                                                                              int
	windowsNamespace                                                                        string
	imageBuckets                                                                            string
	freshPerSecond, freshBurst, probePerSecond, probeBurst                                  int
	workerPerSecond, workerBurst                                                            int
	healthEvery, shutdownDelay, shutdownTimeout, apiTimeout, loadTimeout                    time.Duration
	siteTokensFile                                                                          string
	bind                                                                                    func(network, address string) (net.Listener, error)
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
	{"previous-dir", "FLEET_BOOT_PREVIOUS_DIR"},
	{"loader-digest", "FLEET_BOOT_LOADER_DIGEST"},
	{"installer-digest", "FLEET_BOOT_INSTALLER_DIGEST"},
	{"burnin-digest", "FLEET_BOOT_BURNIN_DIGEST"},
	{"windows-namespace", "FLEET_BOOT_WINDOWS_NAMESPACE"},
	{"image-buckets", "FLEET_BOOT_IMAGE_BUCKETS"},
	{"fresh-reads-per-second", "FLEET_BOOT_FRESH_READS_PER_SECOND"},
	{"fresh-reads-burst", "FLEET_BOOT_FRESH_READS_BURST"},
	{"probe-reads-per-second", "FLEET_BOOT_PROBE_READS_PER_SECOND"},
	{"probe-reads-burst", "FLEET_BOOT_PROBE_READS_BURST"},
	{"worker-reads-per-second", "FLEET_BOOT_WORKER_READS_PER_SECOND"},
	{"worker-reads-burst", "FLEET_BOOT_WORKER_READS_BURST"},
	{"api-timeout", "FLEET_BOOT_API_TIMEOUT"},
	{"load-timeout", "FLEET_BOOT_LOAD_TIMEOUT"},
	{"shutdown-delay", "FLEET_BOOT_SHUTDOWN_DELAY"},
	{"shutdown-timeout", "FLEET_BOOT_SHUTDOWN_TIMEOUT"},
}

const (
	// defaultWindowsNamespace is where the packaged component puts the
	// windows and their Secrets.
	defaultWindowsNamespace = "fleet-boot-windows"
	// The defaults of the three budgets of API reads that an answer of "no"
	// rests on. The first is for a boot-port request that is a window's own:
	// it names the window's boot secret or capability, or comes from the
	// address the window is pinned to. The second, smaller one is for every
	// other boot-port request. The third is for a request with the evidence
	// bearer token.
	defaultFreshPerSecond, defaultFreshBurst   = 10, 20
	defaultProbePerSecond, defaultProbeBurst   = 2, 4
	defaultWorkerPerSecond, defaultWorkerBurst = 10, 20
	maxReadsPerSecond                          = 1000
	// defaultAPITimeout bounds one request to the API server. It is well
	// under the loader's 10 second patience for the next script and the
	// listeners' write timeouts, so a request the API server never answers
	// is still answered 503 in time to be tried again.
	defaultAPITimeout = 3 * time.Second
	maxAPITimeout     = 30 * time.Second

	defaultLoadTimeout = 2 * time.Minute
	minLoadTimeout     = 10 * time.Second
	maxLoadTimeout     = 30 * time.Minute
	// defaultShutdownDelay is how long a stopping endpoint keeps serving. A
	// load balancer that sends to Pods directly may keep sending new
	// connections to a stopping Pod for about a minute after it turned
	// unready.
	defaultShutdownDelay = 75 * time.Second
	maxShutdownDelay     = 10 * time.Minute
	// defaultShutdownTimeout is how long the requests in flight then get: a
	// kernel or an initrd download on a slow link.
	defaultShutdownTimeout = 120 * time.Second
	maxShutdownTimeout     = 20 * time.Minute
)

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
	fs.StringVar(&c.tokenFile, "evidence-token-file", "/run/boot-evidence/token", "the file of the evidence bearer token that sites without a token of their own share; the shared token is refused when it is absent")
	fs.StringVar(&c.siteTokensFile, "site-tokens-file", "/run/boot-evidence/sites", "the file of the sites' own evidence bearer tokens, one \"<site> <token>\" on each line; no site has one when it is absent")
	fs.StringVar(&c.healthFile, "health-file", "/run/health/state", "where the serving certificate's health is written for the probe")
	fs.StringVar(&c.installerDir, "installer-dir", "/boot/installer", "the directory holding the installer's vmlinuz, installer.cpio.gz and SHA256SUMS; installs are off when the default is absent, or when this is empty")
	fs.StringVar(&c.installerDigest, "installer-digest", "", "asserts the installer SHA256SUMS's digest, sha256:<hex>: the endpoint refuses to start on another")
	fs.StringVar(&c.burnInDir, "burnin-dir", "/boot/burnin", "the directory holding the burn-in image's vmlinuz, burnin.cpio.gz and SHA256SUMS; burn-in windows are refused when the default is absent, or when this is empty")
	fs.StringVar(&c.burnInDigest, "burnin-digest", "", "asserts the burn-in SHA256SUMS's digest, sha256:<hex>: the endpoint refuses to start on another")
	fs.StringVar(&c.previousDir, "previous-dir", "/boot/previous", "the directory holding the boot files of earlier generations as loader/<hex>/ipxe.efi, installer/<hex>/ and burnin/<hex>/, each named by the hex of its digest; none are held when the default is absent, or when this is empty")
	fs.IntVar(&c.maxWindows, "max-windows", httpsboot.DefaultMaxWindows, "the most windows, install and burn-in together, open at once")
	fs.DurationVar(&c.healthEvery, "health-interval", 10*time.Second, "how often the serving certificate is re-checked and the evidence tokens are read again")
	fs.StringVar(&c.windowsNamespace, "windows-namespace", defaultWindowsNamespace, "the namespace, in the cluster the endpoint runs in, that holds the windows and their Secrets and nothing else")
	fs.StringVar(&c.imageBuckets, "image-buckets", "", "comma-separated Cloud Storage buckets the endpoint reads private OS images from, with the credentials of the GKE metadata server; empty refuses every window whose image is gs://")
	fs.IntVar(&c.freshPerSecond, "fresh-reads-per-second", defaultFreshPerSecond, "the most reads of the API a second that a refusal to a window's own server may rest on: a request that names the window's boot secret or capability, or comes from the address the window is pinned to")
	fs.IntVar(&c.freshBurst, "fresh-reads-burst", defaultFreshBurst, "the most such reads at once after a pause")
	fs.IntVar(&c.probePerSecond, "probe-reads-per-second", defaultProbePerSecond, "the most reads of the API a second made for every other request to the boot port")
	fs.IntVar(&c.probeBurst, "probe-reads-burst", defaultProbeBurst, "the most such reads at once after a pause")
	fs.IntVar(&c.workerPerSecond, "worker-reads-per-second", defaultWorkerPerSecond, "the most reads of the API a second made for a request with the evidence bearer token")
	fs.IntVar(&c.workerBurst, "worker-reads-burst", defaultWorkerBurst, "the most such reads at once after a pause")
	fs.DurationVar(&c.apiTimeout, "api-timeout", defaultAPITimeout, "how long one request to the API server may take before the endpoint answers 503")
	fs.DurationVar(&c.loadTimeout, "load-timeout", defaultLoadTimeout, "the longest one try at loading every window from the API server may take; the first try gets 10 seconds, and each that runs out of time doubles the next one's up to this")
	fs.DurationVar(&c.shutdownDelay, "shutdown-delay", defaultShutdownDelay, "how long a stopping endpoint, already unready, keeps accepting and serving requests, so whatever still routes to it is answered")
	fs.DurationVar(&c.shutdownTimeout, "shutdown-timeout", defaultShutdownTimeout, "how long the requests in flight get to finish after that; the Pod's termination grace period must cover both")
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
			what := "a whole number"
			if _, duration := fs.Lookup(setting.flag).Value.(flag.Getter).Get().(time.Duration); duration {
				what = "a duration such as 90s"
			}
			return c, fmt.Errorf("%s must be %s, not %q", setting.env, what, value)
		}
		c.fromEnv[setting.flag] = setting.env
	}
	// A directory named by a flag or a variable must hold its image.
	_, installerFromEnv := c.fromEnv["installer-dir"]
	_, burnInFromEnv := c.fromEnv["burnin-dir"]
	_, previousFromEnv := c.fromEnv["previous-dir"]
	c.installerDirSet, c.burnInDirSet, c.previousDirSet = explicit["installer-dir"] || installerFromEnv, explicit["burnin-dir"] || burnInFromEnv, explicit["previous-dir"] || previousFromEnv
	if c.maxWindows < 1 || c.maxWindows > httpsboot.MaxWindowsLimit {
		return c, fmt.Errorf("%s must be 1 to %d", c.setting("max-windows"), httpsboot.MaxWindowsLimit)
	}
	if problems := validation.IsDNS1123Label(c.windowsNamespace); len(problems) != 0 {
		return c, errors.New(c.setting("windows-namespace") + " must be a namespace name")
	}
	for name, value := range map[string]int{"fresh-reads-per-second": c.freshPerSecond, "fresh-reads-burst": c.freshBurst, "probe-reads-per-second": c.probePerSecond, "probe-reads-burst": c.probeBurst,
		"worker-reads-per-second": c.workerPerSecond, "worker-reads-burst": c.workerBurst} {
		if value < 1 || value > maxReadsPerSecond {
			return c, fmt.Errorf("%s must be 1 to %d", c.setting(name), maxReadsPerSecond)
		}
	}
	if c.apiTimeout <= 0 || c.apiTimeout > maxAPITimeout {
		return c, fmt.Errorf("%s must be positive and at most %s", c.setting("api-timeout"), maxAPITimeout)
	}
	if c.loadTimeout < minLoadTimeout || c.loadTimeout > maxLoadTimeout {
		return c, fmt.Errorf("%s must be %s to %s", c.setting("load-timeout"), minLoadTimeout, maxLoadTimeout)
	}
	if c.shutdownDelay < 0 || c.shutdownDelay > maxShutdownDelay {
		return c, fmt.Errorf("%s must be zero to %s", c.setting("shutdown-delay"), maxShutdownDelay)
	}
	if c.shutdownTimeout <= 0 || c.shutdownTimeout > maxShutdownTimeout {
		return c, fmt.Errorf("%s must be positive and at most %s", c.setting("shutdown-timeout"), maxShutdownTimeout)
	}
	if _, err := c.buckets(); err != nil {
		return c, err
	}
	for name, digest := range map[string]string{"loader-digest": c.digest, "installer-digest": c.installerDigest, "burnin-digest": c.burnInDigest} {
		if digest != "" && !sha256Digest.MatchString(digest) {
			return c, errors.New(c.setting(name) + " must be sha256:<64 lowercase hex>")
		}
	}
	return c, nil
}

func (c config) storeOptions() apistore.Options {
	return apistore.Options{Namespace: c.windowsNamespace,
		FreshPerSecond: float32(c.freshPerSecond), FreshBurst: c.freshBurst, ProbePerSecond: float32(c.probePerSecond), ProbeBurst: c.probeBurst,
		WorkerPerSecond: float32(c.workerPerSecond), WorkerBurst: c.workerBurst, Timeout: c.apiTimeout, MaxLoadTimeout: c.loadTimeout}
}

func (c config) buckets() ([]string, error) {
	if c.imageBuckets == "" {
		return nil, nil
	}
	var buckets []string
	for bucket := range strings.SplitSeq(c.imageBuckets, ",") {
		if _, _, ok := httpsboot.ParseStoreImage(httpsboot.ImageStoreScheme + bucket + "/image"); !ok || slices.Contains(buckets, bucket) {
			return nil, errors.New(c.setting("image-buckets") + " must be distinct comma-separated bucket names of [a-z0-9._-], 3 to 63 characters each")
		}
		buckets = append(buckets, bucket)
	}
	return buckets, nil
}

func run(args []string, encoder *lockedEncoder) error {
	c, err := parseFlags(args, os.Getenv)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// A second signal stops the process at once.
	context.AfterFunc(ctx, cancel)
	return serve(ctx, c, clusterconfig.GetConfig, encoder)
}

// serve runs the endpoint until ctx ends or a listener, the certificate
// watch or the window store fails. cluster returns the access to the API the
// windows are kept in; it is asked only when the endpoint serves windows.
func serve(ctx context.Context, c config, cluster func() (*rest.Config, error), encoder *lockedEncoder) error {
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
	if installer == nil && c.maxWindows != httpsboot.DefaultMaxWindows {
		return errors.New(c.setting("max-windows") + " needs an installer")
	}
	buckets, err := c.buckets()
	if err != nil {
		return err
	}
	if installer == nil && len(buckets) != 0 {
		return errors.New(c.setting("image-buckets") + " needs an installer")
	}
	var images httpsboot.ImageStore
	if len(buckets) != 0 {
		images = httpsboot.NewGCSImages(buckets)
	}
	root, err := os.ReadFile(c.root)
	if err != nil {
		return errors.New("the root is unreadable")
	}
	event := func(event map[string]string) { encoder.Encode(event) }
	tokens, err := httpsboot.NewEvidenceTokens(c.tokenFile, c.siteTokensFile, event)
	if err != nil {
		return err
	}
	if c.healthEvery <= 0 || c.healthEvery > time.Minute {
		return errors.New("-health-interval must be positive and at most a minute")
	}
	reloader, err := httpsboot.NewReloader(c.cert, c.key, nil, func(chain [][]byte, at time.Time) error {
		return httpsboot.VerifyChain(chain, root, address, at)
	}, event)
	if err != nil {
		return err
	}
	// The pair and the health file are checked before the endpoint asks for
	// its access to the API. An endpoint that serves no windows has none to
	// load.
	state := &health{file: c.healthFile, synced: installer == nil}
	certificate, err := state.certificate(reloader.Refresh())
	if err != nil {
		return err
	}
	var options []httpsboot.Option
	var store *apistore.Store
	if installer != nil {
		access, err := cluster()
		if err != nil {
			return fmt.Errorf("the endpoint keeps its windows in the API of the cluster it runs in, and has no access to one: %w", err)
		}
		// What the store cannot answer a caller with goes to the same stream
		// as the endpoint's events.
		storeOptions := c.storeOptions()
		storeOptions.Log = encoder.logger().WithName("boot-window-store")
		store, err = apistore.New(access, storeOptions)
		if err != nil {
			return err
		}
		options = append(options, httpsboot.WithInstalls(httpsboot.InstallOptions{BootAddress: address, RootPEM: root, Installer: installer, BurnIn: burnIn,
			EarlierInstallers: content.earlierInstallers, EarlierBurnIns: content.earlierBurnIns, MaxWindows: c.maxWindows, Store: store, Images: images, Event: event}))
	}
	options = append(options, httpsboot.WithEarlierLoaders(content.earlierLoaders...))
	server, err := httpsboot.NewServer(loader, loaderDigest, nil, func(d httpsboot.Delivery) { encoder.Encode(d) }, options...)
	if err != nil {
		return err
	}
	evidence := server.SiteEvidenceHandler(tokens)
	public, err := server.PublicHandler(evidence)
	if err != nil {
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
	if c.bind == nil {
		c.bind = net.Listen
	}
	bootListener, err := c.bind("tcp", c.listen)
	if err != nil {
		return err
	}
	evidenceListener, err := c.bind("tcp", c.evidenceListen)
	if err != nil {
		bootListener.Close()
		return err
	}
	// The serving event names what the endpoint serves as its own, and
	// every digest it holds, its own first: a window is served any of them.
	held := func(images []*httpsboot.Installer) string {
		digests := make([]string, len(images))
		for i, image := range images {
			digests[i] = image.Digest
		}
		return strings.Join(digests, ",")
	}
	serving := map[string]string{"event": "serving", "loaderSHA256": loaderDigest, "loadersHeld": strings.Join(server.LoaderDigests(), ","), "rootSHA256": fingerprint, "bootAddress": address.String(), "instance": server.Instance(), "notAfter": certificate.NotAfter.UTC().Format(time.RFC3339)}
	maps.Copy(serving, tokens.Describe())
	if installer != nil {
		serving["installerSHA256SUMS"] = installer.Digest
		serving["installersHeld"] = held(append([]*httpsboot.Installer{installer}, content.earlierInstallers...))
		serving["maxWindows"] = strconv.Itoa(c.maxWindows)
		serving["windowsNamespace"] = c.windowsNamespace
	}
	if burnIn != nil {
		serving["burnInSHA256SUMS"] = burnIn.Digest
		serving["burnInsHeld"] = held(append([]*httpsboot.Installer{burnIn}, content.earlierBurnIns...))
	}
	encoder.Encode(serving)
	// The watch and the store outlive the signal: a stopping endpoint still
	// answers the requests in flight, so it still re-checks its certificate
	// and still reads and writes its windows.
	running, stop := context.WithCancel(context.Background())
	defer stop()
	errs := make(chan error, 4)
	go func() { errs <- boot.Serve(tls.NewListener(bootListener, httpsboot.BootTLSConfig(reloader))) }()
	go func() { errs <- ev.Serve(tls.NewListener(evidenceListener, httpsboot.EvidenceTLSConfig(reloader))) }()
	go func() { errs <- watch(running, reloader, state, c.healthEvery) }()
	go watchTokens(running, tokens, c.healthEvery)
	if store != nil {
		go func() {
			if err := store.Start(running); err != nil {
				errs <- fmt.Errorf("the window store stopped: %w", err)
			}
		}()
		// The listeners answer from the start, 503 for every window route.
		// The probe turns ready when the windows are loaded.
		go func() {
			if !store.WaitForSync(running) {
				return
			}
			if err := state.loaded(); err != nil {
				errs <- err
				return
			}
			event(map[string]string{"event": "windows-loaded", "windowsNamespace": c.windowsNamespace})
		}()
	}
	select {
	case <-ctx.Done():
		err = stopping(state, c.shutdownDelay, c.shutdownTimeout, errs, event)
	case err = <-errs:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), c.shutdownTimeout)
	defer cancel()
	cut := errors.Join(boot.Shutdown(shutdown), ev.Shutdown(shutdown))
	if cut != nil {
		// Requests still in flight after the timeout are cut: the server and
		// the worker ask another process again.
		boot.Close()
		ev.Close()
		event(map[string]string{"event": "requests-cut", "after": c.shutdownTimeout.String()})
	}
	stop()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// stopping is what the endpoint does when it is told to stop. It turns the
// probe unready and keeps accepting and serving for delay. Whatever routes
// to the endpoint takes a while to stop: a load balancer that sends to Pods
// directly keeps opening connections to a stopping Pod for about a minute
// after it turned unready, and a connection the endpoint refused in that
// time would be a server's request that failed. Serving them is safe: the
// windows are kept in the API, so a stopping process answers for them as
// any other does. It waits for no window: they stay open, and the other
// processes serve them. It returns early with the error of a listener, of
// the certificate watch or of the store that stopped.
func stopping(state *health, delay, timeout time.Duration, errs <-chan error, event func(map[string]string)) error {
	event(map[string]string{"event": "stopping", "delay": delay.String(), "timeout": timeout.String()})
	if err := state.stop(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case err := <-errs:
		return err
	}
}

// content is what the endpoint serves and the digests it derived from it:
// its own loader and images, and those of the earlier generations its image
// carries.
type content struct {
	loader            []byte
	loaderDigest      string
	installer, burnIn *httpsboot.Installer

	earlierLoaders                    [][]byte
	earlierInstallers, earlierBurnIns []*httpsboot.Installer
}

// The directories of -previous-dir, one per kind of boot file, and the
// loader's file name in its directory.
const (
	previousLoaders    = "loader"
	previousInstallers = "installer"
	previousBurnIns    = "burnin"
	previousLoaderFile = "ipxe.efi"
	// maxLoaderBytes bounds a loader read from an earlier generation.
	maxLoaderBytes = 16 << 20
)

var hexName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// readPrevious reads the boot files of the earlier generations into served.
// Every directory is named by the SHA-256 its files' digest is made of, and
// one whose files have another digest stops the endpoint: a window is served
// the bytes its digest names or nothing. A directory with the digest of what
// the endpoint already serves adds nothing. Earlier installers are read only
// when the endpoint serves installs, and earlier burn-in images only when it
// serves a burn-in image.
func readPrevious(c config, served *content) error {
	dir, setting := c.previousDir, c.setting("previous-dir")
	if dir == "" {
		return nil
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("%s must be an absolute directory, not %q", setting, dir)
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) && !c.previousDirSet {
		return nil
	} else if err != nil {
		return fmt.Errorf("%s names %s, which is unreadable", setting, dir)
	}
	// names lists the digest-named directories of one kind.
	names := func(kind string) ([]string, error) {
		entries, err := os.ReadDir(filepath.Join(dir, kind))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s names %s, whose %s directory is unreadable", setting, dir, kind)
		}
		var found []string
		for _, entry := range entries {
			if !entry.IsDir() || !hexName.MatchString(entry.Name()) {
				return nil, fmt.Errorf("%s names %s: %s/%s is not a directory named by a SHA-256", setting, dir, kind, entry.Name())
			}
			found = append(found, entry.Name())
		}
		return found, nil
	}
	loaders, err := names(previousLoaders)
	if err != nil {
		return err
	}
	for _, name := range loaders {
		file := filepath.Join(dir, previousLoaders, name, previousLoaderFile)
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxLoaderBytes {
			return fmt.Errorf("%s names %s: the loader %s is not a file of 1 to %d bytes", setting, dir, name, maxLoaderBytes)
		}
		loader, err := os.ReadFile(file)
		if err != nil || httpsboot.Digest(loader) != "sha256:"+name {
			return fmt.Errorf("%s names %s: the loader %s does not have the digest it is named by", setting, dir, name)
		}
		if "sha256:"+name != served.loaderDigest {
			served.earlierLoaders = append(served.earlierLoaders, loader)
		}
	}
	for _, kind := range []struct {
		name    string
		current *httpsboot.Installer
		load    func(dir, wantDigest string) (*httpsboot.Installer, error)
		into    *[]*httpsboot.Installer
	}{{previousInstallers, served.installer, httpsboot.LoadInstaller, &served.earlierInstallers}, {previousBurnIns, served.burnIn, httpsboot.LoadBurnIn, &served.earlierBurnIns}} {
		if kind.current == nil {
			continue
		}
		found, err := names(kind.name)
		if err != nil {
			return err
		}
		for _, name := range found {
			if "sha256:"+name == kind.current.Digest {
				continue
			}
			image, err := kind.load(filepath.Join(dir, kind.name, name), "sha256:"+name)
			if err != nil {
				return fmt.Errorf("%s names %s: %s/%s: %w", setting, dir, kind.name, name, err)
			}
			*kind.into = append(*kind.into, image)
		}
	}
	return nil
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
	if err := readPrevious(c, &served); err != nil {
		return content{}, err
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
func watch(ctx context.Context, reloader *httpsboot.Reloader, state *health, every time.Duration) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		health, err := state.certificate(reloader.Refresh())
		if err != nil {
			return err
		}
		if health.Invalid {
			return errors.New("the served certificate no longer verifies: " + health.Reason)
		}
	}
}

// watchTokens reads the evidence tokens again on every tick, so a token that
// is added, replaced or removed needs no restart.
func watchTokens(ctx context.Context, tokens *httpsboot.EvidenceTokens, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tokens.Refresh()
		}
	}
}

// healthRecord is what the endpoint writes for its probes. WindowsLoaded is
// false until the window store has loaded every window, and Stopping is set
// once the endpoint was told to stop. At is when the record was written: it
// moves on as long as the process runs, whatever the API server does.
type healthRecord struct {
	httpsboot.Health
	WindowsLoaded bool      `json:"windowsLoaded"`
	Stopping      bool      `json:"stopping,omitempty"`
	At            time.Time `json:"at"`
}

// health holds what the health file says, and writes the file on every
// change and on every tick of the certificate watch.
type health struct {
	file string

	mu       sync.Mutex
	served   httpsboot.Health
	synced   bool
	stopping bool
}

func (h *health) write() error {
	return writeHealth(h.file, healthRecord{Health: h.served, WindowsLoaded: h.synced, Stopping: h.stopping, At: time.Now().UTC()})
}

// certificate records the serving certificate's health.
func (h *health) certificate(served httpsboot.Health) (httpsboot.Health, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.served = served
	return served, h.write()
}

// loaded records that the window store has loaded every window.
func (h *health) loaded() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.synced = true
	return h.write()
}

// stop records that the endpoint was told to stop.
func (h *health) stop() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopping = true
	return h.write()
}

func writeHealth(file string, record healthRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	temporary := file + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return errors.New("the health file is not writable")
	}
	return os.Rename(temporary, file)
}

// probe is the container's readiness check and, with -live, its liveness
// check. It reads the health file the server writes and opens no
// connection, so routine probes add no TLS handshake to the logs and expose
// nothing on the network. The endpoint is ready when its certificate is
// healthy, its windows are loaded and it was not told to stop. It is live
// while it keeps writing the file, which it does whether or not it can reach
// the API server: an API outage makes it answer 503, and a restart would
// not help.
func probe(args []string, now time.Time) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	file := fs.String("health-file", "/run/health/state", "the server's health file")
	maxAge := fs.Duration("max-age", 30*time.Second, "how old the health may be")
	live := fs.Bool("live", false, "check only that the endpoint still writes its health")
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
	case *live:
		return nil
	case !record.Ready:
		return errors.New("not ready: " + record.Reason)
	case !record.WindowsLoaded:
		return errors.New("not ready: the windows are not loaded from the API yet")
	case record.Stopping:
		return errors.New("not ready: the endpoint is stopping")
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

func newEncoder(out io.Writer) *lockedEncoder {
	return &lockedEncoder{encoder: json.NewEncoder(out)}
}

// logger writes its lines to the same stream as the endpoint's events.
func (l *lockedEncoder) logger() logr.Logger {
	return funcr.NewJSON(func(line string) { l.Encode(json.RawMessage(line)) }, funcr.Options{})
}

// eventWriter turns net/http's error log, mostly TLS handshake failures from
// firmware, into JSON events. Those lines carry addresses and TLS alerts,
// never request content.
type eventWriter struct{ encoder *lockedEncoder }

func (w eventWriter) Write(p []byte) (int, error) {
	w.encoder.Encode(map[string]string{"event": "server-error", "detail": strings.TrimSpace(string(p))})
	return len(p), nil
}
