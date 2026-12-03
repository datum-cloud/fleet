package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/runtimeinstallv2"
	"go.datum.net/fleet/internal/sealed"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
)

// Per-kind deadlines. The site worker stops at the deadline exactly; the
// coordinator declares OutcomeUnknown only after the deadline plus
// Config.SkewMargin.
const (
	// InstallationDeadline matches the Redfish executor's install bound.
	InstallationDeadline = 40 * time.Minute
	// WipeDeadline matches the Redfish executor's cleanup bound.
	WipeDeadline = 40 * time.Minute
	// RecoveryDeadline bounds how long a recovery waits for the sites to
	// confirm its fence.
	RecoveryDeadline = 10 * time.Minute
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
	ReasonHoldMismatch         = "HoldMismatch"
	ReasonNotSettleable        = "NotSettleable"
	ReasonNotRetryable         = "NotRetryable"
	ReasonRetryAuthorized      = "RetryAlreadyAuthorized"
	ReasonDisposalRequired     = "DisposalRequired"
	ReasonInvalidResolve       = "InvalidResolve"
	// A wipe plans a drive it cannot clean. The wipe is admitted and held
	// at once: nothing is sent, and DisposeDrive settles the hold.
	ReasonDriveMissing   = "DriveMissing"
	ReasonDriveUncovered = "DriveUncovered"
	// A DisposeDrive names a drive the held wipe did not hold for, or one
	// discovery still reports.
	ReasonDisposalInvalid = "DisposalInvalid"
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
	for _, iface := range admission.Device.Spec.Interfaces {
		if iface.Name == bootInterface && iface.MACAddress != "" {
			found = true
		}
	}
	if !found {
		return refuse(ReasonBootInterfaceUnknown, "the Device records no interface %q with a MAC address", bootInterface)
	}
	if network == nil {
		return nil
	}
	return checkAddressClaim(ctx, admission, kind, *network)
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
		return refuse(ReasonBootAddressMismatch, "the boot address claim %s does not hold %s: %v", claim.Name, network.Address, err)
	}
	return nil
}

