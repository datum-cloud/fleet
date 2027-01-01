package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmcrecovery"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/serverstatus"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/siteapi"
)

// syntheticSite is the synthetic provider: the simulator site.
const syntheticSite = "synthetic-provider"

// providerCustody also returns the release controller's connection, which
// the recoverer watches recoveries and wipes with.
func providerCustody(ctx context.Context, scheme *runtime.Scheme, providerConfig *rest.Config, flags *managerFlags, physical *physicalSite, customers serverstatus.Customers) (*allocation.Allocator, *delivery.Loop, func(context.Context) error, *rest.Config, error) {
	namespace, coordinatorDir, releaseDir, projectorDir := flags.syntheticDeviceNamespace, flags.syntheticCoordinatorCertDir, flags.syntheticReleaseCertDir, flags.syntheticProjectorCertDir
	if physical != nil {
		namespace, coordinatorDir, releaseDir, projectorDir = physical.DeviceNamespace, physical.CoordinatorCertDir, physical.ReleaseCertDir, physical.ProjectorCertDir
	}
	coordinatorConfig, err := withClientCert(providerConfig, coordinatorDir)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("custody coordinator credential: %w", err)
	}
	releaseConfig, err := withClientCert(providerConfig, releaseDir)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("release controller credential: %w", err)
	}
	projectorConfig, err := withClientCert(providerConfig, projectorDir)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("capacity projector credential: %w", err)
	}
	clients := make([]ctrlclient.Client, 4)
	for index, config := range []*rest.Config{providerConfig, coordinatorConfig, releaseConfig, projectorConfig} {
		// Decisions read through to the API server, never a cache.
		if clients[index], err = ctrlclient.New(config, ctrlclient.Options{Scheme: scheme}); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	provider, coordinatorClient, releaseClient, projectorClient := clients[0], clients[1], clients[2], clients[3]
	providerCreator, err := allocation.Creator(ctx, providerConfig)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("identify the Metal provider: %w", err)
	}
	releaseCreator, err := allocation.Creator(ctx, releaseConfig)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("identify the release controller: %w", err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sites := delivery.NewSites()
	var enrollment fixture.Enrollment
	if flags.syntheticStaging {
		enrollment, err = readEnrollment(flags.syntheticEnrollmentFile)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		remote, err := siteapi.NewClient(flags.syntheticProviderURL, func() (string, error) { return readToken(flags.syntheticTokenFile) }, &http.Client{Timeout: 30 * time.Second})
		if err != nil {
			return nil, nil, nil, nil, err
		}
		var devices []string
		for device := range enrollment {
			deviceNamespace, name, _ := strings.Cut(device, "/")
			if deviceNamespace != namespace {
				return nil, nil, nil, nil, fmt.Errorf("enrolled Device %s is outside %s", device, namespace)
			}
			devices = append(devices, name)
		}
		if err := sites.Attach(syntheticSite, remote, devices...); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	if physical != nil {
		if err := physical.attach(sites, flags.bootstrapPayloads); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	principals := custody.Principals{
		custody.CreatorMetalProvider:     {{Username: providerCreator.Username, UID: providerCreator.UID}},
		custody.CreatorReleaseController: {{Username: releaseCreator.Username, UID: releaseCreator.UID}},
	}
	if err := principals.Validate(); err != nil {
		return nil, nil, nil, nil, err
	}
	log := ctrl.Log.WithName("custody")
	coordinator := &custody.Coordinator{Client: coordinatorClient, Registry: registry, Sites: sites, Config: custody.Config{Namespace: namespace, Principals: principals, AdmitBootstrapSecrets: flags.bootstrapPayloads, UnverifiedHandoff: flags.physicalUnverifiedHandoff},
		BootstrapKey: bootstrapDigestKey(flags.bootstrapDigestKeyFile, log)}

	// The capacity status must ask for a wipe exactly where the allocator
	// does, and withhold a server its site cannot wipe on release where the
	// allocator does.
	physicalHTTPS := flags.physicalLifecycle && !flags.syntheticStaging
	var allocationOnly func(string) bool
	if flags.syntheticStaging {
		// A Device the synthetic site does not enroll has no boot or install
		// inputs here. It is bound allocation-only, and only to the project
		// its capacity is reserved for.
		allocationOnly = func(name string) bool { _, ok := enrollment[namespace+"/"+name]; return !ok }
	}
	projector := &capacity.Projector{Reader: projectorClient, Writer: projectorClient, Namespace: namespace, Cleaning: capacity.Policies(projectorClient, namespace),
		PhysicalHTTPS: physicalHTTPS, AllocationOnly: allocationOnly, EarlierRuns: coordinator.CachedEarlierRuns}
	// Only where the manager binds servers does a release free them, so
	// only there is a server its site cannot wipe withheld.
	if flags.syntheticStaging || flags.physicalLifecycle {
		projector.Sites = sites
	}
	// The capacity projector's identity also writes the server summaries:
	// one writer of derived status, reading what it already reads plus the
	// allocations that name each server.
	summaries := &serverstatus.Projector{Reader: projectorClient, Writer: projectorClient, Namespace: namespace, Customers: customers, BurnInDigest: sites.BurnInDigest}
	loop := &delivery.Loop{Client: coordinatorClient, Coordinator: coordinator, Namespace: namespace, Capacity: projector, ServerStatus: summaries,
		Courier: &delivery.Courier{Client: coordinatorClient, Registry: registry, Coordinator: coordinator, Sites: sites, Namespace: namespace},
		OnError: func(err error) { log.Info("coordinator pass incomplete", "error", err.Error()) }}
	if physical != nil {
		loop.BMCs = &bmcrecovery.Recovery{Reader: coordinatorClient, Writer: releaseClient, Creator: releaseCreator, Namespace: namespace, Policies: physical.BMCRecovery,
			Serves: func(device *inventory.Device) bool {
				return slices.ContainsFunc(sites.Serving(device), func(cell string) bool { return slices.Contains(physical.cells(), cell) })
			}}
	}
	if !flags.syntheticStaging && !flags.physicalLifecycle {
		return nil, loop, nil, nil, nil
	}
	allocator := &allocation.Allocator{
		Provider: provider, ProviderCreator: providerCreator,
		Releaser: releaseClient, ReleaseCreator: releaseCreator,
		Custody: coordinator, Namespace: namespace,
		PhysicalHTTPS: physicalHTTPS,
		Capacity:      &capacity.Projector{Reader: provider, Namespace: namespace, Cleaning: capacity.Policies(provider, namespace), EarlierRuns: coordinator.CachedEarlierRuns},
		Sites:         sites,
	}
	if !flags.syntheticStaging {
		// A physical server's boot interface and target disk come from its
		// capacity. Capacity that names neither is bound allocation-only.
		allocator.UnverifiedHandoff = flags.physicalUnverifiedHandoff
		return allocator, loop, nil, releaseConfig, nil
	}
	allocator.AllocationOnly = allocationOnly
	// The synthetic site enrolls one boot NIC and one disk per Device.
	allocator.BootInterface, allocator.TargetDisks = "primary", []string{"disk-0"}
	// Synthetic staging has no BMC discovery. The manager writes fixture
	// discovery for the synthetic site's Devices instead.
	discover := func(ctx context.Context) error {
		fixture.Run(ctx, provider, enrollment, time.Minute, func(err error) { log.Info("fixture discovery incomplete", "error", err.Error()) })
		return nil
	}
	return allocator, loop, discover, releaseConfig, nil
}

// withClientCert is the Milo connection of config, the same endpoint and
// server CA, authenticated only by the client certificate in dir. The
// directory holds a cert-manager certificate Secret's tls.crt and tls.key.
// client-go rereads both files, so a renewed certificate is used without a
// restart; mount the whole Secret, never a subPath.
func withClientCert(config *rest.Config, dir string) (*rest.Config, error) {
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return nil, fmt.Errorf("load the client certificate in %s: %w", dir, err)
	}
	copied := rest.AnonymousClientConfig(config)
	copied.CertFile, copied.KeyFile = certFile, keyFile
	return copied, nil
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

// readEnrollment reads the Devices the synthetic site serves. The site may
// enroll none.
func readEnrollment(path string) (fixture.Enrollment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var enrollment fixture.Enrollment
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&enrollment); err != nil {
		return nil, err
	}
	return enrollment, nil
}

// bootstrapDigestKey reads the coordinator's bootstrap digest key. A key
// that is not configured, missing or unusable is no key: installations that
// name a bootstrap Secret are refused, and no other installation is
// affected, so the manager starts either way. The log names the file and
// the key's ID, never the key.
func bootstrapDigestKey(path string, log logr.Logger) *sealed.DigestKey {
	if path == "" {
		return nil
	}
	key, err := sealed.ReadDigestKey(path)
	switch {
	case errors.Is(err, sealed.ErrNoDigestKey):
		log.Info("no bootstrap digest key; installations that name a bootstrap Secret are refused", "file", path)
		return nil
	case err != nil:
		log.Error(err, "the bootstrap digest key is unusable; installations that name a bootstrap Secret are refused", "file", path)
		return nil
	}
	log.Info("bootstrap digest key loaded", "file", path, "keyID", key.ID())
	return key
}
