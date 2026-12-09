package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ErrPhysicalInputs = errors.New("physical HTTPS install inputs are not proven")

var artifactDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func (a *Allocator) cleanHandoff(ctx context.Context, device *inventory.Device, policy ops.PinnedCleaningPolicy, manifest []ops.ManifestDrive) (*fleetv1.CleanHandoff, error) {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKeyFromObject(device), state); err != nil {
		return nil, err
	}
	last := state.Spec.LastResult
	if !Free(state, device) || last == nil || last.Kind != "DeviceWipe" || last.Phase != ops.PhaseSucceeded || last.Fence < 1 || last.Fence != state.Spec.Fence || last.Evidence == nil {
		return nil, fmt.Errorf("%w: no current successful wipe for this device incarnation", ErrPhysicalInputs)
	}
	wipe := &ops.DeviceWipe{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: last.Name}, wipe); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: missing admitted wipe", ErrPhysicalInputs)
		}
		return nil, err
	}
	digest, err := custody.SpecDigest(wipe.Spec)
	if err != nil {
		return nil, err
	}
	if wipe.Labels[ops.LabelDeviceUID] != string(device.UID) || wipe.Spec.DeviceRef.Name != device.Name || wipe.Status.Admission == nil || wipe.Status.Admission.Fence != last.Fence || wipe.Status.Fence != last.Fence || wipe.Status.Phase != ops.PhaseSucceeded || wipe.Status.InputDigest != digest || wipe.Spec.Policy != policy.CleaningPolicyReference || wipe.Spec.Assurance != policy.Spec.Assurance {
		return nil, fmt.Errorf("%w: wipe does not identify this device, policy, and custody admission", ErrPhysicalInputs)
	}
	plan, err := cleaning.Plan(policy.Spec, manifest, cleaning.StorageOf(device), nil)
	if err != nil || len(plan) == 0 || blockedReason(plan) != nil || !equality.Semantic.DeepEqual(plan, wipe.Spec.Drives) {
		return nil, fmt.Errorf("%w: wipe does not cover current drives", ErrPhysicalInputs)
	}
	var evidence ops.WipeEvidence
	if err := json.Unmarshal(last.Evidence.Raw, &evidence); err != nil || evidence.PolicyDigest != policy.Digest || len(evidence.Steps) == 0 {
		return nil, fmt.Errorf("%w: wipe evidence is missing or for another policy", ErrPhysicalInputs)
	}
	names := make([]string, 0, len(plan))
	for _, drive := range plan {
		names = append(names, drive.Name)
	}
	slices.Sort(names)
	slices.Sort(evidence.WipedDisks)
	if !slices.Equal(names, evidence.WipedDisks) {
		return nil, fmt.Errorf("%w: wipe evidence does not account for every drive", ErrPhysicalInputs)
	}
	return &fleetv1.CleanHandoff{Wipe: last.Name, Fence: last.Fence}, nil
}

func pinPhysicalTarget(target *fleetv1.HTTPSInstallTarget, device *inventory.Device, drives []ops.ManifestDrive) (*ops.HTTPSInstallInput, error) {
	if target == nil || target.BootInterface == "" || device.Spec.Identity.SystemUUID == "" {
		return nil, errors.New("no configured boot interface, disk target, or system UUID")
	}
	serial, err := httpsboot.ParseTargetDisk(httpsboot.TargetDisk(target.TargetDiskSerial))
	if err != nil {
		return nil, err
	}
	matches := 0
	for _, drive := range drives {
		if strings.TrimSpace(drive.SerialNumber) == serial {
			if drive.SerialNumber != serial || drive.Rule == "" || drive.CapacityBytes < httpsboot.DefaultMinDiskBytes {
				return nil, errors.New("target disk identity, cleaning coverage, or capacity is insufficient")
			}
			matches++
		}
	}
	if matches != 1 {
		return nil, errors.New("target serial does not identify exactly one covered drive")
	}
	var mac string
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == target.BootInterface {
			if mac != "" {
				return nil, errors.New("boot interface name is ambiguous")
			}
			mac, err = httpsboot.CanonicalMAC(iface.MACAddress)
			if err != nil {
				return nil, err
			}
		}
	}
	address, err := net.ParseMAC(mac)
	if err != nil || address[0]&1 != 0 || mac == "00:00:00:00:00:00" {
		return nil, errors.New("boot interface lacks a unicast MAC")
	}
	for _, iface := range device.Spec.Interfaces {
		other, err := httpsboot.CanonicalMAC(iface.MACAddress)
		if err == nil && other == mac && iface.Name != target.BootInterface {
			return nil, errors.New("boot interface MAC is ambiguous")
		}
	}
	return &ops.HTTPSInstallInput{BootMACAddress: mac}, nil
}

func physicalImage(allocation fleetv1.MachineAllocationSpec, request Installation, spec *ops.DeviceInstallationSpec) error {
	artifacts := request.Image.Definition.HTTPSInstall
	if allocation.HTTPSInstall == nil && artifacts == nil {
		return nil
	}
	if allocation.HTTPSInstall == nil || artifacts == nil || !artifactDigest.MatchString(artifacts.InstallerDigest) || !artifactDigest.MatchString(request.Image.Definition.Digest) || !slices.Equal(spec.Image.FirmwareModes, []string{fleetv1.FirmwareUEFI}) {
		return fmt.Errorf("%w: a physical installation needs a UEFI HTTPS image and allocated target", ErrPhysicalInputs)
	}
	if _, _, err := httpsboot.ParseOSImage(artifacts.OSReference); err != nil || len(artifacts.OSReference) > 512 {
		return fmt.Errorf("%w: invalid pinned HTTPS OS download", ErrPhysicalInputs)
	}
	spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: allocation.HTTPSInstall.BootMACAddress}
	spec.Image.Digest = artifacts.InstallerDigest
	spec.Image.ManifestDigest = request.Image.Definition.Digest
	spec.Image.Downloads = []ops.DownloadInput{{Name: httpsboot.OSDownloadName, Reference: artifacts.OSReference}}
	return nil
}
