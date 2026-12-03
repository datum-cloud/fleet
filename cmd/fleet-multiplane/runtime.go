package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/multiplane"
	"go.datum.net/fleet/internal/network/nso"
	"go.datum.net/fleet/internal/runtimeproof"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/redfishwork"
	networking "go.datum.net/network-services-operator/api/v1alpha"
	"golang.org/x/crypto/ssh"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type runtimePolicy struct {
	ProviderKubeconfig string           `json:"providerKubeconfig"`
	NetworkKubeconfig  string           `json:"networkKubeconfig"`
	ReceiptDirectory   string           `json:"receiptDirectory"`
	VerifierKeyFile    string           `json:"verifierKeyFile"`
	InstallerRootFS    string           `json:"installerRootFS,omitempty"`
	InstallerOrigin    string           `json:"installerOrigin,omitempty"`
	BootScope          string           `json:"bootScope"`
	BootSubnetID       uint32           `json:"bootSubnetID"`
	BaseRevision       string           `json:"baseRevision"`
	Bindings           []runtimeBinding `json:"bindings"`
}

type runtimeBinding struct {
	Namespace       string                    `json:"namespace"`
	Allocation      string                    `json:"allocation"`
	AllocationUID   string                    `json:"allocationUID"`
	Device          string                    `json:"device"`
	DeviceUID       string                    `json:"deviceUID"`
	MachineUID      string                    `json:"machineUID"`
	Network         fleet.NamespacedReference `json:"network"`
	NetworkUID      string                    `json:"networkUID"`
	Interface       string                    `json:"interface"`
	ClaimUID        string                    `json:"claimUID"`
	Attachment      fleet.AttachmentPoint     `json:"attachment"`
	Scope           string                    `json:"scope"`
	SubnetID        uint32                    `json:"subnetID"`
	Installation    fleet.NamespacedReference `json:"installation"`
	InstallationUID string                    `json:"installationUID"`
	TargetDisk      string                    `json:"targetDisk"`
	Disk            string                    `json:"disk"`
	Firmware        string                    `json:"firmware"`
	ImageDigest     string                    `json:"imageDigest"`
	ConfigDigest    string                    `json:"configDigest"`
}

func readRuntimePolicy() (*runtimePolicy, error) {
	path := os.Getenv("FLEET_RUNTIME_POLICY")
	if path == "" {
		return nil, nil
	}
	if !redfishMode() || !filepath.IsAbs(path) {
		return nil, errors.New("runtime policy requires explicit Redfish mode and absolute private path")
	}
	raw, err := runtimeproof.PrivateFile(path, 65536)
	if err != nil {
		return nil, err
	}
	var policy runtimePolicy
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing runtime policy data")
	}
	return &policy, policy.validate()
}

