package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/sealed"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
)

// Per-kind deadlines. The site worker stops at the deadline exactly; the
// coordinator fails the operation only after the deadline plus
// Config.SkewMargin.
const (
	// InstallationDeadline matches the Redfish executor's install bound.
	InstallationDeadline = 40 * time.Minute
)

// Kind-specific refusal reasons.
const (
	// ReasonBootstrapUnavailable: the sealed payload an installation names
	// is missing or does not match it.
	ReasonBootstrapUnavailable = "BootstrapUnavailable"
	// ReasonBootstrapUnsupported: the site cannot yet hand bootstrap data
	// to the server.
	ReasonBootstrapUnsupported = "BootstrapUnsupported"
	ReasonBootInterfaceUnknown = "BootInterfaceUnknown"
	// A wipe plans a drive it cannot clean. The wipe fails and nothing is
	// sent, so the release's cleaning gate stays open.
	ReasonDriveMissing   = "DriveMissing"
	ReasonDriveUncovered = "DriveUncovered"
	// ReasonBootAddress means the boot address claim's source could not be
	// read. The operation waits and is checked again.
	ReasonBootAddress = "BootAddressUnavailable"
	// ReasonBootAddressMismatch means the boot address claim is not the
	// operation's own, or does not hold its address. The operation fails.
	ReasonBootAddressMismatch = "BootAddressClaimMismatch"
	// ReasonBootAddressUnsupported means no check is registered for the
	// boot address claim's kind, so it can never be checked.
	ReasonBootAddressUnsupported = "UnsupportedBootAddressClaim"
	// Reasons every site's install and wipe workers raise.
	ReasonTargetUnsupported = "TargetUnsupported"
	ReasonTargetDisks       = "TargetDisksUnknown"
	ReasonInputsUnreadable  = "InputsUnreadable"
	// ReasonImageIncompatible is raised by an install worker that reads the
	// server's firmware mode and finds the image does not list it.
	ReasonImageIncompatible = "ImageIncompatible"
	// Reasons a site raises when an operation's boot network input does not
	// fit the site's DHCP.
	ReasonBootNetworkRequired    = "BootNetworkRequired"
	ReasonBootNetworkUnsupported = "BootNetworkUnsupported"
)

// workerReasons are the reasons every site's install and wipe workers
// raise before sending anything.
var workerReasons = []Reason{{Name: ReasonTargetUnsupported, RaisedBy: RaisedByWorker}, {Name: ReasonTargetDisks, RaisedBy: RaisedByWorker}, {Name: ReasonInputsUnreadable, RaisedBy: RaisedByWorker},
	{Name: ReasonBootNetworkRequired, RaisedBy: RaisedByWorker}, {Name: ReasonBootNetworkUnsupported, RaisedBy: RaisedByWorker}}

// NoBootNetwork refuses a boot address at a site whose DHCP Fleet does not
// synchronize. Every such site's install and wipe workers call it.
func NoBootNetwork(network *ops.BootNetworkInput) *Refusal {
	if network != nil {
		return refuse(ReasonBootNetworkUnsupported, "this site's DHCP is not synchronized, so it cannot serve a boot address")
	}
	return nil
}

// networkBootReasons are the coordinator's reasons for a network boot's
// inputs.
var networkBootReasons = []Reason{{Name: ReasonBootInterfaceUnknown, RaisedBy: RaisedByCoordinator}, {Name: ReasonBootAddress, RaisedBy: RaisedByCoordinator},
	{Name: ReasonBootAddressMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonBootAddressUnsupported, RaisedBy: RaisedByCoordinator}}

// checkNetworkBoot requires the boot interface to have a MAC in Device
// inventory and a boot address, when given, to still be bound to the
// operation's claim. The check is the one registered for the claim's kind;
// a kind with none is refused for good.
func checkNetworkBoot(ctx context.Context, admission *Admission, kind, bootInterface string, network *ops.BootNetworkInput) *Refusal {
	found := false
	var named []string
	for _, iface := range admission.Device.Spec.Interfaces {
		if iface.MACAddress == "" {
			continue
		}
		named = append(named, quoteBounded(iface.Name))
		if iface.Name == bootInterface {
			found = true
		}
	}
	if !found {
		if len(named) == 0 {
			return refuse(ReasonBootInterfaceUnknown, "the Device records no interface with a MAC address, so spec.bootInterface %s names none", quoteBounded(bootInterface))
		}
		return refuse(ReasonBootInterfaceUnknown, "the Device records no interface %s with a MAC address: spec.bootInterface names one of the Device's spec.interfaces, which with a MAC address are %s", quoteBounded(bootInterface), interfaceList(named))
	}
	if network == nil {
		return nil
	}
	return checkAddressClaim(ctx, admission, kind, *network)
}

