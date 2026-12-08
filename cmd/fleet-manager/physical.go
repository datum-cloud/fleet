package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/delivery"
)

// physicalSite is the one cell the coordinator reaches through the hub. It
// serves every Device in the namespace that no other site names.
type physicalSite struct {
	ProviderProject    string `json:"providerProject"`
	DeviceNamespace    string `json:"deviceNamespace"`
	Cell               string `json:"cell"`
	HubKubeconfig      string `json:"hubKubeconfig"`
	CoordinatorCertDir string `json:"coordinatorCertDir"`
	ReleaseCertDir     string `json:"releaseCertDir"`
	ProjectorCertDir   string `json:"projectorCertDir"`
}

func readPhysicalSite(path string) (*physicalSite, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var config physicalSite
	if err := yaml.UnmarshalStrict(data, &config); err != nil {
		return nil, err
	}
	if len(validation.IsDNS1123Label(config.DeviceNamespace)) != 0 || len(validation.IsDNS1123Subdomain(config.ProviderProject)) != 0 ||
		len(validation.IsDNS1123Label(config.Cell)) != 0 || config.Cell == syntheticSite {
		return nil, errors.New("physical site needs an explicit provider project, namespace and cell")
	}
	for _, mount := range []string{config.HubKubeconfig, config.CoordinatorCertDir, config.ReleaseCertDir, config.ProjectorCertDir} {
		if !filepath.IsAbs(mount) {
			return nil, errors.New("physical site credential mounts must be absolute paths")
		}
	}
	return &config, nil
}

// attach adds the cell to the routing, reached through the hub, as the site
// for every Device no other site names.
func (config *physicalSite) attach(sites *delivery.Sites, bootstrapPayloads bool) error {
	hub, err := clientcmd.BuildConfigFromFlags("", config.HubKubeconfig)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(hub.Host, "https://") || hub.Insecure {
		return errors.New("physical hub kubeconfig requires verified HTTPS")
	}
	hub.Timeout = 30 * time.Second
	api, err := dynamic.NewForConfig(hub)
	if err != nil {
		return err
	}
	return sites.AttachDefault(config.Cell, &coordination.Hub{API: api, Namespace: "fleet-coordination", Cell: config.Cell, ProviderProject: config.ProviderProject,
		BootstrapPayloads: bootstrapPayloads})
}

func (config *physicalSite) checkScope(flags *managerFlags, provider string) error {
	if flags.syntheticStaging && (provider != config.ProviderProject || flags.syntheticDeviceNamespace != config.DeviceNamespace || flags.syntheticCoordinatorCertDir != config.CoordinatorCertDir || flags.syntheticProjectorCertDir != config.ProjectorCertDir || flags.syntheticReleaseCertDir != config.ReleaseCertDir) {
		return errors.New("mixed routes require one provider project, Device namespace and set of coordinator, release and projector identities")
	}
	return nil
}