func (policy runtimePolicy) validate() error {
	invalid := errors.New("runtime policy requires exact trusted identity, disk and scope bindings")
	if !bootnet.ValidInstance(policy.BootScope) || policy.BootSubnetID == 0 || len(policy.Bindings) == 0 {
		return invalid
	}
	for _, path := range []string{policy.ProviderKubeconfig, policy.NetworkKubeconfig, policy.ReceiptDirectory, policy.VerifierKeyFile} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return invalid
		}
	}
	if policy.InstallerRootFS != "" || policy.InstallerOrigin != "" {
		origin, err := url.Parse(policy.InstallerOrigin)
		if !filepath.IsAbs(policy.InstallerRootFS) || filepath.Clean(policy.InstallerRootFS) != policy.InstallerRootFS || err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
			return errors.New("installer delivery requires a clean absolute rootfs path and explicit HTTPS origin")
		}
	}
	if _, err := bootnet.NewScopedFeed(nil, policy.BaseRevision); err != nil {
		return err
	}
	seen := map[string]bool{}
	scopeNetworks := map[string]string{}
	scopeSubnets := map[string]uint32{}
	subnetScopes := map[uint32]string{}
	for _, binding := range policy.Bindings {
		key := binding.Namespace + "/" + binding.Allocation + "/" + binding.Interface
		if seen[key] {
			return invalid
		}
		seen[key] = true
		for _, value := range []string{binding.Namespace, binding.Allocation, binding.AllocationUID, binding.Device, binding.DeviceUID, binding.MachineUID, binding.Network.Namespace, binding.Network.Name, binding.NetworkUID, binding.Interface, binding.ClaimUID, binding.Attachment.Switch, binding.Attachment.Port, binding.Installation.Namespace, binding.Installation.Name, binding.InstallationUID, binding.TargetDisk} {
			if value == "" {
				return invalid
			}
		}
		if !bootnet.ValidInstance(binding.Scope) || binding.Scope == policy.BootScope || binding.SubnetID == 0 || binding.SubnetID == policy.BootSubnetID {
			return invalid
		}
		networkIdentity := binding.Network.Namespace + "/" + binding.Network.Name + "/" + binding.NetworkUID
		if prior := scopeNetworks[binding.Scope]; prior != "" && prior != networkIdentity {
			return invalid
		}
		if prior := scopeSubnets[binding.Scope]; prior != 0 && prior != binding.SubnetID {
			return invalid
		}
		if prior := subnetScopes[binding.SubnetID]; prior != "" && prior != binding.Scope {
			return invalid
		}
		scopeNetworks[binding.Scope], scopeSubnets[binding.Scope], subnetScopes[binding.SubnetID] = networkIdentity, binding.SubnetID, binding.Scope
		expected := runtimeproof.Expected{OperationUID: "validation", Fence: "1", InstallationIncarnation: binding.InstallationUID, ImageDigest: binding.ImageDigest, ConfigDigest: binding.ConfigDigest, Disk: binding.Disk, NICMAC: binding.Attachment.MACAddress, Firmware: binding.Firmware}
		if err := expected.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func runtimeReader(path string) (client.Client, error) {
	raw, err := runtimeproof.PrivateFile(path, 1<<20)
	if err != nil {
		return nil, err
	}
	config, err := clientcmd.RESTConfigFromKubeConfig(raw)
	if err != nil {
		return nil, err
	}
	config.Timeout = 15 * time.Second
	scheme := multiplane.Scheme()
	if err := networking.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}

func (binding runtimeBinding) reservation(ctx context.Context, provider, network client.Reader) (bootnet.Reservation, error) {
	invalid := errors.New("runtime policy no longer matches authorized allocation and attachment")
	var allocation fleet.MachineAllocation
	if err := provider.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.Allocation}, &allocation); err != nil {
		return bootnet.Reservation{}, err
	}
	if string(allocation.UID) != binding.AllocationUID || allocation.Spec.DeviceRef.Name != binding.Device || allocation.Labels[fleet.LabelDeviceUID] != binding.DeviceUID || allocation.Labels[fleet.LabelMachineUID] != binding.MachineUID || allocation.Annotations[ops.RetainNetworkClaimsAnnotation] != "true" || allocation.Status.Network == nil {
		return bootnet.Reservation{}, invalid
	}
	var machine fleet.Machine
	if err := provider.Get(ctx, client.ObjectKey{Namespace: allocation.Spec.MachineRef.Namespace, Name: allocation.Spec.MachineRef.Name}, &machine); err != nil {
		return bootnet.Reservation{}, err
	}
	if string(machine.UID) != binding.MachineUID || machine.DeletionTimestamp != nil {
		return bootnet.Reservation{}, invalid
	}
	var device inventory.Device
	if err := provider.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.Device}, &device); err != nil {
		return bootnet.Reservation{}, err
	}
	if string(device.UID) != binding.DeviceUID || device.DeletionTimestamp != nil || device.Spec.Lifecycle != inventory.DeviceActive {
		return bootnet.Reservation{}, invalid
	}
	matched := 0
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == binding.Interface && iface.MACAddress == binding.Attachment.MACAddress {
			matched++
		}
	}
	if matched != 1 {
		return bootnet.Reservation{}, invalid
	}
	var runtimeNetwork networking.Network
	if err := network.Get(ctx, client.ObjectKey{Namespace: binding.Network.Namespace, Name: binding.Network.Name}, &runtimeNetwork); err != nil {
		return bootnet.Reservation{}, err
	}
	if string(runtimeNetwork.UID) != binding.NetworkUID || runtimeNetwork.DeletionTimestamp != nil {
		return bootnet.Reservation{}, invalid
	}
	var held ops.DeviceCustody
	if err := provider.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.Device}, &held); err != nil {
		return bootnet.Reservation{}, err
	}
	if held.DeletionTimestamp != nil || held.Labels[ops.LabelDeviceUID] != binding.DeviceUID || held.Spec.State != ops.CustodyVerified || held.Spec.Holder.Type != ops.HolderAllocation || held.Spec.Holder.AllocationRef == nil || held.Spec.Holder.AllocationRef.Name != binding.Allocation || held.Spec.RecoveryHold != nil || len(held.Spec.Conflicts) != 0 {
		return bootnet.Reservation{}, invalid
	}
	for _, recorded := range allocation.Status.Network.Interfaces {
		if recorded.Name == binding.Interface {
			if recorded.Network != binding.Network || recorded.Claim.UID != binding.ClaimUID || recorded.Attachment != binding.Attachment {
				return bootnet.Reservation{}, invalid
			}
			return nso.RuntimeReservation(ctx, network, &allocation, binding.Interface, binding.Scope, binding.SubnetID)
		}
	}
	return bootnet.Reservation{}, invalid
}