const evidenceLimit = 4096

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
	if len(steps) > 8 {
		return errors.New("evidence records at most 8 steps")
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
		Name: func(operation ops.Operation) string {
			return InstallationName(allocationName(operation), operation.GetLabels()[ops.LabelInstallationUID])
		},
		Deadline: InstallationDeadline,
		DeadlineFor: func(operation ops.Operation) time.Duration {
			return DeliveryDeadline(operation.(*ops.DeviceInstallation).Spec.Delivery)
		},
		Effectful:     true,
		BootInterface: func(operation ops.Operation) string { return operation.(*ops.DeviceInstallation).Spec.BootInterface },
		Check: func(ctx context.Context, admission *Admission) *Refusal {
			installation := admission.Operation.(*ops.DeviceInstallation)
			if input := installation.Spec.RuntimeV2; input != nil {
				_, _, network, err := runtimeinstallv2.Validate(installation.Spec, installation.Name, 1)
				if err != nil || network.Device.Name != admission.Device.Name || network.Device.Namespace != admission.Device.Namespace || network.Device.UID != string(admission.Device.UID) || admission.Registry.RuntimeV2Check == nil {
					return refuse(ReasonBootNetworkUnsupported, "v2 installation requires exact retained inputs and an authenticated source authority checker")
				}
				if err := admission.Registry.RuntimeV2Check(ctx, admission, *input); err != nil {
					return refuse(ReasonBootNetworkUnsupported, "v2 installation source, disk, network claims or transport could not be verified")
				}
			}
			// The sealed payload must exist and match at this custody update.
			// The sweep never deletes the payload of an operation that has
			// not ended, so it stays until the site has it.
			if reference := installation.Spec.Bootstrap; reference != nil {
				if installation.Spec.Delivery.Method == ops.DeliveryVirtualMedia {
					return refuse(ReasonBootstrapUnsupported, "virtual media cannot deliver the admitted customer seed")
				}
				if carriers, ok := admission.Sites.(PayloadCarriers); ok && !carriers.CarriesPayloads(admission.Device) {
					return refuse(ReasonBootstrapUnsupported, "a site serving the Device cannot receive bootstrap data")
				}
				payload := &ops.SealedPayload{}
				if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: reference.Ref}, payload); err != nil {
					// Like every kind check, a read that fails refuses: the
					// operation ends Failed and nothing is sent.
					return refuse(ReasonBootstrapUnavailable, "the sealed bootstrap payload cannot be read")
				}
				if sealed.Verify(payload, installation.Name, *reference) != nil {
					return refuse(ReasonBootstrapUnavailable, "the sealed bootstrap payload does not match the operation")
				}
			}
			if refusal := checkDelivery(admission, &installation.Spec); refusal != nil {
				return refusal
			}
			if refusal := checkNetworkBoot(ctx, admission, "DeviceInstallation", installation.Spec.BootInterface, installation.Spec.BootNetwork); refusal != nil {
				return refusal
			}
			if runtime := installation.Spec.RuntimeNetwork; runtime != nil {
				if installation.Spec.Delivery.Method != ops.DeliveryNetworkBoot || installation.Spec.BootNetwork == nil || admission.Registry.RuntimeNetworkCheck == nil {
					return refuse(ReasonBootNetworkUnsupported, "runtime handoff requires an admitted network boot and runtime claim checker")
				}
				if err := admission.Registry.RuntimeNetworkCheck(ctx, admission, *runtime); err != nil {
					return refuse(ReasonBootNetworkUnsupported, "runtime network claim could not be verified")
				}
			}
			if report := installation.Spec.Delivery.ReportAddress; report != nil {
				return checkAddressClaim(ctx, admission, "DeviceInstallation", *report)
			}
			return nil
		},
		SnapshotExtra: func(admission *Admission) map[string]string {
			return map[string]string{ExtraDeliveryMethod: string(admission.Operation.(*ops.DeviceInstallation).Spec.Delivery.Method)}
		},
		Settles: []SettleRule{{Held: "DeviceInstallation"}},
		Reasons: append(append(append([]Reason{{Name: ReasonBootstrapUnavailable, RaisedBy: RaisedByCoordinator}, {Name: ReasonImageIncompatible, RaisedBy: RaisedByWorker}, {Name: ReasonBootstrapUnsupported, RaisedBy: RaisedByBoth}}, networkBootReasons...), workerReasons...), deliveryReasons...),
		Evidence: StrictEvidence(evidenceLimit, func(operation ops.Operation, evidence *ops.InstallationEvidence) error {
			if operation.(*ops.DeviceInstallation).Spec.RuntimeV2 != nil {
				return errors.New("experimental boot evidence cannot satisfy installation success without an operator acceptance policy")
			}
			if operation.(*ops.DeviceInstallation).Spec.RuntimeNetwork != nil {
				seen := map[string]bool{}
				for _, step := range evidence.Steps {
					if seen[step.Name] || step.CompletedAt.IsZero() {
						return errors.New("runtime proof steps must be unique and timestamped")
					}
					seen[step.Name] = true
				}
				for _, required := range []string{"installer", "disk", "runtime-network-transition", "runtime-authenticated"} {
					if !seen[required] {
						return errors.New("runtime installation lacks handoff and authenticated runtime evidence")
					}
				}
			}
			// A success must prove the installer verified exactly the admitted
			// bootstrap data on the target disk, and nothing when there was none.
			want := ""
			if reference := operation.(*ops.DeviceInstallation).Spec.Bootstrap; reference != nil {
				want = reference.Digest
			}
			if evidence.InstallerVerifiedBootstrap != want {
				return errors.New("the evidence does not prove the installer verified the admitted bootstrap data on disk")
			}
			return validateSteps(evidence.Steps)
		}),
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
		Naming: DeterministicName,
		Name: func(operation ops.Operation) string {
			return WipeName(allocationName(operation), operation.(*ops.DeviceWipe).Spec.Step)
		},
		Deadline:      WipeDeadline,
		Effectful:     true,
		BootInterface: func(operation ops.Operation) string { return operation.(*ops.DeviceWipe).Spec.BootInterface },
		Check: func(ctx context.Context, admission *Admission) *Refusal {
			wipe := admission.Operation.(*ops.DeviceWipe)
			if refusal := checkWipeDelivery(admission); refusal != nil {
				return refusal
			}
			if refusal := checkNetworkBoot(ctx, admission, "DeviceWipe", wipe.Spec.BootInterface, wipe.Spec.BootNetwork); refusal != nil {
				return refusal
			}
			return checkWipePlan(ctx, admission)
		},
		// A wipe after release settles an installation hold. A held wipe is
		// settled by a later wipe only after a DeviceRecovery with Retry.
		HoldOnAdmit: holdUncleanableDrive,
		HeldDrives:  heldDrives,
		Settles:     []SettleRule{{Held: "DeviceInstallation"}, {Held: "DeviceWipe", RequiresRetry: true}},
		Retryable:   true,
		Reasons:     append(append([]Reason{{Name: ReasonPlanMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonDriveMissing, RaisedBy: RaisedByCoordinator}, {Name: ReasonDriveUncovered, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeliveryMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeliveryNotOffered, RaisedBy: RaisedByCoordinator}}, networkBootReasons...), workerReasons...),
		Evidence: StrictEvidence(evidenceLimit, func(_ ops.Operation, evidence *ops.WipeEvidence) error {
			if len(evidence.WipedDisks) > 16 {
				return errors.New("evidence records at most 16 disks")
			}
			return validateSteps(evidence.Steps)
		}),
	}
}