const (
	maxListedInterfaces     = 8
	maxListedInterfaceBytes = 620
)

func interfaceList(named []string) string {
	var listed []string
	size := 0
	for _, name := range named {
		if len(listed) == maxListedInterfaces || size+len(name) > maxListedInterfaceBytes {
			break
		}
		listed = append(listed, name)
		size += len(name) + len(", ")
	}
	if len(listed) == 0 {
		return fmt.Sprintf("%d interfaces", len(named))
	}
	out := strings.Join(listed, ", ")
	if rest := len(named) - len(listed); rest > 0 {
		out += fmt.Sprintf(" and %d more", rest)
	}
	return out
}

const maxQuotedName = 72

func quoteBounded(name string) string {
	quoted := strconv.QuoteToASCII(name)
	if len(quoted) > maxQuotedName {
		return quoted[:maxQuotedName] + "..."
	}
	return quoted
}

// checkAddressClaim requires an operation's recorded address to still be
// bound to the operation's own claim, through the check registered for the
// claim's kind.
func checkAddressClaim(ctx context.Context, admission *Admission, kind string, network ops.BootNetworkInput) *Refusal {
	claim := network.AddressClaim
	check := admission.Registry.BootAddressClaim(claim.APIGroup, claim.Kind)
	if check == nil {
		return refuse(ReasonBootAddressUnsupported, "boot address claims of kind %s/%s cannot be checked", claim.APIGroup, claim.Kind)
	}
	if err := check(ctx, admission.Reader, admission.Operation, kind, network); errors.Is(err, bootaddress.ErrUnreachable) {
		// Fail closed without deciding: the claim may still hold the address.
		refusal := refuse(ReasonBootAddress, "waiting: the boot address claim %s could not be read: %v", claim.Name, err)
		refusal.Retry = true
		return refusal
	} else if err != nil {
		refusal := refuse(ReasonBootAddressMismatch, "the boot address claim %s does not hold %s: %v", claim.Name, network.Address, err)
		// Only an allocation's installation shows its message to a customer.
		if installation, ok := admission.Operation.(*ops.DeviceInstallation); ok && allocationName(installation) != "" {
			refusal.Detail, refusal.Message = refusal.Message, "the network address set aside for this installation is no longer reserved for it, so nothing was installed"
		}
		return refusal
	}
	return nil
}

const installationEvidenceLimit = 8 << 10

var gv = ops.GroupVersion

// InstallationName is the only name a DeviceInstallation may have: its
// allocation and the Installation it fulfills.
func InstallationName(allocation, requestUID string) string {
	sum := sha256.Sum256([]byte(requestUID))
	return allocation + "-install-" + hex.EncodeToString(sum[:])[:12]
}

// WipeName is the only name a DeviceWipe may have: its allocation and step.
func WipeName(allocation string, step int32) string {
	return allocation + "-wipe-" + strconv.Itoa(int(step))
}

func allocationName(operation ops.Operation) string {
	if reference := operation.Envelope().Authority.AllocationRef; reference != nil {
		return reference.Name
	}
	return ""
}

func validateSteps(steps []ops.StepEvidence) error {
	if len(steps) > 10 {
		return errors.New("evidence records at most 10 steps")
	}
	for _, step := range steps {
		if step.Name == "" || len(step.Name) > 63 {
			return errors.New("a step name is 1 to 63 characters")
		}
	}
	return nil
}

