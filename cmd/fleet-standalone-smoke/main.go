// fleet-standalone-smoke runs the standalone smoke test's phases, and the
// coordinator process the phases rely on, in one kind cluster.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
	"go.datum.net/fleet/internal/site/siteapi"
	"go.datum.net/fleet/internal/staging"
	"go.datum.net/fleet/internal/standalone"
)

const (
	providerPrincipal = "system:serviceaccount:fleet-system:fleet-standalone-smoke"
	releasePrincipal  = "system:serviceaccount:fleet-system:fleet-release-controller"
)

func main() {
	options := standalone.DefaultOptions()
	var phase, coordinatorToken, releaseToken, siteURL, siteToken, siteName, devices, projectorToken, authorToken, operatorToken string
	var customerToken, relayCA, connector, enrollmentFile string
	flag.StringVar(&phase, "phase", "", "required: commission, allocate, install, reinstall, session, release, or coordinate")
	flag.StringVar(&projectorToken, "projector-token-file", "", "the capacity projector's ServiceAccount token (coordinate)")
	flag.StringVar(&authorToken, "plan-author-token-file", "", "the plan author's ServiceAccount token (commission)")
	flag.StringVar(&operatorToken, "operator-token-file", "", "the commissioning operator's ServiceAccount token (commission)")
	flag.StringVar(&coordinatorToken, "coordinator-token-file", "", "the custody coordinator's ServiceAccount token (phases)")
	flag.StringVar(&releaseToken, "release-token-file", "", "the release controller's ServiceAccount token (phases)")
	flag.StringVar(&siteURL, "site-url", "http://fleet-simulator:8080", "the simulator site's API (coordinate, session)")
	flag.StringVar(&siteToken, "site-token-file", "", "the simulator site's bearer token (coordinate, session)")
	flag.StringVar(&siteName, "site", "simulator", "the simulator site's name (coordinate, session)")
	flag.StringVar(&devices, "devices", "synthetic-device-central-01", "comma-separated Devices the site serves (coordinate, session)")
	flag.StringVar(&customerToken, "customer-token-file", "", "the session customer's ServiceAccount token (session)")
	flag.StringVar(&relayCA, "relay-ca-file", "", "PEM roots that trust the BMC session relay (session)")
	flag.StringVar(&connector, "connector", "/datumctl-metal", "the datumctl-metal plugin binary (session)")
	flag.StringVar(&enrollmentFile, "enrollment-file", "", "the simulator site's enrollment, whose BMC details a customer must never see (session)")
	flag.StringVar(&options.ProviderNamespace, "provider-namespace", options.ProviderNamespace, "synthetic provider namespace")
	flag.StringVar(&options.FirstNamespace, "first-namespace", options.FirstNamespace, "first consumer namespace stand-in")
	flag.StringVar(&options.SecondNamespace, "second-namespace", options.SecondNamespace, "second consumer namespace stand-in")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	config := ctrl.GetConfigOrDie()
	registry, err := custody.DefaultRegistry()
	must(err)
	if phase == "coordinate" {
		must(coordinate(ctx, config, registry, options.ProviderNamespace, siteName, siteURL, siteToken, projectorToken, strings.Split(devices, ",")))
		return
	}
	if coordinatorToken == "" || releaseToken == "" {
		must(errors.New("phases need the coordinator and release controller token files"))
	}
	provider, err := newClient(config)
	must(err)
	coordinatorConfig, releaseConfig := withToken(config, coordinatorToken), withToken(config, releaseToken)
	coordinatorClient, err := newClient(coordinatorConfig)
	must(err)
	releaseClient, err := newClient(releaseConfig)
	must(err)
	providerCreator, err := allocation.Creator(ctx, config)
	must(err)
	releaseCreator, err := allocation.Creator(ctx, releaseConfig)
	must(err)
	offers := &capacity.Projector{Reader: provider, Namespace: options.ProviderNamespace, Cleaning: capacity.Policies(provider, options.ProviderNamespace)}
	allocator := &allocation.Allocator{
		Provider: provider, ProviderCreator: providerCreator,
		Releaser: releaseClient, ReleaseCreator: releaseCreator,
		Custody:   &custody.Coordinator{Client: coordinatorClient, Registry: registry, Config: custody.Config{Namespace: options.ProviderNamespace, Principals: principals()}},
		Namespace: options.ProviderNamespace,
		Capacity:  offers,
		// The fixture Device's boot NIC and the simulator's one enrolled disk.
		BootInterface: "primary", TargetDisks: []string{"disk-0"},
		Sites: simulatorOffer{site: siteName},
	}
	runner := standalone.Runner{Client: provider, Allocator: allocator, Options: options}
	if phase == standalone.PhaseCommission {
		runner.Staff, err = staff(ctx, config, authorToken, operatorToken)
		must(err)
	}
	if phase == standalone.PhaseSession {
		// The session phase runs a controller, which logs through
		// controller-runtime.
		ctrl.SetLogger(zap.New())
		runner.Session, err = session(config, siteName, siteURL, siteToken, strings.Split(devices, ","), customerToken, relayCA, connector, enrollmentFile)
		must(err)
	}
	must(runner.Run(ctx, phase))
	fmt.Printf("standalone synthetic smoke phase %s completed\n", phase)
}

// simulatorOffer is the phases' view of the simulator site, which declares
// only network boot. The phases hold no site credential, so they do not
// read the declaration; the coordinator reads it from the site's API and
// refuses an installation recording any other method.
type simulatorOffer struct{ site string }

func (s simulatorOffer) Serving(*inventory.Device) []string { return []string{s.site} }

func (s simulatorOffer) Fence(context.Context, string, *inventory.Device) (custody.SiteFence, bool, error) {
	return custody.SiteFence{}, false, nil
}

