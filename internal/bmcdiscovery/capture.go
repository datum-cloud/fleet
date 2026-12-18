package bmcdiscovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/bmccapture"
	"go.datum.net/fleet/internal/redfish"
)

const captureWithin = 10 * time.Minute

// Capture reads the BMC of one Device, named "<namespace>/<name>", and writes
// the redacted answers to out as JSON. It sends the credential only to the
// approved key, changes nothing on the BMC and writes nothing to Milo.
func Capture(ctx context.Context, c Config, devices, secrets client.Reader, device string, out io.Writer) error {
	namespace, name, ok := strings.Cut(device, "/")
	if !ok || name == "" || !slices.Contains(c.DeviceNamespaces, namespace) {
		return errors.New("--capture needs <namespace>/<name>, with a namespace from deviceNamespaces")
	}
	var list inventory.DeviceList
	if err := devices.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list Devices in %s: %w", namespace, err)
	}
	index := slices.IndexFunc(list.Items, func(d inventory.Device) bool { return d.Name == name })
	if index < 0 || list.Items[index].Spec.BMC == nil {
		return fmt.Errorf("Device %s does not exist or has no BMC", device)
	}
	networks, err := c.networks()
	if err != nil {
		return err
	}
	if networks != nil && !networks.Contains(list.Items[index].Spec.BMC.Endpoint) {
		return fmt.Errorf("Device %s: %w", device, redfish.ErrOutsideNetworks)
	}
	var secretList corev1.SecretList
	if err := secrets.List(ctx, &secretList, client.InNamespace(c.CredentialNamespace), client.MatchingLabels{CredentialLabel: "true"}); err != nil {
		return fmt.Errorf("list credential Secrets: %w", err)
	}
	credential, found, err := CredentialFor(secretList.Items, c.Project, device)
	switch {
	case err != nil:
		return err
	case !found:
		return fmt.Errorf("no credential Secret names Device %s", device)
	case credential.Pin == "":
		return errors.New("no operator has approved the BMC's key, so no credential can be sent")
	}
	spec := list.Items[index].Spec
	bmc, err := redfish.NewPinnedClient(spec.BMC.Endpoint, credential.Username, credential.Password, credential.Pin, c.RequestTimeout.Duration)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, captureWithin)
	defer cancel()
	bundle, err := bmccapture.Capture(ctx, bmc, identifiers(c, name, spec, credential))
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(bundle)
}

func identifiers(c Config, name string, spec inventory.DeviceSpec, credential Credential) []string {
	known := []string{name, c.Project, spec.ClaimRef.Name, spec.DisplayName, spec.AssetTag, spec.Identity.Serial, spec.Identity.SystemUUID,
		credential.Username, credential.Password, credential.Pin}
	if endpoint, err := url.Parse(spec.BMC.Endpoint); err == nil {
		known = append(known, endpoint.Hostname())
	}
	for _, nic := range spec.Interfaces {
		known = append(known, nic.MACAddress)
	}
	return append(known, spec.UnmappedMACAddresses...)
}
