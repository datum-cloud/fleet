package cleaning

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	// ErrUncovered means a server has a drive the policy cannot clean, or
	// storage Fleet cannot account for. Its capacity is not offered.
	ErrUncovered = errors.New("CleaningUncovered")
	// ErrStorageUnknown means discovery has not reported the server's drives.
	ErrStorageUnknown = errors.New("the server's drives are not known")
)

var virtualMediaModels = []string{"Virtual Cdrom Device", "Virtual HDisk Device"}

// VirtualMedia reports whether drive is the BMC's virtual media device
// rather than a physical drive.
func VirtualMedia(drive inventory.ObservedDrive) bool {
	return drive.Protocol == "USB" && slices.Contains(virtualMediaModels, drive.Model)
}

// MaxDrives bounds a manifest and a plan.
const MaxDrives = 16

// AttachmentOf is how the host reaches a drive discovery reports: through a
// RAID controller only when discovery says that controller hides it from the
// host, and directly otherwise, as every drive was planned before. A drive
// that backs a volume is never planned, so its attachment decides nothing.
func AttachmentOf(d inventory.ObservedDrive) ops.DriveAttachment {
	if d.BehindRAIDController {
		return ops.AttachmentRAIDController
	}
	return ops.AttachmentHost
}

func driveOf(d inventory.ObservedDrive) Drive {
	return Drive{Protocol: ops.DriveProtocol(d.Protocol), MediaType: ops.MediaType(d.MediaType), Model: d.Model, Firmware: d.Firmware, Attachment: AttachmentOf(d)}
}

// Manifest pins a server's drives under a policy. Every drive must back no
// RAID volume, identify itself, and have a planned method; otherwise the
// server is not covered. A drive behind a RAID controller that backs no
// volume is covered only by a rule for that attachment, whose methods the BMC
// runs. Drives are named disk-0, disk-1 and so on, ordered by protocol and
// serial number.
func Manifest(spec ops.CleaningPolicySpec, storage *inventory.ObservedStorage) ([]ops.ManifestDrive, error) {
	if storage == nil {
		return nil, fmt.Errorf("%w: %w", ErrUncovered, ErrStorageUnknown)
	}
	if len(storage.Drives) == 0 {
		return nil, fmt.Errorf("%w: discovery reports no drives", ErrUncovered)
	}
	if len(storage.Drives) > MaxDrives {
		return nil, fmt.Errorf("%w: more than %d drives", ErrUncovered, MaxDrives)
	}
	drives := slices.Clone(storage.Drives)
	slices.SortFunc(drives, func(a, b inventory.ObservedDrive) int {
		return strings.Compare(a.Protocol+"\x00"+a.SerialNumber, b.Protocol+"\x00"+b.SerialNumber)
	})
	var out []ops.ManifestDrive
	seen := map[string]bool{}
	for i, d := range drives {
		switch {
		case d.InVolume:
			return nil, fmt.Errorf("%w: drive %s backs a RAID volume", ErrUncovered, d.ID)
		case d.Absent:
			return nil, fmt.Errorf("%w: drive %s is reported absent but not as an empty bay", ErrUncovered, d.ID)
		case d.SerialNumber == "" || d.CapacityBytes <= 0:
			return nil, fmt.Errorf("%w: drive %s reports no serial number or capacity", ErrUncovered, d.ID)
		case seen[d.SerialNumber]:
			return nil, fmt.Errorf("%w: two drives report serial number %s", ErrUncovered, d.SerialNumber)
		}
		seen[d.SerialNumber] = true
		rule := Match(spec, driveOf(d))
		if rule == nil || len(Methods(spec, *rule, driveOf(d))) == 0 {
			hidden := ""
			if d.BehindRAIDController {
				hidden = ", behind a RAID controller and hidden from the host"
			}
			return nil, fmt.Errorf("%w: no qualified method cleans drive %s (%s %s %s%s)", ErrUncovered, d.SerialNumber, d.Protocol, d.MediaType, d.Model, hidden)
		}
		out = append(out, ops.ManifestDrive{Name: "disk-" + strconv.Itoa(i), SerialNumber: d.SerialNumber, Model: d.Model, Firmware: d.Firmware,
			Protocol: ops.DriveProtocol(d.Protocol), MediaType: ops.MediaType(d.MediaType), CapacityBytes: d.CapacityBytes, Rule: rule.Name})
	}
	return out, nil
}

