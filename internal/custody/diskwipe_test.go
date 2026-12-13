package custody

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	diskWipeKind  = "DeviceDiskWipe"
	approverUser  = "approver-example@example.com"
	wipeTarget    = "S5XXNA0R123456"
	wipeDiskA     = "S5XXNA0R999999"
	wipeDiskB     = "S5XXNA0R888888"
	wipeRequested = "clear an old mirror before the install"
)

func diskWipeSpec(device *inventory.Device, approval string) ops.DeviceDiskWipeSpec {
	return ops.DeviceDiskWipeSpec{OperationEnvelope: envelope(device, staffUser, service(wipeRequested)), Approval: approval,
		ExpectedSystemUUID: device.Spec.Identity.SystemUUID, InstallTarget: wipeTarget, Disks: []string{wipeDiskA}}
}

func approvalOf(spec ops.DeviceDiskWipeSpec, name, approver string) *ops.DeviceDiskWipeApproval {
	wipe := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}, Spec: spec}
	return NewDiskWipeApproval(wipe, name, ops.Creator{Username: approver, UID: approver + "-uid"})
}

func (e *env) diskWipe(spec ops.DeviceDiskWipeSpec) *ops.DeviceDiskWipe {
	e.t.Helper()
	operation := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: spec.DeviceRef.Name + "-diskwipe-", Namespace: "default"}, Spec: spec}
	e.create(operation)
	return operation
}

func diskWipeEvidence(spec ops.DeviceDiskWipeSpec, approver string, approvedAt, at time.Time) string {
	started, completed := metav1.NewTime(at.Add(-2*time.Minute)), metav1.NewTime(at.Add(-time.Minute))
	evidence := ops.DiskWipeEvidence{Requester: spec.Creator, Approver: ops.Creator{Username: approver, UID: approver + "-uid"}, Approval: spec.Approval,
		ApprovedAt: metav1.NewTime(approvedAt), StartedAt: &started, CompletedAt: &completed, SourceAddress: "192.0.2.40", PowerAfter: "Off"}
	for _, step := range DiskWipeSteps {
		if !step.Optional {
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: step.Name, CompletedAt: completed})
		}
	}
	for index, serial := range spec.Disks {
		evidence.Disks = append(evidence.Disks, ops.WipedDiskEvidence{Serial: serial, SizeBytes: 1 << 40, Device: fmt.Sprintf("259:%d", index),
			Found: []string{"gpt", "PMBR", "btrfs"}, Removed: []string{"btrfs", "gpt", "PMBR"}})
	}
	data, _ := json.Marshal(evidence)
	return string(data)
}

