package runtimeinstallv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"strconv"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/closedjson"
	"go.datum.net/fleet/internal/hostnetwork"
	v2 "go.datum.net/fleet/internal/runtimeproofv2"
)

func Validate(spec ops.DeviceInstallationSpec, operation string, fence int64) (v2.Expected, v2.Config, hostnetwork.Input, error) {
	var config v2.Config
	var network hostnetwork.Input
	invalid := errors.New("invalid retained v2 installation contract")
	if raw, err := json.Marshal(spec); err != nil || len(raw) > 16<<10 {
		return v2.Expected{}, config, network, invalid
	}
	input := spec.RuntimeV2
	if input == nil || spec.RuntimeNetwork != nil || spec.Bootstrap != nil || spec.Delivery.Method != ops.DeliveryNetworkBoot || spec.BootNetwork == nil || len(spec.TargetDisks) != 1 || spec.TargetDisks[0] == "" || len(input.Config) == 0 || len(input.Config) > v2.MaxBytes || len(input.NetworkInput) == 0 || len(input.NetworkInput) > v2.MaxBytes {
		return v2.Expected{}, config, network, invalid
	}
	if closedjson.Decode([]byte(input.Config), &config) != nil || closedjson.Decode([]byte(input.NetworkInput), &network) != nil || spec.BootInterface == "" || network.BootInterface != spec.BootInterface || network.AllocationBootInterface != spec.BootInterface {
		return v2.Expected{}, config, network, invalid
	}
	if config.DiskPreparation.Validate(config.Disk) != nil || !reflect.DeepEqual(input.DiskPreparation, config.DiskPreparation) {
		return v2.Expected{}, config, network, invalid
	}
	if input.DiskPreparation != nil && input.DiskPreparation.Targets[0].LogicalTarget != spec.TargetDisks[0] {
		return v2.Expected{}, config, network, invalid
	}
	expected := v2.Expected{PreparationEvidenceDigest: v2.PreparationEvidenceDigest(config.DiskPreparation.Completions()), OperationUID: operation, Fence: strconv.FormatInt(fence, 10), InstallationIncarnation: config.InstallationIncarnation, ImageDigest: config.ImageDigest, ConfigDigest: input.ConfigDigest, Disk: config.Disk, BootPermanentMAC: config.BootPermanentMAC, Firmware: config.Firmware}
	if err := config.Validate(expected); err != nil {
		return v2.Expected{}, config, network, err
	}
	compiled, err := v2.CompileConfig(network, config)
	if err != nil {
		return v2.Expected{}, config, network, err
	}
	want, err := config.Canonical()
	if err != nil {
		return v2.Expected{}, config, network, err
	}
	actual, err := compiled.Canonical()
	if err != nil || !bytes.Equal(actual, want) {
		return v2.Expected{}, config, network, invalid
	}
	bootMatches := false
	for _, port := range network.Ports {
		if port.Name == spec.BootInterface && port.PermanentMAC == config.BootPermanentMAC {
			bootMatches = true
		}
	}
	address, err := netip.ParseAddr(input.ProofAddress)
	if err != nil || address.String() != input.ProofAddress || !address.IsGlobalUnicast() || address.Is4In6() || address.Zone() != "" || !bootMatches {
		return v2.Expected{}, config, network, invalid
	}
	for _, binding := range config.Network.Bindings {
		for _, value := range binding.Addresses {
			prefix, err := netip.ParsePrefix(value)
			if err == nil && prefix.Addr() == address {
				return expected, config, network, nil
			}
		}
	}
	return v2.Expected{}, config, network, invalid
}