// Plan is the one shared planner. The release controller uses it to create a
// wipe, and admission uses it to check one. Every pinned drive gets a step
// unless it was disposed of and remains absent. A disposed serial reported
// again is Uncovered. Drives outside the manifest also get a step.
// Methods come from the pinned policy and the drive as
// discovery reports it now, so changed firmware must still be qualified, and
// so does the drive's attachment: a drive discovery now reports behind a RAID
// controller is planned only by a rule for that attachment, and a drive that
// backs a RAID volume is Uncovered. A
// pinned drive discovery no longer reports is Missing. A drive with no
// planned method is Uncovered, and so is every drive that shares its serial
// number with another, a pinned drive whose model, protocol, media type or
// capacity changed, a drive that reports no serial number or no capacity,
// and a drive reported absent that still reports a capacity: none of them
// can be matched to one physical drive.
func Plan(policy ops.CleaningPolicySpec, manifest []ops.ManifestDrive, storage *inventory.ObservedStorage, disposed []string) ([]ops.PlannedDrive, error) {
	if storage == nil {
		return nil, ErrStorageUnknown
	}
	current := map[string]inventory.ObservedDrive{}
	count := map[string]int{}
	for _, d := range storage.Drives {
		count[d.SerialNumber]++
		if d.SerialNumber != "" {
			current[d.SerialNumber] = d
		}
	}
	unmatchable := func(d inventory.ObservedDrive) bool {
		return d.SerialNumber == "" || count[d.SerialNumber] > 1 || d.CapacityBytes <= 0 || d.Absent
	}
	uncovered := func(p ops.PlannedDrive) ops.PlannedDrive {
		p.State, p.Methods, p.Verify, p.TimePerTiB, p.Rule, p.Attachment = ops.DriveUncovered, nil, nil, nil, "", ""
		return p
	}
	step := func(name string, d inventory.ObservedDrive) ops.PlannedDrive {
		planned := ops.PlannedDrive{ManifestDrive: ops.ManifestDrive{Name: name, SerialNumber: d.SerialNumber, Model: d.Model, Firmware: d.Firmware,
			Protocol: ops.DriveProtocol(d.Protocol), MediaType: ops.MediaType(d.MediaType), CapacityBytes: d.CapacityBytes}}
		rule := Match(policy, driveOf(d))
		var methods []ops.CleaningMethod
		if rule != nil && !d.InVolume {
			methods = Methods(policy, *rule, driveOf(d))
		}
		if len(methods) == 0 {
			planned.State = ops.DriveUncovered
			return planned
		}
		verify, bound := rule.Verify, rule.TimePerTiB
		planned.Rule, planned.Methods, planned.Verify, planned.TimePerTiB = rule.Name, methods, &verify, &bound
		if AttachmentOf(d) == ops.AttachmentRAIDController {
			planned.Attachment = ops.AttachmentRAIDController
		}
		return planned
	}
	var out []ops.PlannedDrive
	pinned := map[string]bool{}
	used := map[string]bool{}
	for _, m := range manifest {
		pinned[m.SerialNumber] = true
		used[m.Name] = true
		d, ok := current[m.SerialNumber]
		if slices.Contains(disposed, m.Name) {
			if ok {
				out = append(out, uncovered(ops.PlannedDrive{ManifestDrive: m}))
			}
			continue
		}
		switch {
		case !ok:
			out = append(out, ops.PlannedDrive{ManifestDrive: m, State: ops.DriveMissing})
		case unmatchable(d) || d.Model != m.Model || ops.DriveProtocol(d.Protocol) != m.Protocol || ops.MediaType(d.MediaType) != m.MediaType || d.CapacityBytes != m.CapacityBytes:
			out = append(out, uncovered(ops.PlannedDrive{ManifestDrive: m}))
		default:
			out = append(out, step(m.Name, d))
		}
	}
	// Every drive not planned above gets a step: a new drive, a drive with
	// no serial number, and every extra drive sharing a serial number.
	var added []inventory.ObservedDrive
	planned := map[string]bool{}
	for _, d := range storage.Drives {
		if pinned[d.SerialNumber] && !planned[d.SerialNumber] {
			planned[d.SerialNumber] = true
			continue
		}
		added = append(added, d)
	}
	slices.SortFunc(added, func(a, b inventory.ObservedDrive) int {
		return strings.Compare(a.Protocol+"\x00"+a.SerialNumber+"\x00"+a.ID, b.Protocol+"\x00"+b.SerialNumber+"\x00"+b.ID)
	})
	next := 0
	for _, d := range added {
		for used["disk-"+strconv.Itoa(next)] {
			next++
		}
		name := "disk-" + strconv.Itoa(next)
		used[name] = true
		step := step(name, d)
		if unmatchable(d) {
			step = uncovered(step)
		}
		out = append(out, step)
	}
	if len(out) > MaxDrives {
		return nil, fmt.Errorf("a plan has at most %d drives", MaxDrives)
	}
	return out, nil
}