// checkWipePlan admits a wipe only if its plan is exactly what the shared
// planner makes from its allocation's pinned policy and manifest and the
// drives discovery reports now, and only if every planned drive can be
// cleaned.
func checkWipePlan(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceWipe)
	reference := wipe.Spec.Authority.AllocationRef
	if reference == nil {
		return refuse(ReasonPlanMismatch, "a wipe names no allocation")
	}
	allocation := &metal.MachineAllocation{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: reference.Name}, allocation); err != nil {
		return refuse(ReasonPlanMismatch, "the wipe's allocation cannot be read: %v", err)
	}
	pin := allocation.Spec.CleaningPolicy
	plan, err := cleaning.Plan(pin.Spec, allocation.Spec.Drives, cleaning.StorageOf(admission.Device), DisposedDriveNames(admission.Custody))
	if err != nil {
		return refuse(ReasonPlanMismatch, "the wipe cannot be planned: %v", err)
	}
	if wipe.Spec.Policy != pin.CleaningPolicyReference || wipe.Spec.Assurance != pin.Spec.Assurance || !equality.Semantic.DeepEqual(wipe.Spec.Drives, plan) {
		return refuse(ReasonPlanMismatch, "the wipe's plan differs from the plan its allocation and current discovery give")
	}
	return nil
}

// holdUncleanableDrive holds a wipe whose checked plan has a drive it cannot
// clean: Fleet cannot account for that drive's data, so the outcome is
// already unknown. Nothing is sent.
func holdUncleanableDrive(_ context.Context, admission *Admission) *Refusal {
	for _, d := range admission.Operation.(*ops.DeviceWipe).Spec.Drives {
		switch d.State {
		case ops.DriveMissing:
			return refuse(ReasonDriveMissing, "drive %s (%s) is pinned but discovery no longer reports it", d.Name, d.SerialNumber)
		case ops.DriveUncovered:
			return refuse(ReasonDriveUncovered, "no qualified method of the pinned policy cleans drive %s (%s)", d.Name, d.SerialNumber)
		}
	}
	return nil
}

// DisposedDriveNames returns the drives a Release holder records as disposed.
func DisposedDriveNames(custody *ops.DeviceCustody) []string {
	var names []string
	if custody != nil && custody.Spec.Holder.Type == ops.HolderRelease {
		for _, d := range custody.Spec.Holder.DisposedDrives {
			names = append(names, d.Name)
		}
	}
	return names
}

// heldDrives returns the drives a wipe's plan cannot clean, which custody
// records with the hold.
func heldDrives(operation ops.Operation) []ops.HeldDrive {
	var out []ops.HeldDrive
	for _, d := range operation.(*ops.DeviceWipe).Spec.Drives {
		if d.State != "" {
			out = append(out, ops.HeldDrive{Name: d.Name, SerialNumber: d.SerialNumber, State: d.State})
		}
	}
	return out
}

// drivesHold reports whether a hold is a wipe held for a drive it could not
// clean, which only DisposeDrive or Retire settles.
func drivesHold(hold *ops.RecoveryHold) bool {
	return hold != nil && hold.Kind == "DeviceWipe" && (hold.Reason == ReasonDriveMissing || hold.Reason == ReasonDriveUncovered)
}