// DeviceInstallationKind is the registry entry for DeviceInstallation.
func DeviceInstallationKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceInstallation"),
		New:     func() ops.Operation { return &ops.DeviceInstallation{} },
		NewList: func() client.ObjectList { return &ops.DeviceInstallationList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceInstallationList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceInstallation).Spec)
		},
		Naming: DeterministicName,
		Steps:  ops.InstallSteps,
		Name: func(operation ops.Operation) string {
			return InstallationName(allocationName(operation), operation.GetLabels()[ops.LabelInstallationUID])
		},
		Deadline:      InstallationDeadline,
		DeadlineFor:   installationDeadline,
		BootInterface: func(operation ops.Operation) string { return operation.(*ops.DeviceInstallation).Spec.BootInterface },
		Check: func(ctx context.Context, admission *Admission) *Refusal {
			installation := admission.Operation.(*ops.DeviceInstallation)
			if installation.Spec.BootstrapSecretRef != nil {
				if installation.Spec.Bootstrap != nil {
					return refuse(ReasonServiceInstallInputs, "an installation names a bootstrap Secret or a sealed payload, not both")
				}
				if !serviceInstallation(installation) {
					return refuse(ReasonBootstrapUnsupported, "only a staff installation names a bootstrap Secret")
				}
			}
			if installation.Spec.OverwriteMembersWithAbsentPartners && !serviceInstallation(installation) {
				return refuse(ReasonServiceInstallInputs, "only a staff installation overwrites members whose partners are absent")
			}
			if refusal := AbsentPartnersNeedNetworkBoot(installation.Spec); refusal != nil {
				return refusal
			}
			if refusal := checkPublicUserData(installation); refusal != nil {
				return refusal
			}
			if refusal := checkInputsSize(installation.Spec); refusal != nil {
				return refusal
			}
			if serviceInstallation(installation) {
				if refusal := checkServiceInstallation(ctx, admission); refusal != nil {
					return refusal
				}
			} else if installation.Spec.HTTPSInstall != nil {
				if refusal := checkAllocationHTTPSInstall(ctx, admission); refusal != nil {
					return refusal
				}
			}
			if installation.Spec.BootstrapSecretRef != nil {
				if refusal := resolveBootstrapSecret(ctx, admission, installation); refusal != nil {
					return refusal
				}
			}
			// The sealed payload must exist and match at this custody update.
			if reference := installation.Spec.Bootstrap; reference != nil {
				if installation.Spec.Delivery.Method == ops.DeliveryVirtualMedia {
					return refuse(ReasonBootstrapUnsupported, "virtual media cannot deliver the admitted customer seed")
				}
				if carriers, ok := admission.Sites.(PayloadCarriers); ok && !carriers.CarriesPayloads(admission.Device) {
					return refuse(ReasonBootstrapUnsupported, "a site serving the Device cannot receive bootstrap data")
				}
				payload := &ops.SealedPayload{}
				if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: reference.Ref}, payload); apierrors.IsNotFound(err) {
					return refuse(ReasonBootstrapUnavailable, "the sealed bootstrap payload cannot be read")
				} else if err != nil {
					return undecided(ReasonBootstrapUnavailable, "waiting: the sealed bootstrap payload could not be read: %v", err)
				}
				if sealed.Verify(payload, installation.Name, *reference) != nil {
					return refuse(ReasonBootstrapUnavailable, "the sealed bootstrap payload does not match the operation")
				}
			}
			if allocationName(installation) != "" {
				if refusal := checkPredecessor(ctx, admission); refusal != nil {
					return refusal
				}
			}
			if refusal := checkDelivery(admission, &installation.Spec); refusal != nil {
				return refusal
			}
			// After the delivery check, which waits for a site that has not
			// reported yet, so a missing report is not taken for a no.
			if refusal := checkSitesCarryPublicUserData(ctx, admission, installation); refusal != nil {
				return refusal
			}
			if refusal := checkNetworkBoot(ctx, admission, "DeviceInstallation", installation.Spec.BootInterface, installation.Spec.BootNetwork); refusal != nil {
				return refusal
			}
			if report := installation.Spec.Delivery.ReportAddress; report != nil {
				return checkAddressClaim(ctx, admission, "DeviceInstallation", *report)
			}
			return nil
		},
		SnapshotExtra: func(admission *Admission) map[string]string {
			extra := map[string]string{ExtraDeliveryMethod: string(admission.Operation.(*ops.DeviceInstallation).Spec.Delivery.Method), SnapshotInstallOverwritten: InstallOverwrittenAccepted,
				SnapshotInstallPartnerAbsent: InstallPartnerAbsentAccepted}
			if admission.Operation.(*ops.DeviceInstallation).Spec.HTTPSInstall != nil && admission.Row.Creator == CreatorMetalProvider && admission.Row.Authority == AuthorityAllocation {
				extra[SnapshotInstallationUID] = admission.Operation.GetLabels()[ops.LabelInstallationUID]
			}
			// The Redfish System discovery read with the recorded UUID, as
			// power records it, so a site needs no enrollment to find it.
			if system := discoveredSystem(admission.Device); system != nil && system.ID != "" {
				extra[SnapshotSystemID] = system.ID
			}
			if admission.Bootstrap != nil {
				maps.Copy(extra, admission.Bootstrap.Snapshot())
			}
			// An older site ignores the text but refuses this record.
			if installation := admission.Operation.(*ops.DeviceInstallation); installation.Spec.PublicUserData != "" {
				maps.Copy(extra, sealed.PublicUserDataSnapshot(installation.Name, installation.Spec.PublicUserData))
			}
			return extra
		},
		Outcome: OutcomeInstall,
		Disk:    DiskInstalls,
		Reasons: installationReasons(),
		Evidence: StrictEvidence(installationEvidenceLimit, func(operation ops.Operation, evidence *ops.InstallationEvidence) error {
			if err := validateVerifiedBootstrap(operation.(*ops.DeviceInstallation), evidence.InstallerVerifiedBootstrap); err != nil {
				return err
			}
			if err := validateFirstBoot(evidence.FirstBoot); err != nil {
				return err
			}
			if err := validateOverwrittenMembers(evidence.OverwrittenMembers); err != nil {
				return err
			}
			if evidence.OverwriteMembersWithAbsentPartners && !operation.(*ops.DeviceInstallation).Spec.OverwriteMembersWithAbsentPartners {
				return errors.New("the evidence records overwriteMembersWithAbsentPartners, which the installation did not set")
			}
			return validateSteps(evidence.Steps)
		}),
		// Every site's installation worker returns evidence with its
		// success, so a success without any proves nothing.
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveInstallation),
	}
}

