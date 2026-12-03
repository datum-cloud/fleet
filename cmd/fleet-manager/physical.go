package main

import (
	"errors"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

type physicalSite struct {
	ProviderProject    string `json:"providerProject"`
	DeviceNamespace    string `json:"deviceNamespace"`
	Cell               string `json:"cell"`
	HubKubeconfig      string `json:"hubKubeconfig"`
	CoordinatorCertDir string `json:"coordinatorCertDir"`
	ReleaseCertDir     string `json:"releaseCertDir"`
	ProjectorCertDir   string `json:"projectorCertDir"`
	Site               string `json:"site"`
	Commissioning      bool   `json:"commissioning,omitempty"`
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
		len(validation.IsDNS1123Label(config.Cell)) != 0 || config.Cell == syntheticSite || len(validation.IsDNS1123Subdomain(config.Site)) != 0 {
		return nil, errors.New("physical site needs an explicit provider project, namespace, member and inventory Site")
	}
	for _, mount := range []string{config.HubKubeconfig, config.CoordinatorCertDir, config.ReleaseCertDir, config.ProjectorCertDir} {
		if !filepath.IsAbs(mount) {
			return nil, errors.New("physical site credential mounts must be absolute paths")
		}
	}
	return &config, nil
}

func (config *physicalSite) checkScope(flags *managerFlags, provider string) error {
	if flags.syntheticStaging && (provider != config.ProviderProject || flags.syntheticDeviceNamespace != config.DeviceNamespace || flags.syntheticCoordinatorCertDir != config.CoordinatorCertDir || flags.syntheticProjectorCertDir != config.ProjectorCertDir || flags.syntheticReleaseCertDir != config.ReleaseCertDir) {
		return errors.New("mixed routes require one provider project, Device namespace and set of coordinator, release and projector identities")
	}
	return nil
}
