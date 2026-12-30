package main

import (
	"context"
	"errors"
	"flag"
	"os"

	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/controller"
	eventmanager "go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/staging"
	"go.datum.net/fleet/internal/tenancy"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
)

// leaseName is the fleet-manager's host-cluster leader lease.
const leaseName = "fleet-manager.fleet.datumapis.com"

type managerFlags struct {
	configPath, leaderElectionNamespace string
	metricsAddress                      string
	physicalConfig                      string
	physicalCatalog                     bool
	physicalLifecycle                   bool
	physicalUnverifiedHandoff           bool
	managementSessions                  bool
	hardwareTelemetryConfigPath         string

	syntheticStaging                                     bool
	syntheticProviderURL, syntheticTokenFile             string
	syntheticProviderProjectName                         string
	syntheticCoordinatorCertDir, syntheticReleaseCertDir string
	syntheticProjectorCertDir                            string
	syntheticEnrollmentFile, syntheticDeviceNamespace    string

	bootstrapDigestKeyFile string
	bootstrapPayloads      bool

	uuidCompleterKubeconfig, uuidCompleterProject string
}

func bindFlags(flags *flag.FlagSet) *managerFlags {
	f := &managerFlags{}
	flags.BoolVar(&f.physicalCatalog, "physical-catalog-publication", false, "publish the physical staging provider's granted catalog without synthetic customer lifecycle handlers (requires --physical-site-config)")
	flags.BoolVar(&f.physicalLifecycle, "physical-customer-lifecycle", false, "serve consumer projects' Machines and Installations on the physical site: bind a Machine to capacity its project is granted, and install on the boot interface and disk that capacity names (requires --physical-catalog-publication)")
	flags.BoolVar(&f.managementSessions, "management-sessions", false, "admit consumer projects' MachineManagementSessions, create their DeviceManagementSessions, and give each ready session the relay endpoint its site reports; the site must run the session gateway (requires --physical-customer-lifecycle or --synthetic-staging)")
	flags.BoolVar(&f.physicalUnverifiedHandoff, "physical-unverified-handoff", false, "bind a physical server that nobody has held yet without a verified wipe, and admit its installations; a server with an earlier holder needs the wipe all the same (requires --physical-customer-lifecycle)")
	flags.StringVar(&f.physicalConfig, "physical-site-config", "", "YAML file naming the cell reached through the hub, which serves every Device no other site names, and any further cells that serve the Devices installed in named facilities")
	flags.StringVar(&f.metricsAddress, "metrics-bind-address", ":8080", "address the manager serves controller-runtime metrics on, over plain HTTP; 0 disables them")
	flags.StringVar(&f.configPath, "config", "", "path to the FleetManager configuration file (authority and project discovery)")
	flags.StringVar(&f.hardwareTelemetryConfigPath, "hardware-telemetry-config", "", "optional hardware telemetry desired-configuration JSON file; disabled when omitted")
	flags.StringVar(&f.leaderElectionNamespace, "leader-election-namespace", "", "management-cluster namespace for the leader lease")
	flags.BoolVar(&f.syntheticStaging, "synthetic-staging", false, "enable the explicit non-production synthetic allocation integration for every engaged consumer project")
	flags.StringVar(&f.syntheticProviderURL, "synthetic-provider-url", "http://127.0.0.1:8080", "synthetic provider runtime URL")
	flags.StringVar(&f.syntheticTokenFile, "synthetic-provider-token-file", "", "file containing the synthetic provider site's bearer token")
	flags.StringVar(&f.syntheticCoordinatorCertDir, "synthetic-coordinator-client-cert-dir", "", "directory holding the custody coordinator's Milo client certificate as tls.crt and tls.key")
	flags.StringVar(&f.syntheticReleaseCertDir, "synthetic-release-client-cert-dir", "", "directory holding the release controller's Milo client certificate as tls.crt and tls.key")
	flags.StringVar(&f.syntheticProjectorCertDir, "synthetic-projector-client-cert-dir", "", "directory holding the capacity projector's Milo client certificate as tls.crt and tls.key")
	flags.StringVar(&f.syntheticEnrollmentFile, "synthetic-site-enrollment-file", "", "JSON enrollment of the Devices the synthetic provider site serves")
	flags.StringVar(&f.syntheticDeviceNamespace, "synthetic-device-namespace", "default", "namespace of the Devices, capacities and allocations in the provider project")
	flags.StringVar(&f.syntheticProviderProjectName, "synthetic-provider-project-name", "", "provider project whose offerings and assignments synthetic staging publishes and allocates from")
	flags.StringVar(&f.bootstrapDigestKeyFile, "bootstrap-digest-key-file", "", "file holding the coordinator's bootstrap digest key as 64 hexadecimal characters; without it, an installation that names a bootstrap Secret is refused")
	flags.BoolVar(&f.bootstrapPayloads, "bootstrap-payloads", false, "carry bootstrap payloads through the hub to the physical cell, and admit installations that name a bootstrap Secret; the cell's site must run with --bootstrap-payloads too. The hub then also reports that it carries payloads, so customer installations with a sealed seed (spec.bootstrap) are admitted and delivered to the cell instead of refused at admission. A customer Installation that names a Secret in spec.bootstrapConfigRef is refused either way")
	flags.StringVar(&f.uuidCompleterKubeconfig, "uuid-completer-kubeconfig", "", "Milo kubeconfig of the UUID completer's own identity; with --uuid-completer-project it copies the system UUID discovery observed into Devices that record none; off when omitted")
	flags.StringVar(&f.uuidCompleterProject, "uuid-completer-project", "", "provider project whose Devices the UUID completer completes (requires --uuid-completer-kubeconfig)")
	return f
}