// DeviceWipeKind is the registry entry for DeviceWipe.
func DeviceWipeKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceWipe"),
		New:     func() ops.Operation { return &ops.DeviceWipe{} },
		NewList: func() client.ObjectList { return &ops.DeviceWipeList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceWipeList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceWipe).Spec)
		},
		Naming:  DeterministicName,
		Steps:   ops.WipeSteps,
		Outcome: OutcomeWipe,
		Disk:    DiskErases,
		Name: func(operation ops.Operation) string {
			wipe := operation.(*ops.DeviceWipe)
			if recovery := wipe.Spec.Recovery; recovery != nil {
				return WipeName(recovery.Name, wipe.Spec.Step)
			}
			if request := wipe.Spec.WipeRequest; request != nil {
				return WipeName(request.Name, wipe.Spec.Step)
			}
			return WipeName(allocationName(operation), wipe.Spec.Step)
		},
		Deadline:      WipeDeadline,
		DeadlineFor:   wipeDeadline,
		BootInterface: func(operation ops.Operation) string { return operation.(*ops.DeviceWipe).Spec.BootInterface },
		Check: func(ctx context.Context, admission *Admission) *Refusal {
			wipe := admission.Operation.(*ops.DeviceWipe)
			if refusal := checkWipeDelivery(admission); refusal != nil {
				return refusal
			}
			if refusal := checkNetworkBoot(ctx, admission, "DeviceWipe", wipe.Spec.BootInterface, wipe.Spec.BootNetwork); refusal != nil {
				return refusal
			}
			if refusal := checkWipePlan(ctx, admission); refusal != nil {
				return refusal
			}
			if refusal := uncleanableDrive(wipe); refusal != nil {
				return refusal
			}
			return checkWipeTime(wipe)
		},
		SnapshotExtra: wipeSnapshot,
		Reasons:       append(append([]Reason{{Name: ReasonPlanMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonRecoveryMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonWipeRequestMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator}, {Name: ReasonDriveMissing, RaisedBy: RaisedByCoordinator}, {Name: ReasonDriveUncovered, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeliveryMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeliveryNotOffered, RaisedBy: RaisedByCoordinator}, {Name: ReasonWipeTooLong, RaisedBy: RaisedByCoordinator}, {Name: ReasonMediaWindowRefused, RaisedBy: RaisedByWorker}}, networkBootReasons...), workerReasons...),
		Evidence:      StrictEvidence(wipeEvidenceLimit, validateWipeEvidence),
		// A wipe's success frees its server for the next holder, so it
		// counts only with proof for each drive the wipe was admitted to
		// clean.
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveWipe),
	}
}

