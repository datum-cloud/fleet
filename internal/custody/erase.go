package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

// WipeCapability is what a site's release wipe erases: the drive protocols,
// the cleaning methods it runs with a full read-back, the methods it runs
// with a Canary check, the most drives one wipe takes, and whether it hands
// the drives to the HTTPS installer. The zero value erases nothing.
type WipeCapability struct {
	Protocols []ops.DriveProtocol  `json:"protocols,omitempty"`
	Methods   []ops.CleaningMethod `json:"methods,omitempty"`
	// CanaryMethods are the methods the site runs with a Canary check. A
	// site from before Canary checks reports none, so a drive whose plan
	// is checked by Canary verification is not erasable there.
	CanaryMethods []ops.CleaningMethod `json:"canaryMethods,omitempty"`
	MaxDrives     int                  `json:"maxDrives,omitempty"`
	// BMCMethods are the methods the site runs through the BMC for a drive
	// behind a RAID controller, which the host cannot address. A site from
	// before them reports none, so such a drive is not erasable there.
	BMCMethods []ops.CleaningMethod `json:"bmcMethods,omitempty"`
	// Installer means the wipe names each drive to the HTTPS installer by
	// its serial number and size, so the installer's own limits on those
	// and on its methods apply as well.
	Installer bool `json:"installer,omitempty"`
}

// Wipes reports whether the capability erases any drive at all.
func (c WipeCapability) Wipes() bool {
	return len(c.Protocols) > 0 && (len(c.Methods) > 0 || len(c.CanaryMethods) > 0) && c.MaxDrives > 0
}

// Clone returns a copy that shares no slice with c.
func (c WipeCapability) Clone() WipeCapability {
	return WipeCapability{Protocols: slices.Clone(c.Protocols), Methods: slices.Clone(c.Methods), CanaryMethods: slices.Clone(c.CanaryMethods),
		MaxDrives: c.MaxDrives, BMCMethods: slices.Clone(c.BMCMethods), Installer: c.Installer}
}

// Accepting keeps only the capability's methods, with either check, whose
// evidence the manager takes: a drive erased another way would not prove
// the wipe.
func (c WipeCapability) Accepting(accepted ...ops.CleaningMethod) WipeCapability {
	out := c.Clone()
	out.Methods = slices.DeleteFunc(out.Methods, func(m ops.CleaningMethod) bool { return !slices.Contains(accepted, m) })
	out.CanaryMethods = slices.DeleteFunc(out.CanaryMethods, func(m ops.CleaningMethod) bool { return !slices.Contains(accepted, m) })
	out.BMCMethods = slices.DeleteFunc(out.BMCMethods, func(m ops.CleaningMethod) bool { return !slices.Contains(accepted, m) })
	return out
}

// AcceptingCanary keeps only the capability's Canary methods whose Canary
// evidence the manager takes. Its Full methods are kept as they are.
func (c WipeCapability) AcceptingCanary(accepted ...ops.CleaningMethod) WipeCapability {
	out := c.Clone()
	out.CanaryMethods = slices.DeleteFunc(out.CanaryMethods, func(m ops.CleaningMethod) bool { return !slices.Contains(accepted, m) })
	return out
}

// ProvenMethods are the methods this manager takes a drive's wipe evidence
// for: WipeProvesDrives counts no other, and admission marks a wipe's
// snapshot as accepting block erase and BMC erase evidence.
var ProvenMethods = []ops.CleaningMethod{ops.MethodOverwrite, ops.MethodBlockErase, ops.MethodBMCSecureErase}

// ProvenCanaryMethods are the methods this manager takes Canary evidence
// for. A Canary check proves only an erase the drive applies to all of its
// blocks at once, so that sampled ranges stand for the rest: a block erase.
// An overwrite is always read back in full.
var ProvenCanaryMethods = []ops.CleaningMethod{ops.MethodBlockErase}

// installerMethods is the HTTPS installer's name for each method it runs.
var installerMethods = map[ops.CleaningMethod]string{ops.MethodOverwrite: httpsboot.EraseOverwrite, ops.MethodBlockErase: httpsboot.EraseBlockErase}

