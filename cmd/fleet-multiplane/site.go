package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/bmcwork"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/hardware"
	"go.datum.net/fleet/internal/site/powerwork"
	"go.datum.net/fleet/internal/site/redfishwork"
	"go.datum.net/fleet/internal/site/sessionwork"
	"go.datum.net/fleet/internal/site/vmwork"
)

// Where a local VM site keeps its guests' disks, a scratch volume its site
// and runtime containers share, and the installer artifacts baked into the
// site image.
const (
	vmDisks   = "/var/lib/fleet-local/vm"
	artifacts = "/opt/fleet-local/artifacts"
	// libvirtSocketDir is where a local VM site mounts the hypervisor. A
	// Redfish site must not have it.
	libvirtSocketDir = "/run/fleet-libvirt"
)

func siteImage() (string, error) { return redfish.VerifyArtifacts(artifacts) }

func bootRoot() (string, error) {
	root := os.Getenv("FLEET_BOOT_EVIDENCE")
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", errors.New("FLEET_BOOT_EVIDENCE must be a clean absolute path")
	}
	return root, nil
}

// vmBootConfig is what the local VM boot server needs: the artifacts it
// serves, the image they are, and where it records deliveries.
func vmBootConfig() (vmwork.Config, error) {
	if os.Getenv("FLEET_LOCAL_VM") != "disposable-container" {
		return vmwork.Config{}, errors.New("the local VM site requires its disposable container")
	}
	image, err := siteImage()
	if err != nil {
		return vmwork.Config{}, err
	}
	origin, err := redfish.ParseBootOrigin(os.Getenv("FLEET_BOOT_ORIGIN"))
	if err != nil {
		return vmwork.Config{}, err
	}
	boot, err := bootRoot()
	if err != nil {
		return vmwork.Config{}, err
	}
	return vmwork.Config{Artifacts: artifacts, Image: image, Disks: vmDisks, BootRoot: boot, BootOrigin: origin, PXE: true}, nil
}

// vmConfig is the local VM worker's configuration from its environment:
// the boot configuration, the hypervisor, and the site's enrollment.
func vmConfig() (vmwork.Config, fixture.Enrollment, error) {
	config, err := vmBootConfig()
	if err != nil {
		return vmwork.Config{}, nil, err
	}
	accelerator := os.Getenv("FLEET_LOCAL_VM_ACCEL")
	switch accelerator {
	case "":
		accelerator = "kvm"
	case "kvm", "tcg":
	default:
		return vmwork.Config{}, nil, errors.New("FLEET_LOCAL_VM_ACCEL must be kvm or tcg")
	}
	uri := os.Getenv("FLEET_LIBVIRT_URI")
	if !strings.HasPrefix(uri, "qemu:///system?socket="+libvirtSocketDir+"/") {
		return vmwork.Config{}, nil, errors.New("FLEET_LIBVIRT_URI must name the site's libvirt socket")
	}
	// The site starts no hypervisor itself: the runtime behind the socket
	// does, and it checks its own device. The site runs only against a
	// runtime that published the same accelerator. The runtime is another
	// container of the site's Pod, so the site waits for it to start.
	if err := awaitRuntime(libvirtSocketDir, accelerator, runtimeWait); err != nil {
		return vmwork.Config{}, nil, err
	}
	var enrollment fixture.Enrollment
	decoder := json.NewDecoder(strings.NewReader(os.Getenv("FLEET_SITE_ENROLLMENT")))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&enrollment); err != nil || len(enrollment) == 0 {
		return vmwork.Config{}, nil, errors.New("FLEET_SITE_ENROLLMENT must enroll the site's Devices")
	}
	config.Accelerator, config.URI = accelerator, uri
	return config, enrollment, nil
}

// runtimeWait is how long the site waits for the runtime container to
// publish its accelerator.
const runtimeWait = 5 * time.Minute

// awaitRuntime waits until the VM runtime sharing dir has published an
// accelerator, and then requires it to be accelerator.
func awaitRuntime(dir, accelerator string, wait time.Duration) error {
	for deadline := time.Now().Add(wait); ; time.Sleep(2 * time.Second) {
		if _, err := os.Stat(filepath.Join(dir, "accelerator")); err == nil || !time.Now().Before(deadline) {
			return runtimeAccelerator(dir, accelerator)
		}
	}
}