func (policy runtimePolicy) reservations(ctx context.Context, provider, network client.Reader) ([]bootnet.Reservation, error) {
	reservations := make([]bootnet.Reservation, 0, len(policy.Bindings))
	for _, binding := range policy.Bindings {
		reservation, err := binding.reservation(ctx, provider, network)
		if err != nil {
			return nil, err
		}
		reservations = append(reservations, reservation)
	}
	feed, err := bootnet.NewScopedFeed(reservations, policy.BaseRevision)
	return feed.Reservations, err
}

func (policy runtimePolicy) checker(provider, network client.Reader) func(context.Context, *custody.Admission, ops.RuntimeNetworkInput) error {
	return nso.CheckRuntimeNetwork(network, func(ctx context.Context, admission *custody.Admission, input ops.RuntimeNetworkInput) error {
		operation, ok := admission.Operation.(*ops.DeviceInstallation)
		if !ok || operation.Spec.Authority.AllocationRef == nil {
			return errors.New("runtime operation lacks allocation authority")
		}
		for _, binding := range policy.Bindings {
			if binding.Namespace != operation.Namespace || binding.Allocation != operation.Spec.Authority.AllocationRef.Name || binding.DeviceUID != string(admission.Device.UID) || binding.Interface != input.Interface {
				continue
			}
			if input.Scope != binding.Scope || input.SubnetID != binding.SubnetID || input.InstallationIncarnation != binding.InstallationUID || input.Disk != binding.Disk || input.Firmware != binding.Firmware || input.ConfigDigest != binding.ConfigDigest || operation.Spec.Image.Digest != binding.ImageDigest || len(operation.Spec.TargetDisks) != 1 || operation.Spec.TargetDisks[0] != binding.TargetDisk {
				return errors.New("runtime installation differs from approved site policy")
			}
			var installation fleet.Installation
			if err := provider.Get(ctx, client.ObjectKey{Namespace: binding.Installation.Namespace, Name: binding.Installation.Name}, &installation); err != nil {
				return err
			}
			if string(installation.UID) != binding.InstallationUID || installation.DeletionTimestamp != nil {
				return errors.New("runtime installation incarnation no longer exists")
			}
			var allocation fleet.MachineAllocation
			if err := provider.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.Allocation}, &allocation); err != nil {
				return err
			}
			if installation.Namespace != allocation.Spec.MachineRef.Namespace || installation.Spec.MachineRef.Name != allocation.Spec.MachineRef.Name || len(allocation.Spec.TargetDisks) != 1 || allocation.Spec.TargetDisks[0] != binding.TargetDisk || allocation.Spec.BootInterface != binding.Interface {
				return errors.New("runtime installation does not match allocated machine and disk target")
			}
			reservation, err := binding.reservation(ctx, provider, network)
			if err != nil {
				return err
			}
			if reservation.OwnerUID != input.Claim.UID || reservation.Address != input.Address {
				return errors.New("runtime reservation differs from admitted input")
			}
			return nil
		}
		return errors.New("no trusted runtime binding for operation")
	})
}

func configureRuntimeFeed(server *redfishwork.BootServer, policy runtimePolicy) error {
	provider, err := runtimeReader(policy.ProviderKubeconfig)
	if err != nil {
		return err
	}
	network, err := runtimeReader(policy.NetworkKubeconfig)
	if err != nil {
		return err
	}
	server.BootScope, server.BootSubnetID, server.DHCPBaseRevision = policy.BootScope, policy.BootSubnetID, policy.BaseRevision
	server.RuntimeReservations = func() ([]bootnet.Reservation, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return policy.reservations(ctx, provider, network)
	}
	return nil
}

func serveRuntimeEnrollment(listen, cert, key string) error {
	policy, err := readRuntimePolicy()
	if err != nil {
		return err
	}
	if policy == nil || cert == "" || key == "" {
		return errors.New("runtime enrollment requires explicit policy and TLS certificate/key")
	}
	store, err := openStore()
	if err != nil {
		return err
	}
	receipts, err := runtimeproof.NewFileStore(policy.ReceiptDirectory)
	if err != nil {
		return err
	}
	provider, err := runtimeReader(policy.ProviderKubeconfig)
	if err != nil {
		return err
	}
	network, err := runtimeReader(policy.NetworkKubeconfig)
	if err != nil {
		return err
	}
	handler, err := runtimeEnrollmentRoutes(*policy, store, receipts, policy.current(provider, network))
	if err != nil {
		return err
	}
	writeTimeout := 15 * time.Second
	if policy.InstallerRootFS != "" {
		writeTimeout = 5 * time.Minute
	}
	server := &http.Server{Addr: listen, Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: writeTimeout, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16384}
	return server.ListenAndServeTLS(cert, key)
}

