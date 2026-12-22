// fleet-multiplane is an opt-in local acceptance binary. Production managers do
// not import its synthetic admission, quota or discovery fixtures.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"go.datum.net/fleet/internal/multiplane"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site/sessionwork"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "multi-plane command failed:", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return fmt.Errorf("usage: fleet-multiplane coordinator|site|image|boot-withhold|media-service|boot-denials|store|redfish-probe|<management phase> [flags]")
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
	once := fs.Bool("once", false, "one attempt, for fault injection")
	dispatchFile := fs.String("dispatch-file", "", "watched file: the site starts delivered assignments only while it holds true; unset always starts them (site)")
	credentialDir := fs.String("bmc-credential-dir", "", "directory of BMC credential files, three per Device (site, hardware provider)")
	registerRemovedFlags(fs)
	labStoreProbe := fs.Bool("lab-store-probe", false, "serve the lab's loopback store probe; simulated acceptance only (site, hardware provider)")
	drainTimeout := fs.Duration("drain-timeout", 30*time.Minute, "how long a site asked to stop lets running operations finish before it cancels them; the Pod's termination grace period must be longer (site)")
	bootstrapPayloads := fs.Bool("bootstrap-payloads", false, "run assignments whose bootstrap payload federation delivers beside them; the coordinator must run with --bootstrap-payloads too (site)")
	device := fs.String("device", "", "Device namespace/name whose site store state to print (store)")
	origin := fs.String("origin", "", "boot listener origin to probe, http://IPv4:port (boot-denials; required)")
	metricsAddress := fs.String("metrics-bind-address", ":8082", "address the site serves its metrics on; 0 disables them (site)")
	probeAddress := fs.String("health-probe-bind-address", ":8083", "address the site serves /healthz and /readyz on (site)")
	leaderElection := fs.Bool("leader-elect", true, "hold the cell's site lease, so one site process runs its assignments (site)")
	leaderElectionNamespace := fs.String("leader-election-namespace", "", "namespace of the site lease; default the site's own namespace (site)")
	zapOptions := zap.Options{Development: false}
	zapOptions.BindFlags(fs)
	deliveryFile := fs.String("delivery-methods", "", "the site enrollment's delivery declaration, a JSON list of offers (site)")
	configPath := fs.String("config", "", "private acceptance config JSON")
	kubeconfig := fs.String("kubeconfig", "", "cell-local kubeconfig; default in-cluster ServiceAccount")
	cell := fs.String("cell", "", "exact Karmada member name")
	extraMAC := fs.String("extra-mac", "", "another enrolled NIC whose boot script must be denied (boot-denials, Redfish mode)")
	endpoint := fs.String("endpoint", "", "Redfish endpoint (redfish-probe)")
	credentials := fs.String("credentials", "", "directory holding username and password files (redfish-probe)")
	system := fs.String("system", "", "enrolled Redfish System Id (redfish-probe)")
	uuid := fs.String("uuid", "", "enrolled Redfish System UUID (redfish-probe)")
	pin := fs.String("pin", "", "the BMC's approved key digest; the probe connects only to that key (redfish-probe)")
	clientID := fs.String("client-id", "", "identity the probe's requests carry as their User-Agent, so the lab BMC audit can tell them apart (redfish-probe)")
	syncToken := fs.String("sync-token-file", "", "file holding the DHCP synchronizer bearer token; serves the reservation feed (site)")
	installationDeadline := fs.Duration("installation-deadline", 0, "replace the installation deadline for operations this coordinator admits; lab runs only, needs FLEET_LAB_COORDINATOR_OVERRIDES=lab-run (coordinator)")
	skewMargin := fs.Duration("skew-margin", 0, "replace the margin after a deadline before the coordinator declares it exceeded; lab runs only, needs FLEET_LAB_COORDINATOR_OVERRIDES=lab-run (coordinator)")
	tlsCert := fs.String("tls-cert", "", "TLS certificate the DHCP feed or media service serves (site, media-service)")
	tlsKey := fs.String("tls-key", "", "TLS key of the DHCP feed or media service (site, media-service)")
	listen := fs.String("listen", "127.0.0.1:18443", "listen address (media-service)")
	mediaRoot := fs.String("state-dir", "", "the media service's own state directory (media-service)")
	mediaArtifacts := fs.String("artifacts", "", "directory of the image's pinned artifacts (media-service)")
	mediaClients := fs.String("clients", "", "comma-separated IPv4 prefixes the media service serves (media-service)")
	proxyListen := fs.String("proxy-listen", "", "comma-separated addresses where report relays connect with a PROXY header (media-service)")
	relays := fs.String("relays", "", "comma-separated prefixes of the report relays trusted to name a report's source (media-service)")
	upstream := fs.String("upstream", "", "the media service's PROXY listener, IP:port (report-relay)")
	clientCA := fs.String("client-ca", "", "CA that signs the site workers' client certificates (media-service)")
	sessionRelay := fs.String("bmc-session-relay", "", "the BMC session relay's host:port, which the site dials out to; set it to serve management sessions (site, Redfish or hardware provider)")
	sessionRelayCA := fs.String("bmc-session-relay-ca", "", "PEM roots that trust the BMC session relay's certificate; default the system roots (site)")
	sessionRelayToken := fs.String("bmc-session-relay-token-file", "", "file holding the site's relay token, read on each registration; the relay knows the site by its -cell name (site)")
	sessionRelayEndpoint := fs.String("bmc-session-relay-endpoint", "", "the relay's public https URL, which the site reports for customers' connectors (site)")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}
	if err := refuseRemovedFlags(fs); err != nil {
		return err
	}
	switch os.Args[1] {
	case "coordinator":
		options, err := coordinatorOptions(os.Getenv, *installationDeadline, *skewMargin)
		if err != nil {
			return err
		}
		config, err := multiplane.ReadConfig(*configPath)
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		// The recoverer runs on a controller-runtime manager.
		ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
		fmt.Println("coordinator: custody coordinator running")
		return multiplane.Coordinate(ctx, config, options, func(err error) {
			fmt.Fprintf(os.Stderr, "%s coordinator: pass incomplete: %v\n", time.Now().UTC().Format(time.RFC3339), err)
		})
	case "seed", "commission", "allocate", "install", "admit-install", "admit-install-b", "release", "release-b", "reuse", "reallocate-b", "install-b", "tenant-isolation", "media-not-offered", "media-offered", "media-unpinned", "media-install-unreported", "media-install-download", "media-install-lost", "media-install":
		return phase(os.Args[1], *configPath, *once)
	case "redfish-probe":
		return probe(*endpoint, *credentials, *system, *uuid, *pin, *clientID)
	case "image":
		image, err := siteImage()
		if err != nil {
			return err
		}
		fmt.Println(image)
		return nil
	case "boot-denials":
		return bootDenials(*origin, *extraMAC)
	case "store":
		return storeState(*device)
	case "boot-withhold":
		return armWithhold(fs.Arg(0))
	case "media-service":
		config, err := multiplane.ReadConfig(*configPath)
		if err != nil {
			return err
		}
		var clients, trusted []netip.Prefix
		for _, value := range strings.Split(*mediaClients, ",") {
			prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
			if err != nil {
				return fmt.Errorf("media-service: -clients must list IPv4 prefixes")
			}
			clients = append(clients, prefix.Masked())
		}
		for _, value := range strings.Split(*relays, ",") {
			if value = strings.TrimSpace(value); value == "" {
				continue
			}
			prefix, err := netip.ParsePrefix(value)
			if err != nil {
				return fmt.Errorf("media-service: -relays must list prefixes")
			}
			trusted = append(trusted, prefix.Masked())
		}
		if *proxyListen != "" && len(trusted) == 0 {
			return fmt.Errorf("media-service: -proxy-listen needs -relays")
		}
		if *mediaRoot == "" || *mediaArtifacts == "" || *tlsCert == "" || *tlsKey == "" || *clientCA == "" {
			return fmt.Errorf("media-service needs -state-dir, -artifacts, -tls-cert, -tls-key and -client-ca")
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		fmt.Println("media-service: central media service running")
		return multiplane.MediaService(ctx, config, *listen, *proxyListen, *tlsCert, *tlsKey, *clientCA, *mediaRoot, *mediaArtifacts, clients, trusted)
	case "report-relay":
		// Lab only: forwards the guests' report connections, naming each
		// guest's address, to the media service's PROXY listener.
		if *upstream == "" {
			return fmt.Errorf("report-relay needs -listen and -upstream")
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		return multiplane.ReportRelay(ctx, *listen, *upstream)
	case "site":
	default:
		return fmt.Errorf("unknown command")
	}
	if *cell == "" {
		return fmt.Errorf("site needs -cell")
	}
	cfg, err := rest.InClusterConfig()
	if *kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	}
	if err != nil {
		return err
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
	return serveSite(ctrl.SetupSignalHandler(), cfg, siteOptions{
		cell: *cell, dispatchFile: *dispatchFile, deliveryFile: *deliveryFile,
		metricsAddress: *metricsAddress, probeAddress: *probeAddress,
		leaderElection: *leaderElection, leaderElectionNamespace: *leaderElectionNamespace,
		syncToken: *syncToken, tlsCert: *tlsCert, tlsKey: *tlsKey,
		credentialDir:     *credentialDir,
		labStoreProbe:     *labStoreProbe,
		bootstrapPayloads: *bootstrapPayloads,
		drainTimeout:      *drainTimeout,
		relay: sessionwork.RelayConfig{Address: *sessionRelay, CAFile: *sessionRelayCA, Site: *cell,
			TokenFile: *sessionRelayToken, Endpoint: *sessionRelayEndpoint},
	})
}

// removedFlags are flags the site no longer takes, and what replaced each.
// They stay registered so a Deployment that still passes one stops at
// startup with the flag's name, instead of running without what it expects.
var removedFlags = map[string]string{
	"config-file":  "a site takes every server's target from its admitted inventory snapshot; delete the flag and the enrollment ConfigMap",
	"ssh-key-file": "RunningHostSSH commissioning was removed and a site holds no SSH key; delete the flag and the SSH key Secret",
}

func registerRemovedFlags(fs *flag.FlagSet) {
	for name, replacement := range removedFlags {
		fs.String(name, "", "removed: "+replacement)
	}
}

// refuseRemovedFlags fails when a removed flag was passed, whatever its
// value.
func refuseRemovedFlags(fs *flag.FlagSet) error {
	var passed []string
	fs.Visit(func(f *flag.Flag) {
		if replacement, removed := removedFlags[f.Name]; removed {
			passed = append(passed, "--"+f.Name+" was removed: "+replacement)
		}
	})
	if len(passed) != 0 {
		return errors.New(strings.Join(passed, "; "))
	}
	return nil
}

// phase runs one management phase until it converges, retrying pending
// effects.
func phase(name, configPath string, once bool) error {
	config, err := multiplane.ReadConfig(configPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if name == "seed" {
		return multiplane.Seed(ctx, config)
	}
	r, err := multiplane.New(ctx, config)
	if err != nil {
		return err
	}
	// The Redfish lab serves a firmware inventory; the local VM has none.
	if redfishMode() {
		r.PlanFirmware = multiplane.LabFirmware
	}
	action := map[string]func(context.Context) error{
		"commission": r.Commission, "allocate": r.Allocate, "admit-install": r.AdmitInstall, "install": r.Install,
		"release": r.Release, "release-b": r.ReleaseSecond, "reuse": r.Reuse,
		"admit-install-b": r.AdmitInstallSecond, "reallocate-b": r.ReallocateSecond, "install-b": r.InstallSecond, "tenant-isolation": r.TenantIsolation,
		"media-not-offered": r.MediaNotOffered, "media-offered": r.MediaOffered, "media-unpinned": r.MediaUnpinned, "media-install-unreported": r.MediaInstallUnreported, "media-install-download": r.MediaInstallDownload, "media-install-lost": r.MediaInstallLost, "media-install": r.MediaInstall,
	}[name]
	last := ""
	for {
		err = action(ctx)
		// Report each new reason a phase is waiting, so a phase that times
		// out shows what it waited for.
		if err != nil && err.Error() != last {
			last = err.Error()
			fmt.Printf("%s: waiting: %v\n", name, err)
		}
		if strings.HasPrefix(name, "admit-install") && errors.Is(err, multiplane.ErrAdmittedUnknown) {
			fmt.Println("Installation admitted and delivered; its result remains Unknown")
			return nil
		}
		if err == nil && (name == "commission" || name == "tenant-isolation" || strings.HasPrefix(name, "media-")) {
			return nil
		}
		if err == nil {
			fmt.Println(name + ": verified local acceptance phase (synthetic authority)")
			return nil
		}
		if once || multiplane.Terminal(err) || errors.Is(err, multiplane.ErrLocationNotServed) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s did not converge; last error: %w", name, err)
		}
		time.Sleep(3 * time.Second)
	}
}

const coordinationNamespace = "fleet-coordination"

// redfishMode selects the Redfish workers for the site. The site's Flux
// layers set it; there is no automatic choice between them.
func redfishMode() bool { return os.Getenv("FLEET_SITE_PROVIDER") == "redfish" }

// hardwareMode selects a site of real servers with mounted credentials and
// an optional enrollment file.
func hardwareMode() bool { return os.Getenv("FLEET_SITE_PROVIDER") == "hardware" }

// probe performs read-only Redfish discovery of one enrolled System and
// prints only an outcome class. Exit codes: 0 discovered, 10 credential
// rejected, 11 capability unsupported, 12 identity mismatch, 13 TLS key
// other than the pin.
func probe(endpoint, credentials, system, uuid, pin, clientID string) error {
	user, err1 := os.ReadFile(credentials + "/username")
	password, err2 := os.ReadFile(credentials + "/password")
	if credentials == "" || err1 != nil || err2 != nil {
		return fmt.Errorf("redfish-probe: credentials unavailable")
	}
	c, err := redfish.NewPinnedClient(endpoint, strings.TrimSpace(string(user)), strings.TrimSpace(string(password)), pin, 20*time.Second)
	if err != nil {
		return err
	}
	if clientID != "" {
		if err := c.SetUserAgent("fleet-redfish-probe/" + clientID); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := c.Discover(ctx, redfish.Target{SystemID: system, SystemUUID: uuid})
	switch {
	case err == nil:
		fmt.Printf("redfish-probe: discovered %s at %s; ResetType %s; boot targets %s\n", s.ID, s.Path, strings.Join(s.ResetTypes, ","), strings.Join(s.BootTargets, ","))
		return nil
	case errors.Is(err, redfish.ErrUnauthorized):
		fmt.Println("redfish-probe: credential rejected; no effect issued")
		os.Exit(10)
	case errors.Is(err, redfish.ErrUnsupported):
		fmt.Println("redfish-probe: required capability not advertised; no effect issued")
		os.Exit(11)
	case errors.Is(err, redfish.ErrPinMismatch):
		fmt.Println("redfish-probe: the BMC's TLS key does not match the pin; no request sent")
		os.Exit(13)
	case errors.Is(err, redfish.ErrIdentity):
		fmt.Println("redfish-probe: enrolled identity not matched exactly; no effect issued")
		os.Exit(12)
	}
	return err
}
