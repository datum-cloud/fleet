package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/delivery"
)

type physicalSite struct {
	ProviderProject         string `json:"providerProject"`
	DeviceNamespace         string `json:"deviceNamespace"`
	Cell                    string `json:"cell"`
	HubKubeconfig           string `json:"hubKubeconfig"`
	CoordinatorCertDir      string `json:"coordinatorCertDir"`
	ReleaseCertDir          string `json:"releaseCertDir"`
	ProjectorCertDir        string `json:"projectorCertDir"`
	Site                    string `json:"site"`
	CommissioningDeviceUID  string `json:"commissioningDeviceUID,omitempty"`
	CommissioningDeviceName string `json:"commissioningDeviceName,omitempty"`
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
	if (config.CommissioningDeviceUID == "") != (config.CommissioningDeviceName == "") || (config.CommissioningDeviceName != "" && len(validation.IsDNS1123Subdomain(config.CommissioningDeviceName)) != 0) {
		return nil, errors.New("commissioning route requires paired Device name and UID")
	}
	return &config, nil
}

func (config *physicalSite) attach(sites *delivery.Sites, api dynamic.Interface, reader client.Reader) error {
	if config.CommissioningDeviceName != "" && len(sites.Devices[config.CommissioningDeviceName]) != 0 {
		return errors.New("physical commissioning Device conflicts with synthetic enrollment")
	}
	sites.Sites[config.Cell] = &coordination.Hub{API: api, Namespace: "fleet-coordination", Cell: config.Cell, ProviderProject: config.ProviderProject, MaxAge: time.Minute}
	sites.PhysicalCell = config.Cell
	sites.CommissioningDeviceUID = config.CommissioningDeviceUID
	sites.Resolve = func(ctx context.Context, device *inventory.Device) string {
		if config.CommissioningDeviceUID != "" && (string(device.UID) != config.CommissioningDeviceUID || device.Name != config.CommissioningDeviceName) {
			return ""
		}
		return config.placement(ctx, reader, device)
	}
	return nil
}

func (config *physicalSite) connect(sites *delivery.Sites, reader client.Reader) error {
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
	return config.attach(sites, api, reader)
}

func (config *physicalSite) checkScope(flags *managerFlags, provider string) error {
	if flags.syntheticStaging && (provider != config.ProviderProject || flags.syntheticDeviceNamespace != config.DeviceNamespace || flags.syntheticCoordinatorCertDir != config.CoordinatorCertDir || flags.syntheticProjectorCertDir != config.ProjectorCertDir || flags.syntheticReleaseCertDir != config.ReleaseCertDir) {
		return errors.New("mixed routes require one provider project, Device namespace and set of coordinator, release and projector identities")
	}
	return nil
}

func (config *physicalSite) placement(ctx context.Context, reader client.Reader, device *inventory.Device) string {
	if device.Namespace != config.DeviceNamespace || device.UID == "" || !device.DeletionTimestamp.IsZero() || device.Spec.ClaimRef.Name == "" {
		return ""
	}
	get := func(name string, obj client.Object) bool {
		return name != "" && reader.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: name}, obj) == nil && obj.GetUID() != "" && obj.GetDeletionTimestamp().IsZero()
	}
	claim := &inventory.DeviceClaim{}
	if !get(device.Spec.ClaimRef.Name, claim) {
		return ""
	}
	claimFacility := claim.Spec.Placement.FacilityRef
	var claimRack inventory.Rack
	if plannedRack := claim.Spec.Placement.RackRef; plannedRack != nil {
		if claimFacility != nil || !get(plannedRack.Name, &claimRack) {
			return ""
		}
		claimFacility = &claimRack.Spec.FacilityRef
	}
	facilityRef, rackRef := claim.Spec.Placement.FacilityRef, claim.Spec.Placement.RackRef
	if report := device.Spec.ReportedPlacement; report != nil {
		facilityRef, rackRef = report.FacilityRef, report.RackRef
	}
	var rack inventory.Rack
	if rackRef != nil {
		if rackRef.Name == claimRack.Name && claimRack.UID != "" {
			rack = claimRack
		} else if !get(rackRef.Name, &rack) {
			return ""
		}
		if facilityRef != nil && facilityRef.Name != rack.Spec.FacilityRef.Name {
			return ""
		}
		facilityRef = &rack.Spec.FacilityRef
	}
	var facility inventory.Facility
	if facilityRef == nil || claimFacility == nil || facilityRef.Name != claimFacility.Name || !get(facilityRef.Name, &facility) {
		return ""
	}
	var list inventory.SiteList
	if reader.List(ctx, &list, client.InNamespace(device.Namespace)) != nil {
		return ""
	}
	var key string
	for _, site := range list.Items {
		for _, ref := range site.Spec.FacilityRefs {
			if ref.Name == facility.Name {
				if key != "" || site.Name != config.Site || site.UID == "" || !site.DeletionTimestamp.IsZero() {
					return ""
				}
				key = fmt.Sprintf("%s/%s/%d/%s/%d/%s/%d/%s/%d/%s/%s/%d", config.Cell, device.UID, device.Generation, claim.UID, claim.Generation, claimRack.UID, claimRack.Generation, rack.UID, rack.Generation, facility.UID, site.UID, site.Generation)
			}
		}
	}
	return key
}