func TestDiskWipeNeedsAnotherAdminsApproval(t *testing.T) {
	e := startEnv(t)
	n := 1500
	fresh := func(e *env) *inventory.Device {
		n++
		key := fmt.Sprintf("%064x", n)
		return e.verified(fmt.Sprintf("server-wipe-%03d", n), uid(n), key)
	}

	t.Run("an approved wipe is admitted, records who approved it and ends with its evidence", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device, device.Name+"-approval")
		approval := approvalOf(spec, spec.Approval, approverUser)
		e.create(approval)
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Kind != diskWipeKind {
			t.Fatalf("custody = %+v", e.custody(device.Name).Spec)
		}
		extra := active.Snapshot.Extra
		if extra[SnapshotWipeApproval] != spec.Approval || extra[SnapshotWipeApprover] != approverUser || extra[SnapshotWipeRequester] != staffUser || extra[SnapshotWipeApprovedAt] == "" {
			t.Fatalf("snapshot = %+v", extra)
		}
		e.requirePhase(operation, ops.PhaseAdmitted, "")
		approvedAt, _ := time.Parse(time.RFC3339, extra[SnapshotWipeApprovedAt])
		if err := e.result(device.Name, ops.PhaseSucceeded, diskWipeEvidence(spec, approverUser, approvedAt, approvedAt.Add(3*time.Minute))); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseSucceeded, "")
		var evidence ops.DiskWipeEvidence
		if err := json.Unmarshal(status.Evidence.Raw, &evidence); err != nil || evidence.Approver.Username != approverUser || len(evidence.Disks) != 1 || len(evidence.Disks[0].Removed) != 3 {
			t.Fatalf("evidence = %s (%v)", status.Evidence.Raw, err)
		}

		again := e.diskWipe(spec)
		e.settle(device.Name)
		e.requirePhase(again, ops.PhaseFailed, ReasonDiskWipeApprovalUsed)
	})

	t.Run("a wipe that stopped after a disk ends Failed with that disk in its evidence", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device, device.Name+"-partial")
		spec.Disks = []string{wipeDiskA, wipeDiskB}
		e.create(approvalOf(spec, spec.Approval, approverUser))
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		approvedAt, _ := time.Parse(time.RFC3339, e.custody(device.Name).Spec.ActiveOperation.Snapshot.Extra[SnapshotWipeApprovedAt])
		if err := e.result(device.Name, ops.PhaseFailed, partialWipeEvidence(spec, approverUser, approvedAt)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, "")
		var evidence ops.DiskWipeEvidence
		if status.Evidence == nil || json.Unmarshal(status.Evidence.Raw, &evidence) != nil || len(evidence.Disks) != 1 || evidence.Disks[0].Serial != wipeDiskA {
			t.Fatalf("status = %+v", status)
		}
	})

	t.Run("the requester's own approval is refused and nothing is admitted", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		before := e.custody(device.Name).Spec
		spec := diskWipeSpec(device, device.Name+"-self")
		e.create(approvalOf(spec, spec.Approval, staffUser+".other"))
		self := approvalOf(spec, device.Name+"-own", staffUser)
		self.Spec.Creator.UID = staffUser + "-uid"
		if err := e.admin.Create(e.ctx, self); !apierrors.IsInvalid(err) {
			t.Fatalf("the API server took an approval by its requester: %v", err)
		}
		bypass := approvalOf(spec, device.Name+"-bypass", "Staff-Example@example.com")
		e.create(bypass)
		spec.Approval = bypass.Name
		operation := e.diskWipe(spec)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDiskWipeSelfApproved)
		e.requireCustodyUnchanged(device.Name, before)
	})

	t.Run("an approval by another person under the requester's UID is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device, device.Name+"-uid")
		approval := approvalOf(spec, spec.Approval, approverUser)
		approval.Spec.Creator.UID = spec.Creator.UID
		if err := e.admin.Create(e.ctx, approval); !apierrors.IsInvalid(err) {
			t.Fatalf("the API server took an approval under the requester's UID: %v", err)
		}
	})

	t.Run("the CRDs refuse the install target among the disks", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := diskWipeSpec(device, device.Name+"-target")
		spec.Disks = []string{wipeDiskA, wipeTarget}
		if err := e.admin.Create(e.ctx, approvalOf(spec, spec.Approval, approverUser)); !apierrors.IsInvalid(err) {
			t.Fatalf("approval: %v", err)
		}
		if err := e.admin.Create(e.ctx, &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: "w-", Namespace: "default"}, Spec: spec}); !apierrors.IsInvalid(err) {
			t.Fatalf("wipe: %v", err)
		}
		spec.Disks = []string{"/dev/nvme1n1"}
		if err := e.admin.Create(e.ctx, &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{GenerateName: "w-", Namespace: "default"}, Spec: spec}); !apierrors.IsInvalid(err) {
			t.Fatalf("a kernel name: %v", err)
		}
	})
}