// PlanErase is the one check the bind and every site's release wipe make: it
// returns the disks a wipe with the capability erases for the planned drives,
// each with the first method of its plan the capability runs, by the
// installer's name for it when the capability hands drives to the installer,
// and with the check the drive's plan names, or an error that names the
// first drive it cannot erase and why. It refuses a plan with no drive or
// more than the capability takes, a drive whose protocol it does not erase,
// a drive with no planned method it runs with the plan's check (Full or
// Canary), a Canary check of any method but BlockErase or of a drive too
// small to sample, a drive with no serial number or no size, and two drives
// that share a serial number. For a capability that hands the drives to the installer, it
// also refuses a drive the installer could not name or erase.
//
// A drive planned behind a RAID controller is never named to the installer:
// it must have a planned method the capability runs through the BMC, checked
// by the BMC's task, and it adds no disk to the result. Its protocol is not
// checked, since the BMC, not the host, erases it. A capability that hands
// drives to the installer refuses a plan of such drives only, because its
// wipe boots the installer and the installer must erase at least one drive.
//
// It reads no boot MAC or system UUID: discovery gives those to the
// admission snapshot only when the wipe is admitted, after the bind.
func PlanErase(capability WipeCapability, drives []ops.PlannedDrive) ([]httpsboot.EraseDisk, error) {
	if !capability.Wipes() {
		return nil, errors.New("the site erases no drives")
	}
	switch {
	case len(drives) == 0:
		return nil, errors.New("the plan holds no drive to erase")
	case len(drives) > capability.MaxDrives:
		return nil, fmt.Errorf("the plan holds %d drives, and the site erases at most %d in one wipe", len(drives), capability.MaxDrives)
	}
	seen := map[string]string{}
	disks := make([]httpsboot.EraseDisk, 0, len(drives))
	for _, drive := range drives {
		named := "drive " + drive.Name
		if drive.SerialNumber != "" {
			named += " (serial " + drive.SerialNumber + ")"
		}
		if drive.Attachment == ops.AttachmentRAIDController || drive.Verify != nil && drive.Verify.Mode == ops.VerifyBMCTask {
			if _, ok := drive.BMCMethod(capability.BMCMethods...); !ok {
				return nil, fmt.Errorf("%s sits behind a RAID controller, hidden from the host, and has no method in its cleaning plan that the site runs through the BMC (%s)", named, orNone(joinMethods(capability.BMCMethods)))
			}
			if err := identified(named, drive, seen); err != nil {
				return nil, err
			}
			continue
		}
		if !slices.Contains(capability.Protocols, drive.Protocol) {
			return nil, fmt.Errorf("%s is %s, and the site erases only %s drives", named, protocolOf(drive.Protocol), joinProtocols(capability.Protocols))
		}
		var method ops.CleaningMethod
		var samples int32
		canary := drive.Verify != nil && drive.Verify.Mode == ops.VerifyCanary
		if canary {
			found, ok := drive.CanaryMethod(capability.CanaryMethods...)
			switch {
			case !ok:
				return nil, fmt.Errorf("%s has no method in its cleaning plan that the site runs with a Canary check (%s)", named, joinMethods(capability.CanaryMethods))
			case found != ops.MethodBlockErase:
				return nil, fmt.Errorf("%s would be checked by Canary verification after %s, and only a block erase is", named, found)
			case drive.Verify.Samples < httpsboot.MinCanarySamples || drive.Verify.Samples > httpsboot.MaxCanarySamples:
				return nil, fmt.Errorf("%s plans %d Canary samples, not %d to %d", named, drive.Verify.Samples, httpsboot.MinCanarySamples, httpsboot.MaxCanarySamples)
			}
			method, samples = found, drive.Verify.Samples
		} else {
			found, ok := drive.FullMethod(capability.Methods...)
			if !ok {
				return nil, fmt.Errorf("%s has no method in its cleaning plan that the site runs with a full read-back (%s)", named, joinMethods(capability.Methods))
			}
			method = found
		}
		if err := identified(named, drive, seen); err != nil {
			return nil, err
		}
		disk := httpsboot.EraseDisk{Serial: drive.SerialNumber, SizeBytes: drive.CapacityBytes, Method: string(method)}
		if canary {
			if httpsboot.CanarySampleBytes(drive.CapacityBytes, samples) == 0 {
				return nil, fmt.Errorf("%s holds fewer than %d ranges of %d bytes for its Canary check", named, samples, httpsboot.CanaryRangeBytes)
			}
			disk.Verify, disk.Samples = httpsboot.EraseVerifyCanary, samples
		}
		if capability.Installer {
			name, ok := installerMethods[method]
			if !ok {
				return nil, fmt.Errorf("%s would be erased by %s, which the site's installer does not run", named, method)
			}
			disk.Method = name
			if err := httpsboot.ValidateEraseDisks([]httpsboot.EraseDisk{disk}); err != nil {
				return nil, fmt.Errorf("%s: %s", named, strings.TrimPrefix(err.Error(), "httpsboot: "))
			}
		}
		disks = append(disks, disk)
	}
	if capability.Installer && len(disks) == 0 {
		return nil, errors.New("every planned drive sits behind a RAID controller, and the site erases those only in a wipe that also boots the installer for a drive the host addresses")
	}
	if capability.Installer {
		if err := httpsboot.ValidateEraseDisks(disks); err != nil {
			return nil, errors.New(strings.TrimPrefix(err.Error(), "httpsboot: "))
		}
	}
	return disks, nil
}

// identified refuses a drive with no serial number or size, or one that
// shares its serial number with a drive seen before it, and records it.
func identified(named string, drive ops.PlannedDrive, seen map[string]string) error {
	switch {
	case drive.SerialNumber == "":
		return fmt.Errorf("%s has no serial number", named)
	case drive.CapacityBytes <= 0:
		return fmt.Errorf("%s has no size", named)
	}
	if other, twice := seen[drive.SerialNumber]; twice {
		return fmt.Errorf("%s shares its serial number with drive %s", named, other)
	}
	seen[drive.SerialNumber] = drive.Name
	return nil
}

