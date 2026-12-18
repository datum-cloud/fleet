package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/bmcrecovery"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/delivery"
)

// physicalSite is the one cell the coordinator reaches through the hub. It
// serves every Device in the namespace that no other site names.
type physicalSite struct {
	ProviderProject    string               `json:"providerProject"`
	DeviceNamespace    string               `json:"deviceNamespace"`
	Cell               string               `json:"cell"`
	HubKubeconfig      string               `json:"hubKubeconfig"`
	CoordinatorCertDir string               `json:"coordinatorCertDir"`
	ReleaseCertDir     string               `json:"releaseCertDir"`
	ProjectorCertDir   string               `json:"projectorCertDir"`
	BMCRecovery        []bmcrecovery.Policy `json:"bmcRecovery,omitempty"`
	FacilitySites      []facilitySite       `json:"facilitySites,omitempty"`
}

// facilitySite is a further cell, reached through its own hub kubeconfig,
// that serves the Devices whose DeviceClaims install them in its
// facilities.
type facilitySite struct {
	Cell          string   `json:"cell"`
	HubKubeconfig string   `json:"hubKubeconfig"`
	Facilities    []string `json:"facilities"`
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
	if err := bmcrecovery.Validate(config.BMCRecovery); err != nil {
		return nil, err
	}
	mounts := []string{config.HubKubeconfig, config.CoordinatorCertDir, config.ReleaseCertDir, config.ProjectorCertDir}
	cells := map[string]bool{config.Cell: true}
	facilities := map[string]bool{}
	for _, site := range config.FacilitySites {
		if len(validation.IsDNS1123Label(site.Cell)) != 0 || site.Cell == syntheticSite || cells[site.Cell] {
			return nil, fmt.Errorf("facility site %q needs its own cell", site.Cell)
		}
		cells[site.Cell] = true
		if len(site.Facilities) == 0 {
			return nil, fmt.Errorf("facility site %s serves no facility", site.Cell)
		}
		for _, facility := range site.Facilities {
			if len(validation.IsDNS1123Subdomain(facility)) != 0 || facilities[facility] {
				return nil, fmt.Errorf("facility %q of site %s is invalid or served twice", facility, site.Cell)
			}
			facilities[facility] = true
		}
		mounts = append(mounts, site.HubKubeconfig)
	}
	for _, mount := range mounts {
		if !filepath.IsAbs(mount) {
			return nil, errors.New("physical site credential mounts must be absolute paths")
		}
	}
	return &config, nil
}

// cells names every cell the config attaches.
func (config *physicalSite) cells() []string {
	cells := []string{config.Cell}
	for _, site := range config.FacilitySites {
		cells = append(cells, site.Cell)
	}
	return cells
}

// attach adds the cell to the routing, reached through the hub, as the site
// for every Device no other site names, and then each facility site.
func (config *physicalSite) attach(sites *delivery.Sites, bootstrapPayloads bool) error {
	hub, err := config.hub(config.HubKubeconfig, config.Cell, bootstrapPayloads)
	if err != nil {
		return err
	}
	if err := sites.AttachDefault(config.Cell, hub); err != nil {
		return err
	}
	for _, site := range config.FacilitySites {
		hub, err := config.hub(site.HubKubeconfig, site.Cell, bootstrapPayloads)
		if err != nil {
			return err
		}
		if err := sites.Attach(site.Cell, hub); err != nil {
			return err
		}
		for _, facility := range site.Facilities {
			if err := sites.ServeFacility(facility, site.Cell); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	_ delivery.Answerer       = (*coordination.Hub)(nil)
	_ delivery.PayloadSweeper = (*coordination.Hub)(nil)
)

func (config *physicalSite) hub(kubeconfig, cell string, bootstrapPayloads bool) (*coordination.Hub, error) {
	hub, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(hub.Host, "https://") || hub.Insecure {
		return nil, errors.New("physical hub kubeconfig requires verified HTTPS")
	}
	hub.Timeout = 30 * time.Second
	api, err := dynamic.NewForConfig(hub)
	if err != nil {
		return nil, err
	}
	return &coordination.Hub{API: api, Namespace: "fleet-coordination", Cell: cell, ProviderProject: config.ProviderProject, BootstrapPayloads: bootstrapPayloads}, nil
}