// DeviceRecoveryKind is the registry entry for DeviceRecovery. It sends
// nothing to the server. It is admitted like any operation, raising the
// fence, and applied only after every serving site reports that fence, so
// the held worker has stopped first.
func DeviceRecoveryKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceRecovery"),
		New:     func() ops.Operation { return &ops.DeviceRecovery{} },
		NewList: func() client.ObjectList { return &ops.DeviceRecoveryList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceRecoveryList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceRecovery).Spec)
		},
		Naming:   GeneratedName,
		Deadline: RecoveryDeadline,
		Variant:  func(operation ops.Operation) string { return string(operation.(*ops.DeviceRecovery).Spec.Decision) },
		Reasons: []Reason{{Name: ReasonHoldMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonNotSettleable, RaisedBy: RaisedByCoordinator}, {Name: ReasonNotRetryable, RaisedBy: RaisedByCoordinator},
			{Name: ReasonRetryAuthorized, RaisedBy: RaisedByCoordinator}, {Name: ReasonDisposalRequired, RaisedBy: RaisedByCoordinator}, {Name: ReasonInvalidResolve, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDisposalInvalid, RaisedBy: RaisedByCoordinator}},
		// Retire and Resolve must work on a server whose BMC is
		// unreachable. Settle and Retry still need current discovery.
		SkipsDiscovery: func(operation ops.Operation) bool {
			decision := operation.(*ops.DeviceRecovery).Spec.Decision
			return decision == ops.DecisionRetire || decision == ops.DecisionResolve
		},
		Check: func(ctx context.Context, admission *Admission) *Refusal {
			return checkRecovery(ctx, admission.Operation.(*ops.DeviceRecovery), admission.Custody, admission.Registry, admission)
		},
		Apply: applyRecovery,
		Clears: func(operation ops.Operation) *ops.HeldOperationReference {
			spec := operation.(*ops.DeviceRecovery).Spec
			if spec.Decision == ops.DecisionSettle || spec.Decision == ops.DecisionRetire || spec.Decision == ops.DecisionDisposeDrive {
				return spec.Hold
			}
			return nil
		},
		Retires: func(operation ops.Operation) bool {
			spec := operation.(*ops.DeviceRecovery).Spec
			return spec.Decision == ops.DecisionRetire || (spec.Decision == ops.DecisionResolve && spec.Resolve != nil && spec.Resolve.Holder == ops.HolderRetired)
		},
	}
}

func checkRecovery(ctx context.Context, recovery *ops.DeviceRecovery, custody *ops.DeviceCustody, registry *Registry, admission *Admission) *Refusal {
	spec := recovery.Spec
	if spec.Decision == ops.DecisionResolve {
		resolve := spec.Resolve
		switch {
		case resolve == nil:
			return refuse(ReasonInvalidResolve, "Resolve needs the holder to record")
		case resolve.Holder == ops.HolderAllocation || resolve.Holder == ops.HolderRelease:
			if resolve.AllocationRef == nil || resolve.AllocationRef.Name == "" {
				return refuse(ReasonInvalidResolve, "an %s holder needs its allocation", resolve.Holder)
			}
		case resolve.Holder == ops.HolderNone || resolve.Holder == ops.HolderRetired:
			if resolve.AllocationRef != nil {
				return refuse(ReasonInvalidResolve, "a %s holder has no allocation", resolve.Holder)
			}
		default:
			return refuse(ReasonInvalidResolve, "Resolve cannot record holder %s", resolve.Holder)
		}
		return resolveMatchesAllocations(ctx, admission, resolve)
	}
	hold := custody.Spec.RecoveryHold
	if hold == nil || spec.Hold == nil || spec.Hold.Kind != hold.Kind || spec.Hold.Name != hold.Name || spec.Hold.Fence != hold.Fence {
		return refuse(ReasonHoldMismatch, "the recovery does not name the current hold")
	}
	switch spec.Decision {
	case ops.DecisionSettle:
		held := registry.Kind(hold.Kind)
		if held == nil || held.RecoverySettle == nil {
			return refuse(ReasonNotSettleable, "a %s hold is settled by its settling operations, not by a recovery", hold.Kind)
		}
		return held.RecoverySettle(ctx, &RecoverySettleContext{Hold: *hold, Recovery: recovery, Device: admission.Device, Custody: custody, Now: admission.Now})
	case ops.DecisionRetry:
		if drivesHold(hold) {
			return refuse(ReasonNotRetryable, "a retried wipe would plan the same drive; record DisposeDrive or retire the server")
		}
		if hold.RetryAuthorizedBy != nil {
			return refuse(ReasonRetryAuthorized, "a retry is already authorized for this hold")
		}
		if held := registry.Kind(hold.Kind); held == nil || !held.Retryable {
			return refuse(ReasonNotRetryable, "a DeviceRecovery with Retry does not apply to a %s hold", hold.Kind)
		}
		for _, kind := range registry.Kinds() {
			for _, rule := range kind.Settles {
				if rule.Held == hold.Kind && rule.RequiresRetry {
					return nil
				}
			}
		}
		return refuse(ReasonNotRetryable, "no kind settles a %s hold after a retry", hold.Kind)
	case ops.DecisionRetire:
		if custody.Spec.Holder.Type == ops.HolderRelease && (spec.DiskDisposal == nil || spec.DiskDisposal.Reference == "") {
			return refuse(ReasonDisposalRequired, "retiring from Release records how the disks were disposed of")
		}
		return nil
	case ops.DecisionDisposeDrive:
		_, refusal := disposedDrive(ctx, recovery, custody, admission)
		return refusal
	}
	return refuse(ReasonCreatorNotPermitted, "unknown decision %q", spec.Decision)
}