// ReleaseWipe reports what the simulator site wipes: its runner has a
// DeviceWipe worker that is always on.
func (s simulatorOffer) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	return simwork.Wipe{}.WipeCapability(), nil
}

// PublicUserData reports that the simulator site carries none: its installer
// ignores the field.
func (s simulatorOffer) PublicUserData(context.Context, string, *inventory.Device) (bool, error) {
	return false, nil
}

// InternetSSH reports that the simulator site's servers cannot be reached: they
// are not real.
func (s simulatorOffer) InternetSSH(context.Context, string, *inventory.Device) (bool, error) {
	return false, nil
}

func (s simulatorOffer) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return custody.NetworkBootOnly, true, nil
}

// session is the session phase's setup. The phase acts as fleet-manager's
// session controller, which reads the site's relay endpoint with the site's
// credential, and as the customer, whose connector holds only its own token.
func session(config *rest.Config, siteName, siteURL, tokenFile string, devices []string, customerToken, relayCA, connector, enrollmentFile string) (*standalone.Session, error) {
	if tokenFile == "" || customerToken == "" || relayCA == "" || enrollmentFile == "" {
		return nil, errors.New("session needs the site token, the customer token, the relay CA and the site enrollment")
	}
	sites, err := simulatorSites(siteName, siteURL, tokenFile, devices)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(enrollmentFile)
	if err != nil {
		return nil, err
	}
	var enrollment fixture.Enrollment
	if err := json.Unmarshal(data, &enrollment); err != nil {
		return nil, err
	}
	// The customer's session never shows the BMC, its key or the server's
	// identity.
	var forbidden []string
	for _, target := range enrollment {
		if endpoint, err := url.Parse(target.BMCEndpoint); err == nil && endpoint.Hostname() != "" {
			forbidden = append(forbidden, endpoint.Hostname())
		}
		forbidden = append(forbidden, target.BMCEndpoint, target.BMCPublicKeySHA256, target.SystemUUID, target.BootMACAddress)
	}
	scheme, err := newScheme()
	if err != nil {
		return nil, err
	}
	return &standalone.Session{Config: config, Scheme: scheme, Gateways: staging.SiteGateways{Sites: sites}, Connector: connector,
		CustomerToken: customerToken, RelayCA: relayCA, Forbidden: forbidden}, nil
}

// simulatorSites routes the Devices to the simulator site.
func simulatorSites(siteName, siteURL, tokenFile string, devices []string) (*delivery.Sites, error) {
	remote, err := siteapi.NewClient(siteURL, func() (string, error) { return readToken(tokenFile) }, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	sites := &delivery.Sites{Sites: map[string]delivery.Site{siteName: remote}, Devices: map[string]string{}}
	for _, device := range devices {
		if device = strings.TrimSpace(device); device != "" {
			sites.Devices[device] = siteName
		}
	}
	return sites, nil
}

// coordinate is the coordinator process: the custody loop with the simulator
// as the only site.
func coordinate(ctx context.Context, config *rest.Config, registry *custody.Registry, namespace, siteName, siteURL, tokenFile, projectorToken string, devices []string) error {
	if tokenFile == "" || projectorToken == "" {
		return errors.New("coordinate needs the site and capacity projector token files")
	}
	projectorClient, err := newClient(withToken(config, projectorToken))
	if err != nil {
		return err
	}
	api, err := newClient(config)
	if err != nil {
		return err
	}
	sites, err := simulatorSites(siteName, siteURL, tokenFile, devices)
	if err != nil {
		return err
	}
	coordinator := &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: namespace, Principals: principals()}}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	projector := &capacity.Projector{Reader: projectorClient, Writer: projectorClient, Namespace: namespace, Cleaning: capacity.Policies(projectorClient, namespace)}
	loop := &delivery.Loop{Client: api, Coordinator: coordinator, Namespace: namespace, Capacity: projector, Courier: &delivery.Courier{Client: api, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: namespace},
		OnError: func(err error) { logger.Info("coordinator pass incomplete", "error", err.Error()) }}
	logger.Info("custody coordinator running", "namespace", namespace, "site", siteName)
	return loop.Run(ctx)
}

// staff returns the commissioning phase's three people, each with their own
// token.
func staff(ctx context.Context, config *rest.Config, author, operator string) (*standalone.Staff, error) {
	if author == "" || operator == "" {
		return nil, errors.New("commission needs the plan author and operator token files")
	}
	out := &standalone.Staff{}
	for _, person := range []struct {
		token   string
		client  *client.Client
		creator *ops.Creator
	}{{author, &out.Author, &out.AuthorCreator}, {operator, &out.Operator, &out.OperatorCreator}} {
		personConfig := withToken(config, person.token)
		api, err := newClient(personConfig)
		if err != nil {
			return nil, err
		}
		creator, err := allocation.Creator(ctx, personConfig)
		if err != nil {
			return nil, err
		}
		*person.client, *person.creator = api, creator
	}
	return out, nil
}

func principals() custody.Principals {
	return custody.Principals{custody.CreatorMetalProvider: {{Username: providerPrincipal}}, custody.CreatorReleaseController: {{Username: releasePrincipal}}}
}

func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, fleetv1.AddToScheme, providerv1.AddToScheme, inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}

func newClient(config *rest.Config) (client.Client, error) {
	scheme, err := newScheme()
	if err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}

// withToken is the in-cluster config authenticated as another
// ServiceAccount.
func withToken(config *rest.Config, tokenFile string) *rest.Config {
	copied := rest.AnonymousClientConfig(config)
	copied.BearerTokenFile = tokenFile
	return copied
}

func readToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", errors.New("the token must be one nonempty line")
	}
	return token, nil
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
