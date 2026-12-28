package custody

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
)

// replaced is a recovery's wipe under the capacity's policy, in place of the
// one its allocation pinned, and every record admission checks it against. The
// server has a drive the host reaches and one behind a RAID controller.
type replaced struct {
	device     *inventory.Device
	allocation *metal.MachineAllocation
	capacity   *metal.MachineCapacity
	policy     *ops.CleaningPolicy
	recovery   *ops.DeviceReleaseRecovery
	// unread is a kind that cannot be read, and gone what was deleted.
	unread, gone client.Object
}

func hostRule() ops.CleaningRule {
	return ops.CleaningRule{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}
}

func behindRule() ops.CleaningRule {
	return ops.CleaningRule{Name: "nvme-behind-raid", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD, Attachment: ops.AttachmentRAIDController},
		Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}, Verify: ops.VerifySpec{Mode: ops.VerifyBMCTask}, TimePerTiB: metav1.Duration{Duration: time.Hour}}
}

func pinOf(t *testing.T, policy *ops.CleaningPolicy) ops.PinnedCleaningPolicy {
	t.Helper()
	digest, err := cleaning.Digest(policy.Spec)
	if err != nil {
		t.Fatal(err)
	}
	return ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: policy.Name, Generation: policy.Generation, Digest: digest}, Spec: policy.Spec}
}

func newReplaced(t *testing.T) *replaced {
	t.Helper()
	device := freeDevice("node7", "00000000-0000-4000-8000-0000000000a7", "EXAMPLE-SERIAL-7", "EXAMPLE-DRIVE-7")
	storage := harnessStorage(device)
	second := storage.Drives[0]
	second.ID, second.SerialNumber = "Storage/2/Drives/0", "EXAMPLE-SN-second"
	storage.Drives = append(storage.Drives, second)
	device.Status.Discovery.Inventory.Systems[0].Storage = storage
	labels := map[string]string{ops.LabelDeviceUID: string(device.UID)}
	sold := &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-old", Generation: 1}, Spec: ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{hostRule()}}}
	drives, err := cleaning.Manifest(sold.Spec, storage)
	if err != nil {
		t.Fatal(err)
	}
	storage.Drives[1].BehindRAIDController = true
	policy := &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-new", Namespace: "default", Generation: 1}, Spec: ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{hostRule(), behindRule()},
		Qualified: []ops.QualifiedModel{{Model: second.Model, Firmware: []string{second.Firmware}, Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}}}}}
	allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-a", Namespace: "default", Labels: map[string]string{metal.LabelDeviceUID: string(device.UID)}},
		Spec: metal.MachineAllocationSpec{DeviceRef: metal.AllocatedDeviceReference{Name: device.Name}, CleaningPolicy: pinOf(t, sold), Drives: drives, BootInterface: "primary"}}
	recovery := &ops.DeviceReleaseRecovery{ObjectMeta: metav1.ObjectMeta{Name: "recovery-a", Namespace: "default", Labels: labels},
		Spec: ops.DeviceReleaseRecoverySpec{OperationEnvelope: envelope(device, staffUser, service("synthetic recovery")), AllocationRef: ops.LocalReference{Name: allocation.Name}}}
	recovery.Status.Acceptance = &ops.RecoveryAcceptance{AllocationPhase: metal.AllocationReleasing, Pin: ops.RecoveryPin{CleaningPolicy: pinOf(t, policy), Drives: drives, BootInterface: "primary"}}
	return &replaced{device: device, allocation: allocation, policy: policy, recovery: recovery,
		capacity: &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity-node7", Namespace: "default"},
			Spec: metal.MachineCapacitySpec{DeviceRef: &metal.LocalReference{Name: device.Name}, CleaningPolicyRef: metal.LocalReference{Name: policy.Name}}}}
}

// check admits the wipe the recovery makes from what it accepted and from
// discovery as it is now, so only the policy can be why it is refused.
func (r *replaced) check(t *testing.T) *Refusal {
	t.Helper()
	accepted := r.recovery.Status.Acceptance
	var err error
	if accepted.InputDigest, err = SpecDigest(r.recovery.Spec); err != nil {
		t.Fatal(err)
	}
	pin := accepted.Pin
	plan, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(r.device), nil)
	if err != nil {
		t.Fatal(err)
	}
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: WipeName(r.recovery.Name, 1), Namespace: "default", Labels: r.recovery.Labels},
		Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(r.device, releaseUser, allocated(r.allocation.Name)), Step: 1, Policy: pin.CleaningPolicy.CleaningPolicyReference,
			Assurance: pin.CleaningPolicy.Spec.Assurance, Drives: plan, BootInterface: pin.BootInterface, Recovery: &ops.LocalReference{Name: r.recovery.Name}}}
	var objects []client.Object
	for _, object := range []client.Object{r.allocation, r.capacity, r.policy, r.recovery} {
		if object != r.gone {
			objects = append(objects, object)
		}
	}
	reader := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if r.unread != nil && r.unread != client.Object(r.capacity) && key.Name == r.unread.GetName() {
				return errors.New("synthetic: not readable")
			}
			return api.Get(ctx, key, object, options...)
		},
		List: func(ctx context.Context, api client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if _, capacities := list.(*metal.MachineCapacityList); capacities && r.unread == client.Object(r.capacity) {
				return errors.New("synthetic: not readable")
			}
			return api.List(ctx, list, options...)
		},
	}).Build()
	state := &ops.DeviceCustody{Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: r.allocation.Name}, Recovery: &ops.LocalReference{Name: r.recovery.Name}}}}
	return checkWipePlan(context.Background(), &Admission{Operation: wipe, Custody: state, Device: r.device, Reader: reader})
}

