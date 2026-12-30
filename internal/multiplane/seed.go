package multiplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	offerings "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
)

// Seed uses bootstrap only for provider facts and publication: the profile,
// class and capacity, and one Device for each enrolled Device. Requests use
// distinct customer credentials, and a watch starts before each create.
// Creating a Device sends nothing and makes no capacity Available.
func Seed(ctx context.Context, c Config) error {
	var profile fleet.MachineProfile
	var offered offerings.MachineOffering
	var capacity fleet.MachineCapacity
	policy := LabCleaningPolicy()
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"local-profile"},"spec":{"cpu":{"architecture":"amd64","cores":2},"memory":{"capacity":"2Gi"}}}`), &profile); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"local-class"},"spec":{"profilePolicy":{"allowedProfiles":[{"name":"local-profile"}],"customProfiles":{"enabled":false}},"capacity":{"machineCapacities":{"namespace":"fleet-provider","selector":{"matchLabels":{"pool":"local"}}}}}}`), &offered); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"local-capacity","namespace":"fleet-provider","labels":{"pool":"local"}},"spec":{"deviceClaimRef":{"name":"claim-`+Device+`"},"deviceRef":{"name":"`+Device+`"},"allocationPolicy":"Enabled","cleaningPolicyRef":{"name":"local-cleaning"},"reclaimPolicy":"Retain","locationRef":{"name":"`+Location+`"}}}`), &capacity); err != nil {
		return err
	}
	provider, err := API(filepath.Join(c.State, "provider", "bootstrap-project.json"))
	if err != nil {
		return err
	}
	devices, err := enrolledDevices(c)
	if err != nil {
		return err
	}
	for _, obj := range append([]client.Object{&profile, &offered, policy, &capacity}, devices...) {
		if err := ensure(ctx, provider, obj); err != nil {
			return err
		}
	}
	// The provider defines the one image the cell holds: the pinned
	// installer manifest's digest.
	artifact, err := cellImage(c.Image)
	if err != nil {
		return err
	}
	imageName := artifact.Name
	image := &fleet.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: imageName, Namespace: DeviceNamespace}, Spec: fleet.MachineImageSpec{
		Definition:   &fleet.ImageDefinition{DisplayName: "Fleet local Linux 1", BuildDate: "2026-12-15", Family: "fleet-local-linux", Version: "1", Architecture: "amd64", FirmwareModes: artifact.FirmwareModes, Digest: artifact.Digest},
		Availability: fleet.ImageAvailable,
	}}
	if err := ensure(ctx, provider, image); err != nil {
		return err
	}
	var routing []map[string]string
	for _, name := range []string{"consumer-a", "consumer-b"} {
		api, err := API(filepath.Join(c.State, name, "bootstrap-project.json"))
		if err != nil {
			return err
		}
		cp := profile.DeepCopyObject().(*fleet.MachineProfile)
		cp.ObjectMeta = metav1.ObjectMeta{Name: profile.Name}
		cc := &fleet.MachineClass{ObjectMeta: metav1.ObjectMeta{Name: offered.Name}, Spec: fleet.MachineClassSpec{Source: fleet.ClassSource{PublisherRef: tenancy.Project("provider"), MachineOfferingRef: fleet.LocalReference{Name: offered.Name}}}}
		if err := ensure(ctx, api, cp); err != nil {
			return err
		}
		if err := ensure(ctx, api, cc); err != nil {
			return err
		}
		customer, err := clientcmd.BuildConfigFromFlags("", filepath.Join(c.State, name, "customer-project.json"))
		if err != nil {
			return err
		}
		d, err := dynamic.NewForConfig(customer)
		if err != nil {
			return err
		}
		gvr := fleet.GroupVersion.WithResource("machines")
		seconds := int64(30)
		w, err := d.Resource(gvr).Namespace(Namespace).Watch(ctx, metav1.ListOptions{TimeoutSeconds: &seconds})
		if err != nil {
			return err
		}
		user, err := API(filepath.Join(c.State, name, "customer-project.json"))
		if err != nil {
			w.Stop()
			return err
		}
		machine := &fleet.Machine{ObjectMeta: metav1.ObjectMeta{Name: "allocation", Namespace: Namespace}, Spec: fleet.MachineSpec{MachineClassRef: fleet.LocalReference{Name: offered.Name}, MachineProfileRef: fleet.LocalReference{Name: profile.Name}, LocationRef: fleet.LocalReference{Name: Location}}}
		if err := ensure(ctx, user, machine); err != nil {
			w.Stop()
			return err
		}
		select {
		case event, ok := <-w.ResultChan():
			observed, typed := event.Object.(metav1.Object)
			if !ok || event.Type != "ADDED" || !typed || observed.GetUID() != machine.UID || observed.GetName() != machine.Name || observed.GetNamespace() != Namespace {
				w.Stop()
				return errors.New("Milo create watch did not deliver Added")
			}
		case <-ctx.Done():
			w.Stop()
			return ctx.Err()
		}
		w.Stop()
		var ns core.Namespace
		if err := api.Get(ctx, client.ObjectKey{Name: Namespace}, &ns); err != nil {
			return err
		}
		root, err := API(filepath.Join(c.State, name, "management-root.json"))
		if err != nil {
			return err
		}
		identity, err := manager.ResolveProjectIdentity(ctx, root, "local-milo", name)
		if err != nil {
			return err
		}
		// The provider's publisher publishes the image to the consumer.
		if err := ImageCatalog(provider).Publish(ctx, provider, tenancy.Consumer{Ref: tenancy.Project(name), UID: identity.UID, Client: api}, Namespace, imageName); err != nil {
			return err
		}
		installation := &fleet.Installation{ObjectMeta: metav1.ObjectMeta{Name: "debian-pxe", Namespace: Namespace}, Spec: fleet.InstallationSpec{MachineRef: fleet.MachineReference{Name: machine.Name}, ExpectedPredecessor: fleet.InstallationPredecessor{Type: "None"}, ImageRef: fleet.LocalReference{Name: imageName}}}
		if err := ensure(ctx, user, installation); err != nil {
			return err
		}
		routing = append(routing, map[string]string{"route": name, "namespace": Namespace, "namespaceUID": string(ns.UID), "projectUID": string(identity.UID), "machineUID": string(machine.UID), "watch": "Added exact UID"})
	}
	evidence, err := json.MarshalIndent(routing, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.State, "routing.json"), evidence, 0600)
}

// enrolledDevices is one synthetic Device for each Device the cell enrolls,
// with the identity the enrollment records.
func enrolledDevices(c Config) ([]client.Object, error) {
	keys := make([]string, 0, len(c.Enrollment))
	for key := range c.Enrollment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out []client.Object
	for _, key := range keys {
		namespace, name, _ := strings.Cut(key, "/")
		if namespace != DeviceNamespace {
			return nil, errors.New("an enrolled Device is outside the provider's Device namespace")
		}
		target := c.Enrollment[key]
		// The label is what the local commissioning plan selects.
		out = append(out, &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{HardwareModelLabel: "synthetic"}}, Spec: inventory.DeviceSpec{
			ClaimRef:   inventory.LocalReference{Name: "claim-" + name},
			Identity:   inventory.DeviceIdentity{Model: "synthetic", Serial: "serial-" + name, SystemUUID: target.SystemUUID},
			BMC:        &inventory.BMC{Endpoint: target.BMCEndpoint},
			Interfaces: []inventory.Interface{{Name: "primary", MACAddress: target.BootMACAddress}},
		}})
	}
	if len(out) == 0 {
		return nil, errors.New("the cell enrolls no Device")
	}
	return out, nil
}

func cellImage(reference string) (ops.ImageInput, error) {
	name, digest, ok := strings.Cut(reference, "@")
	hexDigest, sha := strings.CutPrefix(digest, "sha256:")
	if !ok || name == "" || !sha || len(hexDigest) != 64 || strings.Trim(hexDigest, "0123456789abcdef") != "" {
		return ops.ImageInput{}, fmt.Errorf("the cell image must be name@sha256:<64 hex>")
	}
	return ops.ImageInput{Name: name, Digest: digest, FirmwareModes: []string{fleet.FirmwareBIOS}}, nil
}

// LabCleaningPolicy is the lab's CleaningPolicy: Clear, by overwriting every
// block and reading it back, the only method the lab proves.
func LabCleaningPolicy() *ops.CleaningPolicy {
	hour := metav1.Duration{Duration: time.Hour}
	rule := func(protocol ops.DriveProtocol, media ops.MediaType) ops.CleaningRule {
		return ops.CleaningRule{Name: strings.ToLower(string(protocol) + "-" + string(media)), Match: ops.DriveMatch{Protocol: protocol, MediaType: media},
			Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: hour}
	}
	return &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "local-cleaning", Namespace: DeviceNamespace}, Spec: ops.CleaningPolicySpec{
		Assurance: ops.AssuranceClear,
		Rules:     []ops.CleaningRule{rule(ops.ProtocolNVMe, ops.MediaSSD), rule(ops.ProtocolSATA, ops.MediaSSD), rule(ops.ProtocolSATA, ops.MediaHDD)},
	}}
}