// runtimeAccelerator checks that the VM runtime sharing dir published
// accelerator.
func runtimeAccelerator(dir, accelerator string) error {
	data, err := os.ReadFile(filepath.Join(dir, "accelerator"))
	if err != nil {
		return errors.New("the site's VM runtime has not published its accelerator")
	}
	if published := strings.TrimSpace(string(data)); published != accelerator {
		return fmt.Errorf("the site's VM runtime runs %s guests, not %s", published, accelerator)
	}
	return nil
}

// redfishBootServer is what the Redfish boot server needs: the artifacts it
// serves, the image they are, the listener firmware reaches, and where it
// records deliveries. It reads no enrollment or credential.
func redfishBootServer(store *site.Store) (redfishwork.BootServer, error) {
	boot, err := bootRoot()
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	origin, err := redfish.ParseBootOrigin(os.Getenv("FLEET_BOOT_ORIGIN"))
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	image, err := siteImage()
	if err != nil {
		return redfishwork.BootServer{}, err
	}
	return redfishwork.BootServer{Store: store, Origin: origin, Artifacts: artifacts, Image: image, BootRoot: boot}, nil
}

// redfishConfig is the Redfish workers' configuration from the site's
// environment. A Redfish site has no hypervisor fallback.
func redfishConfig() (redfishwork.Config, redfish.Enrollment, error) {
	if os.Getenv("FLEET_LIBVIRT_URI") != "" {
		return redfishwork.Config{}, redfish.Enrollment{}, errors.New("a Redfish site refuses a libvirt URI")
	}
	enrollment, err := redfish.ParseEnrollment([]byte(os.Getenv("FLEET_REDFISH_ENROLLMENT")))
	if err != nil {
		return redfishwork.Config{}, redfish.Enrollment{}, err
	}
	console := os.Getenv("FLEET_REDFISH_CONSOLE")
	if !filepath.IsAbs(console) {
		return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_REDFISH_CONSOLE must be an absolute path")
	}
	boot, err := bootRoot()
	if err != nil {
		return redfishwork.Config{}, redfish.Enrollment{}, err
	}
	work := redfishwork.Config{ConsoleRoot: console, BootRoot: boot, Synced: enrollment.DHCP == redfish.DHCPSynced, DHCPInstances: enrollment.DHCPInstances, Artifacts: artifacts}
	// The site's trust for the central media service: its certificate in
	// PEM, base64 encoded. A site without it cannot use virtual media.
	if value := os.Getenv("FLEET_MEDIA_CA"); value != "" {
		ca, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_CA must be a base64 PEM certificate")
		}
		work.MediaCA = ca
	}
	// Where the media service sees this site's installed servers report
	// from: IPv4 or IPv6 prefixes, comma separated.
	for _, value := range strings.Split(os.Getenv("FLEET_MEDIA_REPORT_FROM"), ",") {
		if value = strings.TrimSpace(value); value == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_REPORT_FROM must list address prefixes")
		}
		work.ReportFrom = append(work.ReportFrom, prefix.Masked())
	}
	// How this site's installed servers reach the media service, when not
	// at its recorded endpoint.
	if value := os.Getenv("FLEET_MEDIA_REPORT_ORIGIN"); value != "" {
		origin, err := redfish.ParseEndpoint(value)
		if err != nil || !strings.HasPrefix(origin, "https://") {
			return redfishwork.Config{}, redfish.Enrollment{}, errors.New("FLEET_MEDIA_REPORT_ORIGIN must be https://IP:port")
		}
		work.ReportOrigin = origin
	}
	return work, enrollment, nil
}

// siteOptions are the site process's flags.
type siteOptions struct {
	cell         string
	dispatchFile string
	deliveryFile string
	// metricsAddress and probeAddress are where the manager serves its
	// metrics and its health and readiness probes.
	metricsAddress, probeAddress string
	// leaderElection holds the site lease in leaderElectionNamespace, so
	// only one site process runs the cell's assignments.
	leaderElection          bool
	leaderElectionNamespace string
	// syncToken, with tlsCert and tlsKey, serves the DHCP reservation feed.
	syncToken, tlsCert, tlsKey string
	// credentialDir holds a hardware site's BMC credential files.
	credentialDir string
	// labStoreProbe serves the lab's loopback store probe on a hardware
	// site. It is a flag, not an environment variable, so a ConfigMap an
	// environment loads with envFrom cannot switch it on.
	labStoreProbe bool
	// bootstrapPayloads runs assignments whose bootstrap payload federation
	// delivers beside them. It is a flag for the same reason.
	bootstrapPayloads bool
	// drainTimeout is how long a site asked to stop lets running operations
	// finish before it cancels them.
	drainTimeout time.Duration
	// relay is the BMC session relay. Set, a Redfish or hardware site serves
	// management sessions and reports the relay's public endpoint.
	relay sessionwork.RelayConfig
}