// NoControllerMethod returns the first planned drive that is Uncovered only
// because it is behind a RAID controller, or nil: the policy has a method for
// the same drive where the host reaches it. policy and storage are what the
// plan was made from. A drive that backs a volume, changed since it was pinned,
// or cannot be told from another is Uncovered wherever it is.
func NoControllerMethod(policy ops.CleaningPolicySpec, plan []ops.PlannedDrive, storage *inventory.ObservedStorage) *ops.PlannedDrive {
	if storage == nil {
		return nil
	}
	for i, p := range plan {
		if p.State != ops.DriveUncovered || p.SerialNumber == "" {
			continue
		}
		var found []inventory.ObservedDrive
		for _, d := range storage.Drives {
			if d.SerialNumber == p.SerialNumber {
				found = append(found, d)
			}
		}
		if len(found) != 1 {
			continue
		}
		d := found[0]
		if !d.BehindRAIDController || d.InVolume || d.Absent || d.CapacityBytes <= 0 || d.CapacityBytes != p.CapacityBytes ||
			d.Model != p.Model || ops.DriveProtocol(d.Protocol) != p.Protocol || ops.MediaType(d.MediaType) != p.MediaType {
			continue
		}
		d.BehindRAIDController = false
		if rule := Match(policy, driveOf(d)); rule != nil && len(Methods(policy, *rule, driveOf(d))) != 0 {
			return &plan[i]
		}
	}
	return nil
}

// ErrNotReplaceable means a policy may not stand in for the one an allocation
// pinned.
var ErrNotReplaceable = errors.New("the policy may not replace the pinned one")