// BMCDrives returns the planned drives a site erases through the BMC: those
// planned behind a RAID controller. PlanErase names every other drive to the
// installer, in the plan's order.
func BMCDrives(drives []ops.PlannedDrive) (bmc, host []ops.PlannedDrive) {
	for _, drive := range drives {
		if drive.Attachment == ops.AttachmentRAIDController || drive.Verify != nil && drive.Verify.Mode == ops.VerifyBMCTask {
			bmc = append(bmc, drive)
		} else {
			host = append(host, drive)
		}
	}
	return bmc, host
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func protocolOf(p ops.DriveProtocol) string {
	if p == "" {
		return "of no known protocol"
	}
	return string(p)
}

func joinProtocols(protocols []ops.DriveProtocol) string {
	out := make([]string, len(protocols))
	for i, p := range protocols {
		out[i] = string(p)
	}
	return strings.Join(out, " or ")
}

func joinMethods(methods []ops.CleaningMethod) string {
	out := make([]string, len(methods))
	for i, m := range methods {
		out[i] = string(m)
	}
	return strings.Join(out, " or ")
}

var (
	// ErrNoReleaseWipe means a site serving the server does not report that
	// it erases any drive, or no site serves it, so its release could never
	// free it.
	ErrNoReleaseWipe = errors.New("the site serving the server does not report that it wipes released servers")
	// ErrReleaseWipeNotReported means a site serving the server has not
	// reported on it yet, such as right after the Device moved to its cell.
	// It wraps ErrNoReleaseWipe, because a server is not bound or offered
	// until its site says that it wipes. A decision that is made only once
	// tells the two apart, and waits.
	ErrReleaseWipeNotReported = fmt.Errorf("%w: it has not reported on the server yet", ErrNoReleaseWipe)
	// ErrDrivesNotErasable means a site serving the server wipes released
	// servers, but not this server's planned drives.
	ErrDrivesNotErasable = errors.New("the site serving the server cannot erase its drives")
)

// ReasonNoReleaseWipe is why a server is not bound or offered: its release
// would need a wipe that a site serving it does not report it runs.
const ReasonNoReleaseWipe = "NoReleaseWipe"

// ReasonReleaseWipeUnknown is why a server is not offered while a site
// serving it cannot be asked what its release wipe erases.
const ReasonReleaseWipeUnknown = "ReleaseWipeUnknown"

// ReasonDrivesNotErasable is why a server is not bound or offered: a site
// serving it wipes released servers but would refuse this server's drives.
const ReasonDrivesNotErasable = "DrivesNotErasable"

// DrivesNotErasablePrefix begins the Available condition's message for
// ReasonDrivesNotErasable. What the site would refuse follows it.
const DrivesNotErasablePrefix = "its release would wipe it, and a site serving it would refuse: "

// ReleaseWipeCapabilities returns what each site serving the Device reports
// its release wipe erases. It wraps ErrNoReleaseWipe when no site serves the
// Device or one reports that it erases nothing, and
// ErrReleaseWipeNotReported when one has not reported; any other error means a
// site could not be asked. No Sites at all, as in a deployment whose site runs in
// the manager's process, decides nothing and returns none.
func ReleaseWipeCapabilities(ctx context.Context, sites Sites, device *inventory.Device) ([]WipeCapability, error) {
	if sites == nil || device == nil {
		return nil, nil
	}
	serving := sites.Serving(device)
	if len(serving) == 0 {
		return nil, ErrNoReleaseWipe
	}
	capabilities := make([]WipeCapability, 0, len(serving))
	for _, site := range serving {
		capability, err := sites.ReleaseWipe(ctx, site, device)
		if err != nil {
			return nil, err
		}
		if !capability.Wipes() {
			return nil, fmt.Errorf("site %s: %w", site, ErrNoReleaseWipe)
		}
		capabilities = append(capabilities, capability)
	}
	return capabilities, nil
}

// NotErasable is why a site would refuse a server's release wipe. It wraps
// ErrDrivesNotErasable.
type NotErasable struct {
	// Why is what PlanErase refused, naming the drive.
	Why string
}

func (e *NotErasable) Error() string { return ErrDrivesNotErasable.Error() + ": " + e.Why }
func (e *NotErasable) Unwrap() error { return ErrDrivesNotErasable }

// ErasableBy reports nil when a wipe at every capability's site, counting
// only the methods this manager proves with each check, erases the planned
// drives. Otherwise it returns a *NotErasable with what PlanErase refused. A
// site that reports no Canary methods, as one built before Canary checks
// does, cannot erase a drive whose plan is checked by Canary verification.
func ErasableBy(capabilities []WipeCapability, drives []ops.PlannedDrive) error {
	for _, capability := range capabilities {
		if _, err := PlanErase(capability.Accepting(ProvenMethods...).AcceptingCanary(ProvenCanaryMethods...), drives); err != nil {
			return &NotErasable{Why: err.Error()}
		}
	}
	return nil
}