var errFlags = errors.New("invalid fleet-manager flags")

// validate checks flag combinations before any cluster is contacted.
func (f *managerFlags) validate() error {
	if f.configPath == "" || f.leaderElectionNamespace == "" {
		return errors.Join(errFlags, errors.New("--config and --leader-election-namespace are required"))
	}
	if (f.uuidCompleterKubeconfig == "") != (f.uuidCompleterProject == "") {
		return errors.Join(errFlags, errors.New("--uuid-completer-kubeconfig and --uuid-completer-project are required together"))
	}
	if f.uuidCompleterProject != "" && len(validation.IsDNS1123Subdomain(f.uuidCompleterProject)) != 0 {
		return errors.Join(errFlags, errors.New("--uuid-completer-project must be a project name"))
	}
	if f.physicalConfig != "" && f.syntheticStaging {
		return errors.Join(errFlags, errors.New("synthetic lifecycle decisions cannot serve a physical site"))
	}
	if f.physicalLifecycle && (!f.physicalCatalog || f.syntheticStaging) {
		return errors.Join(errFlags, errors.New("--physical-customer-lifecycle requires --physical-catalog-publication without --synthetic-staging"))
	}
	if f.managementSessions && !f.physicalLifecycle && !f.syntheticStaging {
		return errors.Join(errFlags, errors.New("--management-sessions requires --physical-customer-lifecycle or --synthetic-staging"))
	}
	if f.physicalUnverifiedHandoff && !f.physicalLifecycle {
		return errors.Join(errFlags, errors.New("--physical-unverified-handoff requires --physical-customer-lifecycle"))
	}
	if f.physicalCatalog && f.physicalConfig == "" {
		return errors.Join(errFlags, errors.New("--physical-catalog-publication requires --physical-site-config without --synthetic-staging"))
	}
	if !f.syntheticStaging {
		if f.syntheticProviderProjectName != "" || f.syntheticTokenFile != "" || f.syntheticCoordinatorCertDir != "" || f.syntheticReleaseCertDir != "" || f.syntheticProjectorCertDir != "" || f.syntheticEnrollmentFile != "" {
			return errors.Join(errFlags, errors.New("synthetic flags require --synthetic-staging"))
		}
		return nil
	}
	if f.syntheticTokenFile == "" || f.syntheticProviderProjectName == "" || f.syntheticCoordinatorCertDir == "" || f.syntheticReleaseCertDir == "" || f.syntheticProjectorCertDir == "" || f.syntheticEnrollmentFile == "" {
		return errors.Join(errFlags, errors.New("--synthetic-staging requires the provider site token, the coordinator, release controller and capacity projector client certificates, the site enrollment, and --synthetic-provider-project-name"))
	}
	return nil
}