// burnInDigest asks the boot endpoint which burn-in image it serves. It is nil
// at a site whose commissionings boot no HTTPS burn-in.
func burnInDigest(runner *site.Runner) func(context.Context) (string, error) {
	burnIn, ok := runner.Kinds["DeviceCommissioning"].(redfishwork.HTTPSBurnIn)
	if !ok {
		return nil
	}
	return burnIn.ImageDigest
}

// siteStopGrace is how long the manager waits, once it stops, for workers
// it cancelled: a cancelled burn-in undoes its run before it returns.
const siteStopGrace = 150 * time.Second

// probeAddress is where the site process answers the lab's closed-boot
// probe. It is loopback, so only a command run in the site's own Pod
// reaches it.
const probeAddress = "127.0.0.1:8090"

// serveSite is the cell's one site process, a controller manager. It owns
// the site store, which lives in its memory: its handoff controller runs
// every delivered assignment and reports fences and results on the
// handoffs, and it serves network boots and the DHCP reservation feed from
// the same store. A restart forgets the store. The record that the site
// began an assignment is in the assignment's handoff status and outlives the
// process: an assignment still delivered after a restart runs from its first
// step when no site process began it, and is recovered, not run again, when
// one did.
//
// When the context ends the site drains: it starts no worker, lets the
// running ones finish and publish their results for up to the drain
// timeout, then stops the manager, which cancels any worker left. It keeps
// the site lease and serves its listeners until then, so no other site
// process runs the cell's assignments while it drains. It returns once
// every worker stopped.
func serveSite(ctx context.Context, config *rest.Config, options siteOptions) error {
	scheme := runtime.NewScheme()
	if err := coordination.AddToScheme(scheme); err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme:                        scheme,
		Cache:                         coordination.CacheOptions(coordinationNamespace, options.cell),
		Metrics:                       metricsserver.Options{BindAddress: options.metricsAddress},
		HealthProbeBindAddress:        options.probeAddress,
		LeaderElection:                options.leaderElection,
		LeaderElectionID:              coordination.SiteLease,
		LeaderElectionNamespace:       options.leaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       ptr(siteStopGrace),
	})
	if err != nil {
		return err
	}
	store := site.NewStore(nil)
	runner, servers, err := siteRunner(config, options, store)
	if err != nil {
		return err
	}
	relayEndpoint, err := serveSessions(runner, options.relay)
	if err != nil {
		return err
	}
	// The site may get a payload by name and may not list or watch
	// payloads, so it reads them from the API server, never a cache.
	runner.Payloads = coordination.HandoffPayloads{Reader: mgr.GetAPIReader(), Namespace: coordinationNamespace, Cell: options.cell}
	writer, err := coordination.NewWriter()
	if err != nil {
		return err
	}
	reconciler := &coordination.SiteReconciler{
		Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Writer: writer, Namespace: coordinationNamespace, Cell: options.cell, Runner: runner,
		Dispatch: options.dispatching, ConfigFiles: []string{options.dispatchFile, options.deliveryFile}, BootstrapPayloads: options.bootstrapPayloads,
		Delivery: func() ([]custody.OfferedMethod, error) {
			data, err := os.ReadFile(options.deliveryFile)
			if err != nil {
				return nil, err
			}
			return custody.ParseOffered(data)
		},
		Relay: func() (string, error) { return relayEndpoint, nil },
		// The manager binds and offers no server whose release this site
		// could not wipe.
		ReleaseWipe:  runner.ReleaseWipe,
		BurnInDigest: burnInDigest(runner),
		// Only the HTTPS install worker carries public user-data, and only
		// while its settings let it run.
		PublicUserData: runner.CarriesPublicUserData,
		InternetSSH:    func() bool { return runner.InternetSSH },
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	// Ready once the site holds its cell's handoffs.
	if err := mgr.AddReadyzCheck("handoffs", func(request *http.Request) error {
		informer, err := mgr.GetCache().GetInformer(request.Context(), &coordination.MachineAllocationHandoff{})
		if err != nil {
			return err
		}
		if !informer.HasSynced() {
			return errors.New("the handoff cache has not synced")
		}
		return nil
	}); err != nil {
		return err
	}
	// The site's listeners serve from the store whether or not this
	// process holds the lease, and a listener that stops ends the manager.
	for _, serve := range servers {
		if err := mgr.Add(listener(serve)); err != nil {
			return err
		}
	}
	ctrl.Log.Info("site running", "cell", options.cell)
	return serveUntilDrained(ctx, options.drainTimeout, reconciler.Drain, mgr.Start)
}