// proveWipe accepts a wipe's success only when its evidence proves the
// admitted plan: the pinned policy's digest, at least one step, and each
// planned drive by name, compared as sorted lists. A list of the right length
// is not enough. The CRD already holds the plan to one drive or more and the
// digest to a sha256 value, so a bare empty plan or digest is not checked
// here. The clean handoff also refuses an empty plan. Evidence that names
// drives by serial number, as every wipe of a physical server's does, must
// prove each of them too.
func proveWipe(operation ops.Operation, evidence *ops.WipeEvidence) error {
	wipe := operation.(*ops.DeviceWipe)
	if evidence.PolicyDigest != wipe.Spec.Policy.Digest || len(evidence.Steps) == 0 {
		return errors.New("the wipe's evidence is missing or for another policy")
	}
	names := make([]string, 0, len(wipe.Spec.Drives))
	for _, drive := range wipe.Spec.Drives {
		names = append(names, drive.Name)
	}
	wiped := slices.Clone(evidence.WipedDisks)
	slices.Sort(names)
	slices.Sort(wiped)
	if !slices.Equal(names, wiped) {
		return errors.New("the wipe's evidence does not account for every drive")
	}
	if len(evidence.Drives) != 0 {
		return WipeProvesDrives(wipe, evidence)
	}
	return nil
}

// checkWipePlan admits a wipe only if its plan is exactly what the shared
// planner makes from its allocation's pinned policy and manifest and the
// drives discovery reports now, and only if every planned drive can be
// cleaned.
func checkWipePlan(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceWipe)
	if wipe.Spec.WipeRequest != nil || wipe.Spec.Authority.ServiceRequest != nil {
		return checkRequestWipe(ctx, admission)
	}
	reference := wipe.Spec.Authority.AllocationRef
	if reference == nil {
		return refuse(ReasonPlanMismatch, "a wipe names no allocation")
	}
	if wipe.Spec.Recovery != nil {
		return checkRecoveryWipe(ctx, admission)
	}
	allocation := &metal.MachineAllocation{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: reference.Name}, allocation); err != nil {
		return refuse(ReasonPlanMismatch, "the wipe's allocation cannot be read: %v", err)
	}
	if refusal := storageUnread(admission.Device, ReasonPlanMismatch); refusal != nil {
		return refusal
	}
	pin := allocation.Spec.CleaningPolicy
	plan, err := cleaning.Plan(pin.Spec, allocation.Spec.Drives, cleaning.StorageOf(admission.Device), nil)
	if err != nil {
		return refuse(ReasonPlanMismatch, "the wipe cannot be planned: %v", err)
	}
	if wipe.Spec.Policy != pin.CleaningPolicyReference || wipe.Spec.Assurance != pin.Spec.Assurance || !equality.Semantic.DeepEqual(wipe.Spec.Drives, plan) {
		return refuse(ReasonPlanMismatch, "the wipe's plan differs from the plan its allocation and current discovery give")
	}
	return nil
}

// ReasonRecoveryMismatch means a recovery's wipe is not for the recovery that
// holds the Device, or that recovery recorded no acceptance to plan it from.
const ReasonRecoveryMismatch = "RecoveryMismatch"