func runtimeEnrollmentRoutes(policy runtimePolicy, store *site.Store, receipts runtimeproof.Store, current func(context.Context, site.Assignment) error) (http.Handler, error) {
	mux := http.NewServeMux()
	mux.Handle("/runtime-enroll/", redfishwork.RuntimeEnrollmentHandler(store, receipts, current))
	if policy.InstallerRootFS != "" {
		key, err := runtimeproof.PrivateFile(policy.VerifierKeyFile, 16384)
		if err != nil {
			return nil, err
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, err
		}
		delivery := redfishwork.RuntimeInstallerDelivery{Store: store, Current: current, VerifierPublicKey: signer.PublicKey(), RootFS: policy.InstallerRootFS, Origin: policy.InstallerOrigin}
		mux.Handle("/runtime-install/", delivery.Handler())
	}
	return mux, nil
}

func configureRuntimeCoordinator(options *multiplane.CoordinatorOptions) error {
	policy, err := readRuntimePolicy()
	if err != nil {
		return err
	}
	if policy == nil {
		return nil
	}
	provider, err := runtimeReader(policy.ProviderKubeconfig)
	if err != nil {
		return err
	}
	network, err := runtimeReader(policy.NetworkKubeconfig)
	if err != nil {
		return err
	}
	options.RuntimeNetworkCheck = policy.checker(provider, network)
	return nil
}

func configureRuntimeWorker(config *redfishwork.Config) error {
	policy, err := readRuntimePolicy()
	if err != nil {
		return err
	}
	if policy == nil {
		return nil
	}
	if !config.Synced || len(config.DHCPInstances) != 1 {
		return errors.New("runtime worker requires exactly one synchronized DHCP instance")
	}
	receipts, err := runtimeproof.NewFileStore(policy.ReceiptDirectory)
	if err != nil {
		return err
	}
	key, err := runtimeproof.PrivateFile(policy.VerifierKeyFile, 16384)
	if err != nil {
		return err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return err
	}
	config.BootScope, config.BootSubnetID, config.DHCPBaseRevision = policy.BootScope, policy.BootSubnetID, policy.BaseRevision
	provider, err := runtimeReader(policy.ProviderKubeconfig)
	if err != nil {
		return err
	}
	network, err := runtimeReader(policy.NetworkKubeconfig)
	if err != nil {
		return err
	}
	config.RuntimeHandoff = redfishwork.RuntimeAdapter{Receipts: receipts, Signer: signer, Current: policy.current(provider, network)}
	return nil
}

func (policy runtimePolicy) current(provider, network client.Reader) func(context.Context, site.Assignment) error {
	return func(ctx context.Context, assignment site.Assignment) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		invalid := errors.New("runtime assignment is not the current authorized device incarnation")
		if assignment.Validate() != nil || assignment.Operation.Kind != "DeviceInstallation" || !time.Now().Before(assignment.Deadline) {
			return invalid
		}
		namespace, name, ok := strings.Cut(assignment.Device, "/")
		if !ok {
			return invalid
		}
		var operation ops.DeviceInstallation
		if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: assignment.Operation.Name}, &operation); err != nil {
			return err
		}
		var spec ops.DeviceInstallationSpec
		if json.Unmarshal(assignment.Inputs, &spec) != nil || !reflect.DeepEqual(spec, operation.Spec) || spec.RuntimeNetwork == nil || operation.DeletionTimestamp != nil || operation.Spec.DeviceRef.Name != name || operation.Status.Admission == nil || operation.Status.Admission.Fence != assignment.Fence {
			return invalid
		}
		digest, err := custody.SpecDigest(spec)
		if err != nil || digest != assignment.InputDigest {
			return invalid
		}
		var device inventory.Device
		if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &device); err != nil {
			return err
		}
		if operation.Labels[ops.LabelDeviceUID] != string(device.UID) {
			return invalid
		}
		var held ops.DeviceCustody
		if err := provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &held); err != nil {
			return err
		}
		active := held.Spec.ActiveOperation
		if held.Spec.Fence != assignment.Fence || active == nil || active.OperationReference != assignment.Operation || active.Fence != assignment.Fence || active.InputDigest != assignment.InputDigest || !reflect.DeepEqual(active.Snapshot, assignment.Snapshot) || !active.Deadline.Time.Equal(assignment.Deadline) || !active.AdmittedAt.Time.Equal(assignment.AdmittedAt) {
			return invalid
		}
		return policy.checker(provider, network)(ctx, &custody.Admission{Operation: &operation, Device: &device, Reader: provider}, *spec.RuntimeNetwork)
	}
}