func ptr[T any](value T) *T { return &value }

// serveUntilDrained runs start until ctx ends and drain has returned. drain
// gets limit to finish in; start is stopped when it returns, whether it
// finished or ran out of time. start returning by itself ends the drain.
func serveUntilDrained(ctx context.Context, limit time.Duration, drain, start func(context.Context) error) error {
	serving, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		select {
		case <-ctx.Done():
		case <-serving.Done():
			return
		}
		ctrl.Log.Info("site stopping: no new operation starts, and running ones finish", "limit", limit.String())
		bounded, cancel := context.WithTimeout(serving, limit)
		defer cancel()
		if err := drain(bounded); err != nil && serving.Err() == nil {
			ctrl.Log.Info("the drain limit passed: cancelling the operations still running; they report no result and the next site process recovers them")
		}
		stop()
	}()
	return start(serving)
}

// listener runs one of the site's listeners as a manager runnable. It needs
// no leader election. A listener that returns fails the manager, so the
// site never runs without its boot service.
type listener func() error

func (l listener) Start(ctx context.Context) error {
	stopped := make(chan error, 1)
	go func() { stopped <- l() }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-stopped:
		return fmt.Errorf("a site listener stopped: %w", err)
	}
}

func (listener) NeedLeaderElection() bool { return false }

// dispatching reports whether the site starts delivered assignments now. A
// site with no dispatch file always does. A site with one starts them only
// while the file holds true, so the lab can deliver an assignment before
// anything runs it, without restarting the site. The handoff controller
// asks when it reconciles an assignment that waits to start, which a change
// to the file triggers.
func (o siteOptions) dispatching() bool {
	if o.dispatchFile == "" {
		return true
	}
	data, err := os.ReadFile(o.dispatchFile)
	return err == nil && strings.TrimSpace(string(data)) == "true"
}