func TestDiskWipeChecks(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-wipe-001", Namespace: "default"},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{Serial: "SERIAL-1", SystemUUID: uid(1)}}}
	base := diskWipeSpec(device, "wipe-approval")
	base.Disks = []string{wipeDiskA, wipeDiskB}
	approved := func(mutate func(*ops.DeviceDiskWipeApproval)) *ops.DeviceDiskWipeApproval {
		approval := approvalOf(base, base.Approval, approverUser)
		approval.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
		if mutate != nil {
			mutate(approval)
		}
		return approval
	}
	check := func(t *testing.T, spec ops.DeviceDiskWipeSpec, objects ...client.Object) (*Refusal, *Admission) {
		t.Helper()
		reader := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).Build()
		wipe := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-1", Namespace: "default", UID: "wipe-1"}, Spec: spec}
		admission := &Admission{Operation: wipe, Device: device, Reader: reader, Now: now}
		return checkDiskWipe(context.Background(), admission), admission
	}

	refusal, admission := check(t, base, approved(nil))
	if refusal != nil || admission.DiskWipeApproval == nil || admission.DiskWipeApproval.Spec.Creator.Username != approverUser {
		t.Fatalf("an approved wipe: %+v", refusal)
	}
	extra := diskWipeSnapshot(admission)
	if extra[SnapshotWipeApprover] != approverUser || extra[SnapshotWipeRequester] != staffUser || extra[SnapshotWipeApproval] != base.Approval || extra[SnapshotWipeApprovedAt] != now.Add(-time.Minute).Format(time.RFC3339) {
		t.Fatalf("snapshot = %v", extra)
	}

	used := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-0", Namespace: "default", UID: "wipe-0"}, Spec: base,
		Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: 2}}}
	pending := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-2", Namespace: "default", UID: "wipe-2"}, Spec: base}
	for name, test := range map[string]struct {
		spec    func(*ops.DeviceDiskWipeSpec)
		objects []client.Object
		reason  string
	}{
		"no approval":                                  {objects: nil, reason: ReasonDiskWipeNotApproved},
		"an approval of another name":                  {spec: func(s *ops.DeviceDiskWipeSpec) { s.Approval = "other" }, objects: []client.Object{approved(nil)}, reason: ReasonDiskWipeNotApproved},
		"the requester approved it":                    {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Creator = base.Creator })}, reason: ReasonDiskWipeSelfApproved},
		"the requester under another case":             {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Creator.Username = strings.ToUpper(staffUser) })}, reason: ReasonDiskWipeSelfApproved},
		"the requester's UID":                          {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Creator.UID = base.Creator.UID })}, reason: ReasonDiskWipeSelfApproved},
		"an approval naming its approver as requester": {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Requester = a.Spec.Creator })}, reason: ReasonDiskWipeSelfApproved},
		"another requester's wipe":                     {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Requester.Username = "carol@example.com" })}, reason: ReasonDiskWipeApprovalMismatch},
		"another server":                               {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.DeviceRef.Name = "server-wipe-002" })}, reason: ReasonDiskWipeApprovalMismatch},
		"another system UUID":                          {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.ExpectedSystemUUID = uid(2) })}, reason: ReasonDiskWipeApprovalMismatch},
		"another install target":                       {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.InstallTarget = "S5XXNA0R777777" })}, reason: ReasonDiskWipeApprovalMismatch},
		"fewer disks":                                  {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.Spec.Disks = []string{wipeDiskA} })}, reason: ReasonDiskWipeApprovalMismatch},
		"an approval over an hour old":                 {objects: []client.Object{approved(func(a *ops.DeviceDiskWipeApproval) { a.CreationTimestamp = metav1.NewTime(now.Add(-61 * time.Minute)) })}, reason: ReasonDiskWipeApprovalExpired},
		"an approval another wipe used":                {objects: []client.Object{approved(nil), used}, reason: ReasonDiskWipeApprovalUsed},
		"the install target among the disks":           {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = append(s.Disks, wipeTarget) }, objects: []client.Object{approved(nil)}, reason: ReasonDiskWipeInputs},
		"a kernel name":                                {spec: func(s *ops.DeviceDiskWipeSpec) { s.Disks = []string{"nvme1n1p2 "} }, objects: []client.Object{approved(nil)}, reason: ReasonDiskWipeInputs},
		"another expected system UUID":                 {spec: func(s *ops.DeviceDiskWipeSpec) { s.ExpectedSystemUUID = uid(3) }, objects: []client.Object{approved(nil)}, reason: ReasonSystemUUIDMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			spec := base
			spec.Disks = append([]string(nil), base.Disks...)
			if test.spec != nil {
				test.spec(&spec)
			}
			refusal, admission := check(t, spec, test.objects...)
			if refusal == nil || refusal.Reason != test.reason || admission.DiskWipeApproval != nil {
				t.Fatalf("refusal = %+v, want %s", refusal, test.reason)
			}
		})
	}
	if refusal, _ := check(t, base, approved(nil), pending); refusal != nil {
		t.Fatalf("a wipe that was never admitted used the approval: %+v", refusal)
	}
}

