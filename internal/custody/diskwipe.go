package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	DiskWipeDeadline     = 30 * time.Minute
	DiskWipeApprovalLife = time.Hour
	diskWipeEvidenceSize = 16 << 10
)

const (
	ReasonDiskWipeInputs           = "DiskWipeInputs"
	ReasonDiskWipeNotApproved      = "DiskWipeNotApproved"
	ReasonDiskWipeSelfApproved     = "DiskWipeSelfApproved"
	ReasonDiskWipeApprovalMismatch = "DiskWipeApprovalMismatch"
	ReasonDiskWipeApprovalExpired  = "DiskWipeApprovalExpired"
	ReasonDiskWipeApprovalUsed     = "DiskWipeApprovalUsed"
)

const (
	SnapshotWipeApproval     = "wipeApproval"
	SnapshotWipeApprover     = "wipeApprover"
	SnapshotWipeApproverUID  = "wipeApproverUID"
	SnapshotWipeApprovedAt   = "wipeApprovedAt"
	SnapshotWipeRequester    = "wipeRequester"
	SnapshotWipeRequesterUID = "wipeRequesterUID"
)

const (
	DiskWipeWindow      = "diskwipe-window"
	DiskWipeEnrollRoot  = "diskwipe-enroll-root"
	DiskWipePowerOff    = "diskwipe-power-off"
	DiskWipeArm         = "diskwipe-arm"
	DiskWipePowerOn     = "diskwipe-power-on"
	DiskWipeRestore     = "diskwipe-restore"
	DiskWipeWritten     = "diskwipe-written"
	DiskWipeFinalOff    = "diskwipe-final-off"
	DiskWipeClose       = "diskwipe-close"
	DiskWipeCloseFailed = "diskwipe-close-failed"
)

var DiskWipeSteps = []struct {
	Name     string
	Optional bool
}{{DiskWipeWindow, false}, {DiskWipeEnrollRoot, true}, {DiskWipePowerOff, true}, {DiskWipeArm, false}, {DiskWipePowerOn, false},
	{DiskWipeRestore, false}, {DiskWipeWritten, false}, {DiskWipeFinalOff, false}, {DiskWipeClose, false}}

func DeviceDiskWipeKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceDiskWipe"),
		New:     func() ops.Operation { return &ops.DeviceDiskWipe{} },
		NewList: func() client.ObjectList { return &ops.DeviceDiskWipeList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceDiskWipeList).Items)
		},
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceDiskWipe).Spec)
		},
		Naming:        GeneratedName,
		Deadline:      DiskWipeDeadline,
		BootInterface: func(ops.Operation) string { return CommissioningBootInterface },
		Check:         checkDiskWipe,
		Reasons: []Reason{
			{Name: ReasonDiskWipeInputs, RaisedBy: RaisedByBoth},
			{Name: ReasonDiskWipeNotApproved, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiskWipeSelfApproved, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiskWipeApprovalMismatch, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiskWipeApprovalExpired, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDiskWipeApprovalUsed, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDNotRecorded, RaisedBy: RaisedByCoordinator},
			{Name: ReasonSystemUUIDMismatch, RaisedBy: RaisedByCoordinator},
			{Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator},
			{Name: ReasonMediaWindowRefused, RaisedBy: RaisedByWorker},
			{Name: ReasonTargetUnsupported, RaisedBy: RaisedByWorker},
			{Name: ReasonInputsUnreadable, RaisedBy: RaisedByWorker},
		},
		SnapshotExtra:    diskWipeSnapshot,
		Evidence:         StrictEvidence(diskWipeEvidenceSize, validateDiskWipeEvidence),
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveDiskWipe),
	}
}

func DiskWipeRules() []Rule {
	return []Rule{
		{Kind: "DeviceDiskWipe", Creator: CreatorStaff, Authority: AuthorityService, Holders: []ops.HolderType{ops.HolderNone}},
	}
}

func SamePerson(a, b ops.Creator) bool {
	return strings.EqualFold(a.Username, b.Username) || (a.UID != "" && a.UID == b.UID)
}