// siteRunner is the site runner for this cell's provider, and the listeners
// that serve from its store. A Redfish site reads each Device's own BMC
// credential Secret, never a shared credential.
func siteRunner(config *rest.Config, options siteOptions, store *site.Store) (*site.Runner, []func() error, error) {
	results := site.NewResults(store)
	resets, err := controllerResets(os.Getenv)
	if err != nil {
		return nil, nil, err
	}
	coldReset, err := ipmiColdReset(os.Getenv)
	if err != nil {
		return nil, nil, err
	}
	if hardwareMode() {
		wipes, err := deviceWipes(os.Getenv)
		if err != nil {
			return nil, nil, err
		}
		sshTested, err := internetSSH(os.Getenv)
		if err != nil {
			return nil, nil, err
		}
		if options.credentialDir == "" {
			return nil, nil, errors.New("a hardware site needs a BMC credential directory")
		}
		proxy, err := redfish.ProxyDial(os.Getenv("FLEET_BMC_PROXY"), 30*time.Second)
		if err != nil {
			return nil, nil, errors.New("FLEET_BMC_PROXY must be http://host:port or socks5://host:port")
		}
		networks, err := bmcNetworks()
		if err != nil {
			return nil, nil, err
		}
		if len(networks) == 0 {
			ctrl.Log.Info("FLEET_BMC_NETWORKS is unset: the site refuses every BMC assignment until it names the BMC management networks")
		}
		runner := hardware.Runner(options.cell, store, results, options.credentialDir, proxy, networks)
		runner.InternetSSH = sshTested
		runner.Access = withColdReset(withControllerResets(runner.Access, resets), coldReset)
		runner.Kinds["DevicePowerOperation"] = powerwork.Power{}
		runner.Kinds[bmcwork.Kind] = bmcwork.Reset{}
		// Staff OS installs run only at a site configured for the HTTPS
		// install, on any Device.
		install, err := hardwareHTTPSInstall(os.Getenv)
		if err != nil {
			return nil, nil, err
		}
		if install != nil {
			logBootRoots(ctrl.Log, install)
			runner.Kinds["DeviceInstallation"] = *install
		}
		// A burn-in commissioning boots over the install's HTTPS boot
		// settings and takes none of its own. A site without them refuses
		// one before it reads a credential.
		runner.Kinds["DeviceCommissioning"] = redfishwork.HTTPSBurnIn{Boot: install}
		runner.Kinds["DeviceDiskWipe"] = redfishwork.HTTPSWipe{Boot: install}
		runner.Kinds["DeviceWipe"] = redfishwork.HTTPSDeviceWipe{Boot: install, Off: !wipes}
		return runner, hardwareLabProbe(options.labStoreProbe, store, results), nil
	}
	runner := &site.Runner{Site: options.cell, Store: store, Results: results}
	if !redfishMode() {
		if options.syncToken != "" {
			return nil, nil, errors.New("the DHCP reservation feed serves only a Redfish site")
		}
		vm, enrollment, err := vmConfig()
		if err != nil {
			return nil, nil, err
		}
		runner.Access = fixture.Access{Enrollment: enrollment}
		runner.Kinds = map[string]site.Kind{"DeviceInstallation": vmwork.Installation{Config: vm}, "DeviceWipe": vmwork.Wipe{Config: vm}, "DeviceCommissioning": vmwork.Commissioning{Config: vm}}
		// Emulated firmware takes minutes to fetch the installer.
		return runner, []func() error{
			func() error { return serveBoot(vm.BootHandler(store), vmwork.DefaultBootWindow) },
			func() error {
				return serveProbe(store, results, func(origin string, _ []string) (string, error) { return vmwork.Config{}.CheckClosedBoot(store, origin) })
			},
		}, nil
	}
	namespace, project := os.Getenv("FLEET_SITE_CREDENTIALS_NAMESPACE"), os.Getenv("FLEET_SITE_PROJECT")
	if namespace == "" || project == "" {
		return nil, nil, errors.New("FLEET_SITE_CREDENTIALS_NAMESPACE and FLEET_SITE_PROJECT name the per-Device credential Secrets")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, nil, err
	}
	// The manager's configuration has no request timeout, because a timeout
	// would cut its watch. A Secret read is bounded here instead.
	bounded := rest.CopyConfig(config)
	bounded.Timeout = 30 * time.Second
	reader, err := client.New(bounded, client.Options{Scheme: scheme})
	if err != nil {
		return nil, nil, err
	}
	networks, err := bmcNetworks()
	if err != nil {
		return nil, nil, err
	}
	access := site.RedfishAccess{Credentials: site.SecretCredentials{Reader: reader, Namespace: namespace, Project: project}, Targets: site.StaticTargets{}, Networks: networks, ControllerResets: resets, ColdReset: coldReset}
	// A Redfish site that serves no network boot runs power operations only,
	// on the target each admitted snapshot names. It needs no installer
	// artifacts, boot evidence or console capture.
	if os.Getenv("FLEET_BOOT_ORIGIN") == "" {
		if options.syncToken != "" || os.Getenv("FLEET_REDFISH_ENROLLMENT") != "" {
			return nil, nil, errors.New("a Redfish site with an enrollment or a DHCP feed needs FLEET_BOOT_ORIGIN")
		}
		access.Snapshot = site.SnapshotKinds("DevicePowerOperation", bmcwork.Kind, sessionwork.Kind)
		runner.Access = access
		runner.Kinds = map[string]site.Kind{"DevicePowerOperation": powerwork.Power{}, bmcwork.Kind: bmcwork.Reset{}}
		return runner, nil, nil
	}
	work, enrollment, err := redfishConfig()
	if err != nil {
		return nil, nil, err
	}
	access = enrolledAccess(access, enrollment)
	// The site's media service identity is its own Secret, never part of a
	// Device's BMC credential.
	if identity := os.Getenv("FLEET_SITE_WORKER_IDENTITY_NAMESPACE"); identity != "" {
		access.MediaIdentity = site.SecretWorkerIdentity{Reader: reader, Namespace: identity}
	}
	runner.Access = access
	// The site serves one boot image, which also burns in.
	server, err := redfishBootServer(store)
	if err != nil {
		return nil, nil, err
	}
	_, burnIn, _ := strings.Cut(server.Image, "@")
	httpsBoot, err := httpsBootConfig(os.Getenv)
	if err != nil {
		return nil, nil, err
	}
	runner.Kinds = redfishKinds(work, burnIn, httpsBoot)
	servers := []func() error{
		func() error { return serveBoot(server.Handler(), vmwork.DefaultBootWindow*2) },
		func() error {
			return serveProbe(store, results, func(origin string, extra []string) (string, error) {
				return redfishwork.BootServer{Store: store}.CheckClosedBoot(origin, extra)
			})
		},
	}
	if options.syncToken != "" {
		// Reservations come from the admitted operations in the store, and
		// reports go beside the boot evidence. The feed serves, and takes
		// reports from, only the enrollment's expected DHCP instances.
		declaration, err := os.ReadFile(options.deliveryFile)
		if err != nil {
			return nil, nil, fmt.Errorf("the site enrollment's delivery declaration: %w", err)
		}
		feed, err := feedEnrollment([]byte(os.Getenv("FLEET_REDFISH_ENROLLMENT")), declaration)
		if err != nil {
			return nil, nil, err
		}
		token, err := os.ReadFile(options.syncToken)
		if err != nil {
			return nil, nil, fmt.Errorf("DHCP synchronizer token: %w", err)
		}
		servers = append(servers, func() error {
			return redfishwork.BootServer{Store: store, BootRoot: server.BootRoot, DHCPInstances: feed.DHCPInstances}.ServeDHCP(strings.TrimSpace(string(token)), options.tlsCert, options.tlsKey)
		})
	}
	return runner, servers, nil
}