func TestDiskWipeEvidence(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-wipe-001"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(1)}}}
	spec := diskWipeSpec(device, "wipe-approval")
	operation := &ops.DeviceDiskWipe{Spec: spec}
	kind := DeviceDiskWipeKind()
	now := time.Now().UTC().Truncate(time.Second)
	good := diskWipeEvidence(spec, approverUser, now.Add(-time.Hour), now)
	canonical, err := kind.Evidence(operation, []byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if err := kind.ProvesSuccess(operation, canonical); err != nil {
		t.Fatal(err)
	}
	two := spec
	two.Disks = []string{wipeDiskA, wipeDiskB}
	partial := partialWipeEvidence(two, approverUser, now.Add(-time.Hour))
	canonical, err = kind.Evidence(&ops.DeviceDiskWipe{Spec: two}, []byte(partial))
	if err != nil {
		t.Fatalf("custody refuses a stopped wipe's evidence: %v", err)
	}
	if kind.ProvesSuccess(&ops.DeviceDiskWipe{Spec: two}, canonical) == nil {
		t.Fatal("a stopped wipe's evidence proves a success")
	}
	for name, mutate := range map[string]func(*ops.DiskWipeEvidence){
		"the requester as approver": func(e *ops.DiskWipeEvidence) { e.Approver = e.Requester },
		"another requester":         func(e *ops.DiskWipeEvidence) { e.Requester.Username = "carol@example.com" },
		"another approval":          func(e *ops.DiskWipeEvidence) { e.Approval = "other" },
		"no approval time":          func(e *ops.DiskWipeEvidence) { e.ApprovedAt = metav1.Time{} },
		"a disk the wipe names not": func(e *ops.DiskWipeEvidence) { e.Disks[0].Serial = wipeDiskB },
		"the install target":        func(e *ops.DiskWipeEvidence) { e.Disks[0].Serial = wipeTarget },
		"a kernel name as device":   func(e *ops.DiskWipeEvidence) { e.Disks[0].Device = "nvme1n1" },
		"steps out of order":        func(e *ops.DiskWipeEvidence) { e.Steps[0], e.Steps[1] = e.Steps[1], e.Steps[0] },
	} {
		t.Run(name, func(t *testing.T) {
			var evidence ops.DiskWipeEvidence
			_ = json.Unmarshal([]byte(good), &evidence)
			mutate(&evidence)
			data, _ := json.Marshal(evidence)
			if _, err := kind.Evidence(operation, data); err == nil {
				t.Fatal("custody took the evidence")
			}
		})
	}
	for name, mutate := range map[string]func(*ops.DiskWipeEvidence){
		"no disks":                    func(e *ops.DiskWipeEvidence) { e.Disks = nil },
		"the server left on":          func(e *ops.DiskWipeEvidence) { e.PowerAfter = "On" },
		"no steps":                    func(e *ops.DiskWipeEvidence) { e.Steps = nil },
		"approved after it started":   func(e *ops.DiskWipeEvidence) { e.ApprovedAt = metav1.NewTime(now) },
		"completed before it started": func(e *ops.DiskWipeEvidence) { e.CompletedAt = &metav1.Time{Time: e.StartedAt.Add(-time.Second)} },
	} {
		t.Run(name, func(t *testing.T) {
			var evidence ops.DiskWipeEvidence
			_ = json.Unmarshal([]byte(good), &evidence)
			mutate(&evidence)
			data, _ := json.Marshal(evidence)
			canonical, err := kind.Evidence(operation, data)
			if err == nil {
				err = kind.ProvesSuccess(operation, canonical)
			}
			if err == nil {
				t.Fatal("the evidence proves the wipe")
			}
		})
	}
}

func partialWipeEvidence(spec ops.DeviceDiskWipeSpec, approver string, approvedAt time.Time) string {
	started := metav1.NewTime(approvedAt.Add(time.Minute))
	evidence := ops.DiskWipeEvidence{Requester: spec.Creator, Approver: ops.Creator{Username: approver, UID: approver + "-uid"}, Approval: spec.Approval,
		ApprovedAt: metav1.NewTime(approvedAt), StartedAt: &started, SourceAddress: "192.0.2.40",
		Disks: []ops.WipedDiskEvidence{{Serial: spec.Disks[0], SizeBytes: 1 << 40, Device: "259:4", Found: []string{"gpt"}, Removed: []string{"gpt"}}}}
	data, _ := json.Marshal(evidence)
	return string(data)
}