func NewDiskWipeApproval(wipe *ops.DeviceDiskWipe, name string, approver ops.Creator) *ops.DeviceDiskWipeApproval {
	return &ops.DeviceDiskWipeApproval{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: wipe.Namespace},
		Spec: ops.DeviceDiskWipeApprovalSpec{Creator: approver, Requester: wipe.Spec.Creator, DeviceRef: wipe.Spec.DeviceRef,
			ExpectedSystemUUID: wipe.Spec.ExpectedSystemUUID, InstallTarget: wipe.Spec.InstallTarget, Disks: slices.Clone(wipe.Spec.Disks)},
	}
}

func checkDiskWipe(ctx context.Context, admission *Admission) *Refusal {
	wipe := admission.Operation.(*ops.DeviceDiskWipe)
	spec := wipe.Spec
	if err := httpsboot.WipeDisks(spec.InstallTarget, spec.Disks); err != nil {
		return refuse(ReasonDiskWipeInputs, "%v", strings.TrimPrefix(err.Error(), "httpsboot: "))
	}
	if lifecycle := inventory.LifecycleOf(admission.Device); lifecycle != inventory.DeviceActive {
		return refuse(ReasonDeviceNotActive, "the Device is %s", lifecycle)
	}
	recorded := admission.Device.Spec.Identity.SystemUUID
	switch {
	case recorded == "":
		return refuse(ReasonSystemUUIDNotRecorded, "the Device has no system UUID on record")
	case !strings.EqualFold(spec.ExpectedSystemUUID, recorded):
		return refuse(ReasonSystemUUIDMismatch, "expectedSystemUUID %s is not the recorded system UUID", spec.ExpectedSystemUUID)
	}
	if refusal := checkNoOccupant(ctx, admission); refusal != nil {
		return refusal
	}
	approval := &ops.DeviceDiskWipeApproval{}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: wipe.Namespace, Name: spec.Approval}, approval); err != nil {
		return refuse(ReasonDiskWipeNotApproved, "approval %s could not be read", spec.Approval)
	}
	approver := approval.Spec.Creator
	switch {
	case approver.Username == "":
		return refuse(ReasonDiskWipeNotApproved, "approval %s names no approver", spec.Approval)
	case SamePerson(approver, spec.Creator) || SamePerson(approver, approval.Spec.Requester):
		return refuse(ReasonDiskWipeSelfApproved, "%s requested this wipe and cannot approve it; another Fleet admin must", spec.Creator.Username)
	case approval.Spec.Requester != spec.Creator:
		return refuse(ReasonDiskWipeApprovalMismatch, "approval %s approves a wipe that %s requested", spec.Approval, approval.Spec.Requester.Username)
	case approval.Spec.DeviceRef != spec.DeviceRef || !strings.EqualFold(approval.Spec.ExpectedSystemUUID, spec.ExpectedSystemUUID):
		return refuse(ReasonDiskWipeApprovalMismatch, "approval %s approves a wipe of another server", spec.Approval)
	case approval.Spec.InstallTarget != spec.InstallTarget || !slices.Equal(approval.Spec.Disks, spec.Disks):
		return refuse(ReasonDiskWipeApprovalMismatch, "approval %s approves another install target or other disks", spec.Approval)
	case approval.CreationTimestamp.IsZero() || admission.Now.Sub(approval.CreationTimestamp.Time) > DiskWipeApprovalLife:
		return refuse(ReasonDiskWipeApprovalExpired, "approval %s is older than %s; approve the wipe again", spec.Approval, DiskWipeApprovalLife)
	}
	wipes := &ops.DeviceDiskWipeList{}
	if err := admission.Reader.List(ctx, wipes, client.InNamespace(wipe.Namespace)); err != nil {
		return refuse(ReasonDiskWipeNotApproved, "the wipes that name approval %s could not be read", spec.Approval)
	}
	for _, other := range wipes.Items {
		if other.UID != wipe.UID && other.Spec.Approval == spec.Approval && (other.Status.Admission != nil || other.Status.AdmittedAt != nil) {
			return refuse(ReasonDiskWipeApprovalUsed, "approval %s was used by wipe %s; approve this wipe again", spec.Approval, other.Name)
		}
	}
	admission.DiskWipeApproval = approval
	return nil
}