// disposedDrive checks a DisposeDrive and returns the disposed drive's serial
// number. The hold must be a wipe held for drives it could not clean, the
// holder Release, and the drive one that custody recorded with that hold and
// that is not already disposed of. Discovery must no longer report it: an
// uncovered drive is pulled before its disposal is recorded.
func disposedDrive(_ context.Context, recovery *ops.DeviceRecovery, custody *ops.DeviceCustody, admission *Admission) (string, *Refusal) {
	hold, drive := custody.Spec.RecoveryHold, recovery.Spec.Drive
	switch {
	case !drivesHold(hold):
		return "", refuse(ReasonNotSettleable, "DisposeDrive settles only a wipe held for a drive it could not clean")
	case custody.Spec.Holder.Type != ops.HolderRelease:
		return "", refuse(ReasonDisposalInvalid, "DisposeDrive applies only while the server is in Release")
	case drive == nil || drive.Reference == "":
		return "", refuse(ReasonDisposalInvalid, "DisposeDrive names the drive and a disposal reference")
	case slices.Contains(DisposedDriveNames(custody), drive.Name):
		return "", refuse(ReasonDisposalInvalid, "drive %s is already disposed of", drive.Name)
	}
	// Custody recorded, when it formed the hold, the drives the held wipe
	// could not clean. Only those can be disposed of; a same-name wipe
	// created later never matches custody, and its plan is never read.
	i := slices.IndexFunc(hold.Drives, func(d ops.HeldDrive) bool { return d.Name == drive.Name })
	if i < 0 {
		return "", refuse(ReasonDisposalInvalid, "the hold records no drive %s the wipe could not clean", drive.Name)
	}
	serial := hold.Drives[i].SerialNumber
	if storage := cleaning.StorageOf(admission.Device); storage == nil || slices.ContainsFunc(storage.Drives, func(d inventory.ObservedDrive) bool { return d.SerialNumber == serial }) {
		return "", refuse(ReasonDisposalInvalid, "discovery still reports drive %s (%s), or reports no drives; pull it first", drive.Name, serial)
	}
	return serial, nil
}

// resolveMatchesAllocations requires the holder a Resolve records to agree
// with the Device's live MachineAllocations: none for None or Retired, and
// exactly the one named, Releasing for Release, for Allocation and Release.
func resolveMatchesAllocations(ctx context.Context, admission *Admission, resolve *ops.ResolveInput) *Refusal {
	if admission.Reader == nil {
		return refuse(ReasonInvalidResolve, "the live allocations could not be read")
	}
	allocations, err := LiveAllocations(ctx, admission.Reader, admission.Device)
	if err != nil {
		return refuse(ReasonInvalidResolve, "the live allocations could not be read")
	}
	switch {
	case len(allocations) > 1:
		return refuse(ReasonInvalidResolve, "%d live allocations name the Device; end all but one first", len(allocations))
	case len(allocations) == 0:
		if resolve.Holder != ops.HolderNone && resolve.Holder != ops.HolderRetired {
			return refuse(ReasonInvalidResolve, "no live allocation names the Device, so the holder is None or Retired")
		}
	default:
		allocation := allocations[0]
		want := ops.HolderAllocation
		if allocation.Status.Phase == "Releasing" {
			want = ops.HolderRelease
		}
		if resolve.Holder != want || resolve.AllocationRef == nil || resolve.AllocationRef.Name != allocation.Name {
			return refuse(ReasonInvalidResolve, "allocation %s names the Device, so the holder is %s with that allocation", allocation.Name, want)
		}
	}
	return nil
}