// checkRecoveryWipe admits a DeviceReleaseRecovery's wipe only while that
// recovery holds the Device, and only if its plan is exactly what the shared
// planner makes from the cleaning policy, manifest and boot interface the
// recovery accepted and the drives discovery reports now. The recovery's
// allocation may be deleted, so the plan reads nothing from it. While it
// exists, a policy other than the one it pinned is checked again.
func checkRecoveryWipe(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceWipe)
	name := wipe.Spec.Recovery.Name
	if held := admission.Custody.Spec.Holder.Recovery; held == nil || held.Name != name {
		return refuse(ReasonRecoveryMismatch, "recovery %s does not hold the Device", quoteBounded(name))
	}
	recovery := &ops.DeviceReleaseRecovery{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: name}, recovery); apierrors.IsNotFound(err) {
		return refuse(ReasonRecoveryMismatch, "recovery %s does not exist", quoteBounded(name))
	} else if err != nil {
		return undecided(ReasonRecoveryMismatch, "waiting: recovery %s could not be read: %v", quoteBounded(name), err)
	}
	accepted := recovery.Status.Acceptance
	if accepted == nil {
		return refuse(ReasonRecoveryMismatch, "recovery %s recorded no acceptance", quoteBounded(name))
	}
	if digest, err := SpecDigest(recovery.Spec); err != nil || digest != accepted.InputDigest {
		return refuse(ReasonRecoveryMismatch, "recovery %s changed since it was accepted", quoteBounded(name))
	}
	if recovery.Spec.AllocationRef.Name != wipe.Spec.Authority.AllocationRef.Name || recovery.Spec.DeviceRef != wipe.Spec.DeviceRef || recovery.Labels[ops.LabelDeviceUID] != wipe.Labels[ops.LabelDeviceUID] {
		return refuse(ReasonRecoveryMismatch, "the wipe is for another allocation or Device than recovery %s", quoteBounded(name))
	}
	if refusal := storageUnread(admission.Device, ReasonPlanMismatch); refusal != nil {
		return refusal
	}
	pin := accepted.Pin
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(admission.Device), nil)
	if err != nil {
		return refuse(ReasonPlanMismatch, "the wipe cannot be planned: %v", err)
	}
	if wipe.Spec.Policy != pin.CleaningPolicy.CleaningPolicyReference || wipe.Spec.Assurance != pin.CleaningPolicy.Spec.Assurance || wipe.Spec.BootInterface != pin.BootInterface || !equality.Semantic.DeepEqual(wipe.Spec.Drives, plan) {
		return refuse(ReasonPlanMismatch, "the wipe's plan differs from the plan its recovery and current discovery give")
	}
	return checkRecoveryPolicy(ctx, admission, recovery)
}

// uncleanableDrive refuses a wipe whose checked plan has a drive it cannot
// clean: Fleet cannot account for that drive's data. Nothing is sent, the
// wipe ends Failed, and the release's cleaning gate stays open.
func uncleanableDrive(wipe *ops.DeviceWipe) *Refusal {
	for _, d := range wipe.Spec.Drives {
		switch d.State {
		case ops.DriveMissing:
			return refuse(ReasonDriveMissing, "drive %s (%s) is pinned but discovery no longer reports it", d.Name, d.SerialNumber)
		case ops.DriveUncovered:
			return refuse(ReasonDriveUncovered, "no qualified method of the pinned policy cleans drive %s (%s)", d.Name, d.SerialNumber)
		}
	}
	return nil
}

// DefaultRegistry registers the built-in kinds and the operations table rows
// for them.
func DefaultRegistry() (*Registry, error) {
	registry := NewRegistry()
	for _, kind := range []Kind{DeviceInstallationKind(), DeviceWipeKind(), DevicePowerOperationKind(), DeviceCommissioningKind(), DeviceDiskWipeKind(), DeviceBMCResetKind(), DeviceManagementSessionKind()} {
		if err := registry.Register(kind); err != nil {
			return nil, err
		}
	}
	for _, rule := range slices.Concat(DefaultRules(), CommissioningRules(), PowerRules(), DiskWipeRules(), BMCResetRules(), SessionRules()) {
		if err := registry.AddRule(rule); err != nil {
			return nil, err
		}
	}
	// IPAM's claim is the only boot address claim kind built in.
	if err := registry.RegisterBootAddressClaim(bootaddress.GVK.Group, bootaddress.GVK.Kind, bootaddress.Verify); err != nil {
		return nil, err
	}
	return registry, nil
}

// DefaultRules is the operations table of #174 for installation and wipe,
// plus the staff installation row: staff install a free Device by service
// request, under a generated name; and the free server's wipe, which the
// release controller makes for a staff DeviceWipeRequest. PowerRules holds
// the power rows.
func DefaultRules() []Rule {
	return []Rule{
		{Kind: "DeviceInstallation", Creator: CreatorMetalProvider, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderAllocation}, Queue: true},
		{Kind: "DeviceInstallation", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}, Naming: GeneratedName},
		{Kind: "DeviceWipe", Creator: CreatorReleaseController, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderRelease}, Queue: true},
		// A free server's verified wipe, for a staff DeviceWipeRequest. It
		// never queues: a server that is not free refuses it.
		{Kind: "DeviceWipe", Creator: CreatorReleaseController, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}, Expires: true},
	}
}

// items adapts a typed item slice to operations.
func items[T any, P interface {
	*T
	ops.Operation
}](list []T) []ops.Operation {
	out := make([]ops.Operation, 0, len(list))
	for index := range list {
		out = append(out, P(&list[index]))
	}
	return out
}