func diskWipeSnapshot(admission *Admission) map[string]string {
	extra := map[string]string{SnapshotSerialNumber: admission.Device.Spec.Identity.Serial}
	if system := discoveredSystem(admission.Device); system != nil && system.ID != "" {
		extra[SnapshotSystemID] = system.ID
	}
	wipe := admission.Operation.(*ops.DeviceDiskWipe)
	extra[SnapshotWipeRequester], extra[SnapshotWipeRequesterUID] = wipe.Spec.Creator.Username, wipe.Spec.Creator.UID
	if approval := admission.DiskWipeApproval; approval != nil {
		extra[SnapshotWipeApproval] = approval.Name
		extra[SnapshotWipeApprover], extra[SnapshotWipeApproverUID] = approval.Spec.Creator.Username, approval.Spec.Creator.UID
		extra[SnapshotWipeApprovedAt] = approval.CreationTimestamp.UTC().Format(time.RFC3339)
	}
	for key, value := range extra {
		if value == "" {
			delete(extra, key)
		}
	}
	return extra
}

func validateDiskWipeEvidence(operation ops.Operation, evidence *ops.DiskWipeEvidence) error {
	spec := operation.(*ops.DeviceDiskWipe).Spec
	switch {
	case evidence.Requester != spec.Creator:
		return errors.New("a disk wipe's evidence names its requester")
	case evidence.Approval != spec.Approval:
		return errors.New("a disk wipe's evidence names its approval")
	case evidence.Approver.Username == "" || SamePerson(evidence.Approver, evidence.Requester):
		return errors.New("a disk wipe's evidence names an approver other than its requester")
	case evidence.ApprovedAt.IsZero():
		return errors.New("a disk wipe's evidence records when it was approved")
	case len(evidence.Disks) > len(spec.Disks):
		return errors.New("a disk wipe's evidence lists more disks than the wipe names")
	}
	seen := map[string]bool{}
	for _, disk := range evidence.Disks {
		wiped := httpsboot.WipedDisk{Serial: disk.Serial, SizeBytes: disk.SizeBytes, Device: disk.Device, Found: disk.Found, Removed: disk.Removed}
		if err := wiped.Validate(); err != nil {
			return fmt.Errorf("a wiped disk: %w", err)
		}
		if seen[disk.Serial] || !slices.Contains(spec.Disks, disk.Serial) || disk.Serial == spec.InstallTarget {
			return fmt.Errorf("the evidence lists disk %s, which the wipe does not name once", disk.Serial)
		}
		seen[disk.Serial] = true
	}
	return validateDiskWipeSteps(evidence.Steps)
}

func validateDiskWipeSteps(steps []ops.StepEvidence) error {
	if len(steps) == 0 {
		return nil
	}
	next := 0
	for _, want := range DiskWipeSteps {
		name := ""
		if next < len(steps) {
			name = steps[next].Name
		}
		switch {
		case name == want.Name, want.Name == DiskWipeClose && name == DiskWipeCloseFailed:
			next++
		case !want.Optional:
			return errors.New("a disk wipe records each of its steps once, in order")
		}
	}
	if next != len(steps) {
		return errors.New("a disk wipe records each of its steps once, in order")
	}
	return nil
}

func proveDiskWipe(operation ops.Operation, evidence *ops.DiskWipeEvidence) error {
	spec := operation.(*ops.DeviceDiskWipe).Spec
	switch {
	case len(evidence.Steps) == 0:
		return errors.New("a disk wipe's success records its steps")
	case len(evidence.Disks) != len(spec.Disks):
		return errors.New("a disk wipe's success lists every disk it names")
	case evidence.StartedAt == nil || evidence.CompletedAt == nil || evidence.CompletedAt.Before(evidence.StartedAt):
		return errors.New("a disk wipe's success records when it started and completed")
	case evidence.PowerAfter != "Off":
		return errors.New("a disk wipe's success leaves the server off")
	case evidence.ApprovedAt.After(evidence.StartedAt.Time):
		return errors.New("a disk wipe's success was approved before it started")
	}
	return nil
}