// applyRecovery applies a confirmed recovery. It re-checks against the
// custody read now, because custody may have changed since admission.
func applyRecovery(ctx context.Context, apply *ApplyContext) (*ops.DeviceCustodySpec, *Refusal) {
	recovery := apply.Operation.(*ops.DeviceRecovery)
	custody := apply.Custody
	if refusal := checkRecovery(ctx, recovery, custody, apply.Registry, &Admission{Operation: recovery, Custody: custody, Device: apply.Device, Registry: apply.Registry, Reader: apply.Reader, Now: apply.Now}); refusal != nil {
		return nil, refusal
	}
	spec := custody.Spec
	// The recovery is applied while it is the active operation, at its fence.
	reference := ops.HeldOperationReference{Kind: "DeviceRecovery", Name: recovery.Name, Fence: custody.Spec.ActiveOperation.Fence}
	switch recovery.Spec.Decision {
	case ops.DecisionSettle:
		spec.RecoveryHold = nil
		if spec.Holder.Type == ops.HolderService {
			spec.Holder = ops.Holder{Type: ops.HolderNone}
		}
	case ops.DecisionRetry:
		hold := *spec.RecoveryHold
		hold.RetryAuthorizedBy = &reference
		hold.Retries++
		spec.RecoveryHold = &hold
	case ops.DecisionRetire:
		spec.RecoveryHold = nil
		spec.Holder = ops.Holder{Type: ops.HolderRetired}
	case ops.DecisionDisposeDrive:
		serial, refusal := disposedDrive(ctx, recovery, custody, &Admission{Operation: recovery, Custody: custody, Device: apply.Device, Registry: apply.Registry, Reader: apply.Reader, Now: apply.Now})
		if refusal != nil {
			return nil, refusal
		}
		drive := recovery.Spec.Drive
		spec.RecoveryHold = nil
		spec.Holder.DisposedDrives = append(slices.Clone(spec.Holder.DisposedDrives), ops.DisposedDrive{Name: drive.Name, SerialNumber: serial,
			Method: drive.Method, Reference: drive.Reference, Recovery: recovery.Name})
	case ops.DecisionResolve:
		resolve := recovery.Spec.Resolve
		spec.State = ops.CustodyVerified
		spec.Conflicts = nil
		spec.Fence = max(spec.Fence, apply.HighestFence)
		spec.Holder = ops.Holder{Type: resolve.Holder}
		if resolve.AllocationRef != nil {
			spec.Holder.AllocationRef = &ops.LocalReference{Name: resolve.AllocationRef.Name}
		}
		if resolve.Holder == ops.HolderRelease {
			spec.Holder.OpenGates = slices.Clone(ops.ReleaseGates)
		}
	}
	return &spec, nil
}

// DefaultRegistry registers the built-in kinds and the operations table rows
// for them.
func DefaultRegistry() (*Registry, error) {
	registry := NewRegistry()
	for _, kind := range []Kind{DeviceInstallationKind(), DeviceWipeKind(), DevicePowerOperationKind(), DeviceRecoveryKind(), DeviceCommissioningKind()} {
		if err := registry.Register(kind); err != nil {
			return nil, err
		}
	}
	for _, rule := range slices.Concat(DefaultRules(), CommissioningRules(), PowerRules()) {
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

// DefaultRules is the operations table of #174 for installation, wipe and
// recovery. PowerRules holds the power rows.
func DefaultRules() []Rule {
	return []Rule{
		{Kind: "DeviceInstallation", Creator: CreatorMetalProvider, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderAllocation}, Queue: true},
		{Kind: "DeviceWipe", Creator: CreatorReleaseController, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderRelease}, Queue: true},
		{Kind: "DeviceRecovery", Variant: string(ops.DecisionSettle), Creator: CreatorStaff, Authority: AuthorityService, Hold: HoldRequired},
		{Kind: "DeviceRecovery", Variant: string(ops.DecisionRetry), Creator: CreatorStaff, Authority: AuthorityService, Hold: HoldRequired},
		{Kind: "DeviceRecovery", Variant: string(ops.DecisionRetire), Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderService, ops.HolderRelease}, Hold: HoldRequired},
		{Kind: "DeviceRecovery", Variant: string(ops.DecisionResolve), Creator: CreatorStaff, Authority: AuthorityService, Custody: ops.CustodyUnverified, Hold: HoldIgnored},
		// #183: DisposeDrive settles a wipe held for a drive it could not
		// clean, only while the server is in Release.
		{Kind: "DeviceRecovery", Variant: string(ops.DecisionDisposeDrive), Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderRelease}, Hold: HoldRequired},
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