// serveSessions registers the management session worker on a site that
// reaches its servers over Redfish, when the relay is configured, and
// returns the relay endpoint the site reports. The worker checks each server
// again through the site's own Access before every command.
func serveSessions(runner *site.Runner, config sessionwork.RelayConfig) (string, error) {
	if !config.Enabled() {
		return "", nil
	}
	if _, redfishSite := runner.Access.(site.RedfishAccess); !redfishSite {
		return "", errors.New("only a Redfish or hardware site serves BMC management sessions")
	}
	listener, err := config.Listener()
	if err != nil {
		return "", err
	}
	runner.Kinds[sessionwork.Kind] = sessionwork.Session{Access: runner.Access, Relay: listener}
	return config.Endpoint, nil
}

// bmcNetworks reads FLEET_BMC_NETWORKS, the comma-separated management
// networks a site's BMCs live in. A hardware site with none refuses every
// BMC assignment; a Redfish lab site with none reaches any endpoint.
func bmcNetworks() ([]netip.Prefix, error) {
	networks, err := redfish.ParseNetworks(os.Getenv("FLEET_BMC_NETWORKS"))
	if err != nil {
		return nil, fmt.Errorf("FLEET_BMC_NETWORKS: %w", err)
	}
	return networks, nil
}

// enrolledAccess is a Redfish site's access with its enrollment. The HTTPS
// boot diagnostic reads nothing of the enrollment, so it also runs for a
// Device absent from it, on the target its admitted snapshot names. Every
// other kind and method needs the enrollment.
func enrolledAccess(access site.RedfishAccess, enrollment redfish.Enrollment) site.RedfishAccess {
	targets := site.StaticTargets{}
	for _, target := range enrollment.Targets {
		targets[target.Device] = target
	}
	access.Targets, access.Snapshot = targets, httpsBootDiagnostic
	return access
}

// httpsBootDiagnostic reports a DeviceCommissioning whose plan runs the
// HTTPS boot diagnostic.
func httpsBootDiagnostic(assignment site.Assignment) bool {
	var spec ops.DeviceCommissioningSpec
	return assignment.Operation.Kind == "DeviceCommissioning" && json.Unmarshal(assignment.Inputs, &spec) == nil && spec.Plan.Content.BurnIn.Method == ops.HTTPSBootDiagnostic
}

// hardwareLabProbe is the loopback store probe of a hardware site the
// simulated acceptance runs against its lab BMC. It serves only with
// --lab-store-probe, and a hardware site has no boot listener to probe.
func hardwareLabProbe(enabled bool, store *site.Store, results *site.Results) []func() error {
	if !enabled {
		return nil
	}
	return []func() error{func() error {
		return serveProbe(store, results, func(string, []string) (string, error) {
			return "", errors.New("a hardware site serves no network boot")
		})
	}}
}