func main() {
	flags := bindFlags(flag.CommandLine)
	zapOptions := zap.Options{Development: false}
	zapOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOptions)))
	must(flags.validate())
	cfg, err := projectdiscovery.LoadConfig(flags.configPath)
	must(err)
	telemetryConfig, err := eventmanager.LoadHardwareTelemetryConfig(flags.hardwareTelemetryConfigPath, cfg.AuthorityID)
	must(err)

	scheme := runtime.NewScheme()
	must(clientgoscheme.AddToScheme(scheme))
	must(fleetv1.AddToScheme(scheme))
	must(providerv1.AddToScheme(scheme))
	must(inventory.AddToScheme(scheme))
	must(ops.AddToScheme(scheme))
	must(networkingv1.AddToScheme(scheme))
	must(locationsv1alpha1.AddToScheme(scheme))
	must(quotav1alpha1.AddToScheme(scheme))
	must(resourcemanagerv1alpha1.AddToScheme(scheme))
	must(servicesv1alpha1.AddToScheme(scheme))
	hostConfig, err := rest.InClusterConfig()
	must(err)
	selection, err := projectdiscovery.Select(cfg, scheme)
	must(err)
	rootMiloClient, err := ctrlclient.New(selection.RootConfig, ctrlclient.Options{Scheme: scheme})
	must(err)
	ctx := ctrl.SetupSignalHandler()

	// Every engaged project's identity is read from Milo when it engages and
	// re-verified before every reconcile; it is never configuration.
	resolve := func(ctx context.Context, name multicluster.ClusterName) (controller.ProjectIdentity, error) {
		return eventmanager.ResolveProjectIdentity(ctx, rootMiloClient, cfg.AuthorityID, string(name))
	}
	verifierFor := func(expected controller.ProjectIdentity) eventmanager.ProjectVerifier {
		return eventmanager.ProjectVerifierFunc(func(ctx context.Context, project controller.ProjectIdentity) error {
			current, err := eventmanager.ResolveProjectIdentity(ctx, rootMiloClient, cfg.AuthorityID, expected.RouteName)
			if err != nil || current != expected || project != expected {
				return eventmanager.ErrProjectIdentityUnavailable
			}
			return nil
		})
	}
	projects := eventmanager.NewProjects(resolve, verifierFor)
	mgr, tracker, err := projectdiscovery.NewManager(hostConfig, selection.Provider, ctrl.Options{Scheme: scheme, Cache: eventmanager.ProjectCacheOptions(), LeaderElection: true, LeaderElectionID: leaseName, LeaderElectionNamespace: flags.leaderElectionNamespace, HealthProbeBindAddress: ":8081", Metrics: metricsserver.Options{BindAddress: flags.metricsAddress}}, projects.Aware)
	must(err)
	for _, runnable := range selection.LocalRunnables {
		must(mgr.GetLocalManager().Add(runnable))
	}
	// Off unless --hardware-telemetry-config names a file.
	must(eventmanager.SetupHardwareTelemetry(mgr.GetLocalManager(), selection.RootConfig, selection.ProjectConfig, telemetryConfig))
	setupOptions := eventmanager.SetupOptions{HandlersFor: eventmanager.DefaultHandlers}

	var physical *physicalSite
	if flags.physicalConfig != "" {
		physical, err = readPhysicalSite(flags.physicalConfig)
		must(err)
	}
	if flags.syntheticStaging || physical != nil {
		providerName := flags.syntheticProviderProjectName
		if physical != nil {
			providerName = physical.ProviderProject
		}
		providerProject, err := eventmanager.ResolveProjectIdentity(ctx, rootMiloClient, cfg.AuthorityID, providerName)
		must(err)
		providerConfig, err := projectdiscovery.ProjectRESTConfig(selection.ProjectConfig, providerProject.RouteName)
		must(err)
		allocator, loop, discover, releaseConfig, err := providerCustody(ctx, scheme, providerConfig, flags, physical, customers(selection.Discovery))
		must(err)
		// Both need the leader lease: one coordinator writes custody.
		if physical != nil {
			loop.VerifyProvider = func(ctx context.Context) error {
				return verifierFor(providerProject).VerifyProject(ctx, providerProject)
			}
		}
		must(mgr.GetLocalManager().Add(manager.RunnableFunc(loop.Run)))
		if flags.syntheticStaging || flags.physicalCatalog {
			providerCluster, err := ctrlcluster.New(providerConfig, func(options *ctrlcluster.Options) {
				options.Scheme = scheme
				options.Cache = eventmanager.ProjectCacheOptions()
			})
			must(err)
			verifier := verifierFor(providerProject)
			must(staging.SetupPublisher(mgr, projects, providerCluster, staging.PublisherOptions{ProviderProject: providerProject, ProviderVerifier: verifier}))
			if flags.syntheticStaging {
				must(mgr.GetLocalManager().Add(manager.RunnableFunc(discover)))
			}
			if allocator != nil {
				setupOptions.ProviderProject, setupOptions.ProviderCluster, setupOptions.ProviderVerifier = providerProject, providerCluster, verifier
				must(staging.SetupReclaim(ctx, mgr.GetLocalManager(), providerCluster, allocator))
				// The recoverer reads recoveries and wipes as the release
				// controller, which writes them.
				// A recovery reads a Machine live to tell whether its
				// release was asked for.
				allocator.Machines = staging.MachineReleases(projects)
				releaseCluster, err := ctrlcluster.New(releaseConfig, func(options *ctrlcluster.Options) {
					options.Scheme = scheme
					options.Cache = eventmanager.ProjectCacheOptions()
				})
				must(err)
				// A release wipe's progress wakes the Machine it erases.
				setupOptions.ReleaseCluster = releaseCluster
				must(staging.SetupRecovery(ctx, mgr.GetLocalManager(), providerCluster, releaseCluster, allocator,
					&staging.Departures{Customers: customers(selection.Discovery), Consumers: miloProjects{reader: rootMiloClient}}))
				// A free server's wipe request shares the recoverer's cache.
				must(staging.SetupWipeRequests(ctx, mgr.GetLocalManager(), providerCluster, releaseCluster, allocator))
				must(staging.SetupOrphans(mgr, projects, providerCluster, allocator))
				template := staging.Handler{Allocator: allocator, Provider: providerCluster.GetClient(), ProviderLive: providerCluster.GetAPIReader(), ProviderProject: providerProject}
				// A session's route and pin come from its operation; its relay
				// URL is the endpoint the serving site reports.
				template.ServeSessions = flags.managementSessions
				template.Gateways = staging.SiteGateways{Sites: loop.Courier}
				if flags.physicalLifecycle {
					// A physical site runs the power worker.
					template.ServePower = true
					// The publication record is the project's entitlement to
					// an image, and Milo authorized the Installation's create.
					template.Images = &catalog.Catalog{Provider: allocator.Provider, Publisher: tenancy.Project(providerProject.RouteName), Namespace: allocator.Namespace,
						Authorize: func(context.Context, *fleetv1.Installation, *fleetv1.MachineImage, *fleetv1.MachineImage) error {
							return nil
						}}
				}
				setupOptions.HandlersFor = staging.ConsumerHandlers(eventmanager.DefaultHandlers, template)
			} else {
				must(mgr.GetLocalManager().Add(providerCluster))
			}
		}
	}
	must(eventmanager.Setup(ctx, mgr, projects, setupOptions))
	must(startUUIDCompleter(mgr.GetLocalManager(), flags, cfg))
	// Readiness reflects discovery and cache health only. It never depends on
	// a provider integration, and passing it enables no lifecycle effect.
	must(projectdiscovery.AddHealthChecks(mgr, selection.Discovery, tracker))

	group, ctx := errgroup.WithContext(ctx)
	for _, runnable := range selection.SideRunnables {
		group.Go(func() error { return ignoreCanceled(runnable.Start(ctx)) })
	}
	group.Go(func() error { return ignoreCanceled(mgr.Start(ctx)) })
	must(group.Wait())
}

func ignoreCanceled(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func must(err error) {
	if err != nil {
		ctrl.Log.Error(err, "fleet manager failed")
		os.Exit(1)
	}
}