// Replaceable reports whether a staff recovery may wipe with current in place
// of the pinned policy, or why not, wrapping ErrNotReplaceable. It may only
// when at least one drive is behind a RAID controller and the pinned policy has
// no rule for it there, and every other drive gets the same methods, in the same
// order, and the same check under both. A rule whose methods are not qualified
// for the drive is still a rule. current must clean every drive, and claim no
// lower assurance. Any other error means the drives are not known.
func Replaceable(pinned, current ops.CleaningPolicySpec, manifest []ops.ManifestDrive, storage *inventory.ObservedStorage) error {
	before, err := Plan(pinned, manifest, storage, nil)
	if err != nil {
		return err
	}
	// Both plans list the same drives in the same order: only the manifest
	// and the storage decide that.
	after, err := Plan(current, manifest, storage, nil)
	if err != nil {
		return err
	}
	if !current.Assurance.Reaches(pinned.Assurance) {
		return fmt.Errorf("%w: it claims %s, below the pinned %s", ErrNotReplaceable, current.Assurance, pinned.Assurance)
	}
	missing := false
	for i, now := range after {
		was := before[i]
		if now.State != "" {
			return fmt.Errorf("%w: it cannot clean drive %s (%s) either", ErrNotReplaceable, now.Name, now.SerialNumber)
		}
		if was.State == "" {
			if !slices.Equal(was.Methods, now.Methods) || *was.Verify != *now.Verify {
				return fmt.Errorf("%w: it cleans or checks drive %s (%s) another way", ErrNotReplaceable, now.Name, now.SerialNumber)
			}
			continue
		}
		drive := Drive{Protocol: now.Protocol, MediaType: now.MediaType, Model: now.Model, Firmware: now.Firmware, Attachment: now.Attachment}
		if now.Attachment != ops.AttachmentRAIDController || Match(pinned, drive) != nil {
			return fmt.Errorf("%w: the pinned policy leaves out drive %s (%s) for another reason than having no rule for drives behind its RAID controller", ErrNotReplaceable, now.Name, now.SerialNumber)
		}
		missing = true
	}
	if !missing {
		return fmt.Errorf("%w: the pinned policy cleans every drive", ErrNotReplaceable)
	}
	return nil
}

// BindPlan is the plan a release would hold for a server bound now: its
// manifest under the policy, planned against the same drives. It returns
// Manifest's error for a server the policy does not cover.
func BindPlan(policy ops.CleaningPolicySpec, storage *inventory.ObservedStorage) ([]ops.PlannedDrive, error) {
	manifest, err := Manifest(policy, storage)
	if err != nil {
		return nil, err
	}
	return Plan(policy, manifest, storage, nil)
}

// Cleanable reports whether every planned drive can be cleaned.
func Cleanable(plan []ops.PlannedDrive) bool {
	return !slices.ContainsFunc(plan, func(d ops.PlannedDrive) bool { return d.State != "" })
}

func StorageUnread(device *inventory.Device) *metav1.Condition {
	if device == nil || StorageOf(device) != nil {
		return nil
	}
	read := meta.FindStatusCondition(device.Status.Conditions, inventory.ConditionDocumentsRead)
	if read == nil || read.Status != metav1.ConditionFalse || read.Reason != inventory.ReasonStorageUnread {
		return nil
	}
	return read
}

// StorageOf returns the drives discovery last observed for the Device's
// system: the System whose UUID is the Device's, or the only System when the
// Device records no UUID. It is nil when discovery has not reported storage.
func StorageOf(device *inventory.Device) *inventory.ObservedStorage {
	if device == nil || device.Status.Discovery == nil || device.Status.Discovery.Inventory == nil {
		return nil
	}
	systems := device.Status.Discovery.Inventory.Systems
	want := strings.ToLower(device.Spec.Identity.SystemUUID)
	var found *inventory.ObservedSystem
	for i := range systems {
		if want == "" && len(systems) == 1 || want != "" && strings.ToLower(systems[i].UUID) == want {
			if found != nil {
				return nil
			}
			found = &systems[i]
		}
	}
	if found == nil || found.Storage == nil {
		return nil
	}
	empty := func(drive inventory.ObservedDrive) bool {
		return drive.CapacityBytes == 0 && (drive.Absent || VirtualMedia(drive))
	}
	if !slices.ContainsFunc(found.Storage.Drives, empty) {
		return found.Storage
	}
	storage := *found.Storage
	storage.Drives = slices.DeleteFunc(slices.Clone(storage.Drives), empty)
	return &storage
}