// redfishKinds are the workers a Redfish site runs. Power runs only over
// Redfish: the local VM site has no BMC, so it refuses a power operation as
// an unsupported kind with nothing sent.
func redfishKinds(work redfishwork.Config, burnIn string, httpsBoot *redfishwork.HTTPSBoot) map[string]site.Kind {
	return map[string]site.Kind{"DeviceInstallation": redfishwork.Installation{Config: work}, "DeviceWipe": redfishwork.Wipe{Config: work},
		"DeviceCommissioning":  redfishwork.Commissioning{Config: work, BurnInDigest: burnIn, HTTPSBoot: httpsBoot},
		"DevicePowerOperation": powerwork.Power{}, bmcwork.Kind: bmcwork.Reset{}}
}

// serveProbe answers the lab's questions about the site's store, on
// loopback only: the closed-boot probe, and a Device's fences, journal and
// stored results. check probes the boot listener at an origin and returns a
// one-line summary that names no capability URL.
func serveProbe(store *site.Store, results *site.Results, check func(origin string, extraMACs []string) (string, error)) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /lab/boot-denials", func(w http.ResponseWriter, request *http.Request) {
		origin, err := redfish.ParseBootOrigin(request.URL.Query().Get("origin"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		summary, err := check(origin, request.URL.Query()["extra-mac"])
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		fmt.Fprintln(w, summary)
	})
	mux.HandleFunc("GET /lab/store", func(w http.ResponseWriter, request *http.Request) {
		view, err := storeView(store, results, request.URL.Query().Get("device"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(view)
	})
	server := &http.Server{Addr: probeAddress, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 2 * time.Minute}
	return server.ListenAndServe()
}

// labStore is what the lab reads of one Device in the site's store: its
// fence, its journal without step payloads, its stored results, and its
// boot and media window records without their tokens. It carries no
// credential, bootstrap payload or config medium.
type labStore struct {
	Device  string        `json:"device"`
	Fence   int64         `json:"fence"`
	Journal []site.Entry  `json:"journal"`
	Results []site.Stored `json:"results"`
	// Records are the Device's records by collection and name.
	Records map[string]map[string]map[string]json.RawMessage `json:"records"`
	// Kept counts the records the site still holds in collections the lab
	// may count and never read.
	Kept map[string]int `json:"kept"`
}

// labRecords are the collections the lab reads, and labSecrets the fields
// it never does. labCounted are counted only.
var (
	labRecords = []string{"vmboot", "boot", "media"}
	labSecrets = []string{"token", "seed"}
	labCounted = []string{"mediacfg", "httpsinstall", "httpsburnin"}
)

func storeView(store *site.Store, results *site.Results, device string) (labStore, error) {
	view := labStore{Device: device, Journal: []site.Entry{}, Results: []site.Stored{}, Records: map[string]map[string]map[string]json.RawMessage{}, Kept: map[string]int{}}
	var err error
	if view.Fence, err = store.Peek(device); err != nil {
		return view, err
	}
	journal, err := store.Journal(device)
	if err != nil {
		return view, err
	}
	for _, entry := range journal {
		entry.Payload = nil
		view.Journal = append(view.Journal, entry)
	}
	pending, err := results.Pending()
	if err != nil {
		return view, err
	}
	for _, stored := range pending {
		if stored.Device == device {
			view.Results = append(view.Results, stored)
		}
	}
	for _, collection := range labRecords {
		records, err := store.Records(collection)
		if err != nil {
			return view, err
		}
		view.Records[collection] = map[string]map[string]json.RawMessage{}
		for _, record := range records {
			if record.Device != device {
				continue
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(record.Data, &fields); err != nil {
				return view, errors.New("a stored record is unreadable")
			}
			for _, secret := range labSecrets {
				delete(fields, secret)
			}
			view.Records[collection][record.Name] = fields
		}
	}
	for _, collection := range labCounted {
		records, err := store.Records(collection)
		if err != nil {
			return view, err
		}
		for _, record := range records {
			if record.Device == device {
				view.Kept[collection]++
			}
		}
	}
	return view, nil
}

// labGet asks the site process in this Pod a lab question and prints its
// answer.
func labGet(path string, query url.Values) error {
	response, err := (&http.Client{Timeout: 2 * time.Minute}).Get("http://" + probeAddress + path + "?" + query.Encode())
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return errors.New(strings.TrimSpace(string(body)))
	}
	fmt.Print(string(body))
	return nil
}

// storeState prints what the site process in this Pod holds for a Device:
// its fences, its journal without payloads, and its stored results.
func storeState(device string) error {
	if device == "" {
		return errors.New("store needs --device")
	}
	return labGet("/lab/store", url.Values{"device": {device}})
}

// bootDenials asks the site process in this Pod to probe that every closed
// boot admission in its store is denied at origin, and prints its summary.
func bootDenials(origin, extraMAC string) error {
	if _, err := redfish.ParseBootOrigin(origin); err != nil {
		return err
	}
	query := url.Values{"origin": {origin}}
	if extraMAC != "" {
		query.Set("extra-mac", extraMAC)
	}
	return labGet("/lab/boot-denials", query)
}

// feedEnrollment is the enrollment the DHCP reservation feed serves. Only a
// site whose enrollment has synced DHCP and declares network boot has a
// feed. The defaults, static DHCP and no declaration, leave DHCP to the site
// and start no feed, and a site that declares only virtual media never
// network-boots, so it starts none either.
func feedEnrollment(raw, declaration []byte) (redfish.Enrollment, error) {
	enrollment, err := redfish.ParseEnrollment(raw)
	if err != nil {
		return redfish.Enrollment{}, err
	}
	if enrollment.DHCP != redfish.DHCPSynced {
		return redfish.Enrollment{}, errors.New("the DHCP reservation feed serves only a site whose enrollment has synced DHCP")
	}
	offered, err := custody.ParseOffered(declaration)
	if err != nil {
		return redfish.Enrollment{}, fmt.Errorf("the site enrollment's delivery declaration: %w", err)
	}
	if !custody.NetworkBootOffered(offered) {
		return redfish.Enrollment{}, errors.New("the DHCP reservation feed serves only a site whose enrollment declares network boot")
	}
	return enrollment, nil
}

// httpsBootConfig is the site's HTTPS boot diagnostic endpoint, or nil when
// FLEET_HTTPS_BOOT_URL is unset. Every value is public except the evidence
// token, which stays in its file and is read per request.
func httpsBootConfig(getenv func(string) string) (*redfishwork.HTTPSBoot, error) {
	raw := getenv("FLEET_HTTPS_BOOT_URL")
	if raw == "" {
		return nil, nil
	}
	bootURL, err := httpsboot.ParseBootURL(raw)
	if err != nil {
		return nil, err
	}
	digest := getenv("FLEET_HTTPS_BOOT_LOADER_DIGEST")
	if len(digest) != len("sha256:")+64 || !strings.HasPrefix(digest, "sha256:") || strings.Trim(digest[len("sha256:"):], "0123456789abcdef") != "" {
		return nil, errors.New("FLEET_HTTPS_BOOT_LOADER_DIGEST must be sha256:<64 lowercase hex>")
	}
	root, err := os.ReadFile(getenv("FLEET_HTTPS_BOOT_ROOT_FILE"))
	if err != nil {
		return nil, errors.New("FLEET_HTTPS_BOOT_ROOT_FILE must name the loader's PEM root")
	}
	fingerprint, err := httpsboot.RootFingerprint(root)
	if err != nil {
		return nil, err
	}
	source, err := netip.ParseAddr(getenv("FLEET_HTTPS_BOOT_SOURCE"))
	if err != nil || !source.Is4() {
		return nil, errors.New("FLEET_HTTPS_BOOT_SOURCE must be the Device's IPv4 boot address")
	}
	trust := redfishwork.FirmwareTrust(getenv("FLEET_HTTPS_BOOT_TRUST"))
	if trust != redfishwork.TrustEnrolled && trust != redfishwork.TrustUnenrolledControl {
		return nil, errors.New("FLEET_HTTPS_BOOT_TRUST must be Enrolled or UnenrolledControl")
	}
	evidence, err := httpsboot.NewEvidenceClient(getenv("FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN"), bootURL.Addr, root, getenv("FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE"), 15*time.Second)
	if err != nil {
		return nil, err
	}
	device := getenv("FLEET_HTTPS_BOOT_DEVICE")
	if device == "" {
		return nil, errors.New("FLEET_HTTPS_BOOT_DEVICE must name the one Device the diagnostic serves")
	}
	return &redfishwork.HTTPSBoot{Device: device, BootURL: bootURL, LoaderDigest: digest, RootPEM: string(root), RootSHA256: fingerprint, Trust: trust, Source: source, Evidence: evidence}, nil
}