// TestAReplacedPolicyIsCheckedAgainAtAdmission changes one thing after the
// recovery accepted the capacity's policy in place of the pinned one. The wipe
// is then refused, or waits where a record cannot be read.
func TestAReplacedPolicyIsCheckedAgainAtAdmission(t *testing.T) {
	// changed swaps the pinned host rule, as if the recovery had accepted a
	// policy that treats the other drive differently.
	changed := func(r *replaced, change func(*ops.CleaningRule)) {
		r.allocation.Spec.CleaningPolicy.Spec.Rules = slices.Clone(r.allocation.Spec.CleaningPolicy.Spec.Rules)
		change(&r.allocation.Spec.CleaningPolicy.Spec.Rules[0])
	}
	for name, test := range map[string]struct {
		change func(*testing.T, *replaced)
		says   string
		waits  bool
	}{
		"nothing": {},
		"the pin has a rule for the drive": {change: func(_ *testing.T, r *replaced) {
			pin := &r.allocation.Spec.CleaningPolicy.Spec
			pin.Rules = append(slices.Clone(pin.Rules), behindRule())
		}, says: "for another reason"},
		"another drive's method differs": {change: func(_ *testing.T, r *replaced) {
			changed(r, func(rule *ops.CleaningRule) {
				rule.Methods = []ops.CleaningMethod{ops.MethodFormat, ops.MethodOverwrite}
			})
		}, says: "another way"},
		"another drive's check differs": {change: func(_ *testing.T, r *replaced) {
			changed(r, func(rule *ops.CleaningRule) { rule.Verify = ops.VerifySpec{Mode: ops.VerifyCanary, Samples: 64} })
		}, says: "another way"},
		"the drive moved to the host": {change: func(_ *testing.T, r *replaced) {
			cleaning.StorageOf(r.device).Drives[1].BehindRAIDController = false
		}, says: "cleans every drive"},
		"the policy was made again with other content": {change: func(_ *testing.T, r *replaced) {
			r.policy.Spec.Rules = slices.Clone(r.policy.Spec.Rules)
			r.policy.Spec.Rules[1].TimePerTiB.Duration *= 2
		}, says: "changed since"},
		"the capacity names another policy": {change: func(_ *testing.T, r *replaced) {
			r.policy.Name = "example-newer"
			r.capacity.Spec.CleaningPolicyRef.Name = r.policy.Name
		}, says: "changed since"},
		"the policy was deleted":     {change: func(_ *testing.T, r *replaced) { r.gone = r.policy }, says: "does not exist"},
		"the capacity was deleted":   {change: func(_ *testing.T, r *replaced) { r.gone = r.capacity }, says: "0 capacities"},
		"the allocation was deleted": {change: func(_ *testing.T, r *replaced) { r.gone = r.allocation }, says: "deleted since"},
		"the allocation was already deleted": {change: func(_ *testing.T, r *replaced) {
			r.gone, r.recovery.Status.Acceptance.AllocationPhase = r.allocation, ""
		}},
		"the pin itself was accepted, and the capacity has no policy": {change: func(t *testing.T, r *replaced) {
			cleaning.StorageOf(r.device).Drives[1].BehindRAIDController = false
			r.recovery.Status.Acceptance.Pin.CleaningPolicy, r.gone = r.allocation.Spec.CleaningPolicy, r.policy
		}},
		"the policy cannot be read":     {change: func(_ *testing.T, r *replaced) { r.unread = r.policy }, says: "could not be read", waits: true},
		"the capacity cannot be read":   {change: func(_ *testing.T, r *replaced) { r.unread = r.capacity }, says: "could not be read", waits: true},
		"the allocation cannot be read": {change: func(_ *testing.T, r *replaced) { r.unread = r.allocation }, says: "could not be read", waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReplaced(t)
			if test.change != nil {
				test.change(t, r)
			}
			refusal := r.check(t)
			if test.says == "" {
				if refusal != nil {
					t.Fatalf("refusal = %+v, want none", refusal)
				}
				return
			}
			if refusal == nil || refusal.Reason != ReasonRecoveryMismatch || refusal.Retry != test.waits || !strings.Contains(refusal.Message, test.says) {
				t.Fatalf("refusal = %+v, want %s that says %q, waits %v", refusal, ReasonRecoveryMismatch, test.says, test.waits)
			}
		})
	}
}
