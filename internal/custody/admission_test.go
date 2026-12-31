package custody

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/sealed"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ipamDown answers every IPAM claim read as an outage.
type ipamDown struct{ client.Client }

func (c ipamDown) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if object.GetObjectKind().GroupVersionKind().Group == bootaddress.GVK.Group {
		return apierrors.NewServiceUnavailable("ipam is down")
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// requireUntouched fails if custody admitted anything or raised the fence.
func (e *env) requireUntouched(name string, fence int64) {
	e.t.Helper()
	custody := e.custody(name)
	if custody.Spec.ActiveOperation != nil || custody.Spec.Fence != fence {
		e.t.Fatalf("custody changed: active %+v fence %d, want fence %d", custody.Spec.ActiveOperation, custody.Spec.Fence, fence)
	}
}

func TestAdmissionPreconditions(t *testing.T) {
	e := startEnv(t)
	n := 0
	fresh := func() *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	}

	t.Run("admission raises the fence, sets the deadline and retains inputs and snapshot", func(t *testing.T) {
		observed := e.clock.Now()
		e := e.sub(t)
		device := fresh()
		before := e.custody(device.Name).Spec.Fence
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		custody := e.custody(device.Name)
		active := custody.Spec.ActiveOperation
		if active == nil || active.Name != operation.Name || active.Fence != before+1 || custody.Spec.Fence != before+1 || custody.Spec.Holder.Type != ops.HolderService {
			t.Fatalf("custody after admission = %+v", custody.Spec)
		}
		digest, _ := SpecDigest(operation.Spec)
		if active.InputDigest != digest || !active.Deadline.Time.Equal(e.clock.Now().Add(testDeadline)) || active.Creator.Username != staffUser {
			t.Fatalf("active = %+v", active)
		}
		want := ops.DeviceSnapshot{BMCEndpoint: device.Spec.BMC.Endpoint, SystemUUID: device.Spec.Identity.SystemUUID, BMCPublicKeySHA256: fmt.Sprintf("%064x", n), DeviceGeneration: device.Generation, DiscoveryObservedAt: observed.Format(time.RFC3339)}
		if !reflect.DeepEqual(active.Snapshot, want) {
			t.Fatalf("snapshot = %+v, want %+v", active.Snapshot, want)
		}
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		if status.Fence != active.Fence || status.InputDigest != digest || status.Snapshot == nil || !reflect.DeepEqual(*status.Snapshot, want) {
			t.Fatalf("status copy = %+v", status)
		}
	})

	t.Run("2: a creator and authority pair outside the table is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		// Staff cannot create a provider kind.
		spoof := &DeviceTestProviderOperation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-x-test-a", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, staffUser, allocated("alloc-x")), Input: "a"}}
		e.create(spoof)
		// A service principal cannot create a staff kind.
		service := &DeviceTestStaffOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: "svc-", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, providerUser, service("not staff")), Input: "a"}}
		e.create(service)
		// A staff kind that names an allocationRef.
		named := &DeviceTestStaffOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: "named-", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, staffUser, allocated("alloc-x")), Input: "a"}}
		e.create(named)
		// Staff cannot create the release kind either.
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: WipeName("alloc-x", 1), Namespace: "default"}, Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(device, staffUser, allocated("alloc-x")), Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: policyDigest}, BootInterface: "primary", Assurance: ops.AssuranceClear, Drives: e.wipePlan(device, "alloc-x")}}
		e.create(wipe)
		e.settle(device.Name)
		for _, operation := range []ops.Operation{spoof, service, named, wipe} {
			e.requirePhase(operation, ops.PhaseFailed, ReasonCreatorNotPermitted)
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("2: a staff operation on an allocated or releasing server is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-held"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		allocatedOp := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(allocatedOp, ops.PhaseFailed, ReasonHolderMismatch)
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-held"); err != nil {
			t.Fatal(err)
		}
		releasingOp := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(releasingOp, ops.PhaseFailed, ReasonHolderMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("3: an allocationRef must name the holder's allocation", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-mine"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		other := e.providerOp(device, "alloc-other", "a")
		e.settle(device.Name)
		e.requirePhase(other, ops.PhaseFailed, ReasonHolderMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("4: one active operation; provider operations wait in order", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		first := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(first, ops.PhaseAdmitted, "")
		// The first staff operation took the holder to Service.
		second := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(second, ops.PhaseFailed, ReasonHolderMismatch)

		queued := fresh()
		if err := e.coord.Claim(e.ctx, queued.Name, queued.UID, "alloc-queue"); err != nil {
			t.Fatal(err)
		}
		running := e.providerOp(queued, "alloc-queue", "a")
		e.settle(queued.Name)
		e.requirePhase(running, ops.PhaseAdmitted, "")
		waiting := e.providerOp(queued, "alloc-queue", "b")
		e.settle(queued.Name)
		e.requirePhase(waiting, ops.PhasePending, ReasonOperationInProgress)
		if err := e.result(queued.Name, ops.PhaseSucceeded, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(queued.Name)
		e.requirePhase(running, ops.PhaseSucceeded, "")
		e.requirePhase(waiting, ops.PhaseAdmitted, "")
	})

	t.Run("5: the Device UID must match the operation's device-uid label", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := &DeviceTestStaffOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: "stale-", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, staffUser, service("old record")), Input: "a"}}
		labelDevice(operation, "00000000-0000-4000-8000-ffffffffffff")
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceIdentityMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("5: identity must match current discovery", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		// Discovery older than the maximum age.
		e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		old := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(old, ops.PhasePending, ReasonDiscoveryNotCurrent)
		// Discovery that did not match identity.
		e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now())
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		device.Status.Conditions[0].Status = metav1.ConditionFalse
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		mismatched := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(mismatched, ops.PhaseFailed, ReasonDeviceIdentityMismatch)
		e.requirePhase(old, ops.PhaseFailed, ReasonDeviceIdentityMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("5: an edit to the addresses alone keeps discovery current", func(t *testing.T) {
		addresses := []inventory.DeviceAddress{{Address: "203.0.113.10/24", Family: inventory.AddressFamilyIPv4, Primary: true}}
		// edited discovers a fresh Device, records the spec discovery read
		// as discovery does, and then edits the spec with no BMC read.
		edited := func(t *testing.T, e *env, edit func(*inventory.Device)) *inventory.Device {
			t.Helper()
			device := fresh()
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
				t.Fatal(err)
			}
			device.Status.ObservedSpec = &inventory.ObservedSpec{Generation: device.Generation, SHA256: inventory.EvidenceSpecSHA256(&device.Spec)}
			if err := e.admin.Status().Update(e.ctx, device); err != nil {
				t.Fatal(err)
			}
			before := device.Generation
			edit(device)
			if err := e.admin.Update(e.ctx, device); err != nil {
				t.Fatal(err)
			}
			if device.Generation == before {
				t.Fatalf("the edit left generation %d", before)
			}
			return device
		}
		for name, edit := range map[string]func(*inventory.Device){
			"first addresses": func(d *inventory.Device) { d.Spec.Addresses = addresses },
		} {
			e := e.sub(t)
			device := edited(t, e, edit)
			operation := e.staffOp(device, "ok")
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseAdmitted, "")
			if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Snapshot.DeviceGeneration != device.Generation {
				t.Fatalf("%s: active = %+v", name, active)
			}
		}
		for name, edit := range map[string]func(*inventory.Device){
			"addresses and the asset tag": func(d *inventory.Device) { d.Spec.Addresses, d.Spec.AssetTag = addresses, "asset-0001" },
			"only the asset tag":          func(d *inventory.Device) { d.Spec.AssetTag = "asset-0001" },
		} {
			t.Run(name, func(t *testing.T) {
				e := e.sub(t)
				device := edited(t, e, edit)
				fence := e.custody(device.Name).Spec.Fence
				operation := e.staffOp(device, "ok")
				e.settle(device.Name)
				e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
				e.requireUntouched(device.Name, fence)
			})
		}
	})

	t.Run("6: an installation of a Device that shares its BMC key is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		e.device(fmt.Sprintf("server-install-twin-%03d", n), uid(950+n), fmt.Sprintf("%064x", n))
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-shared-key"); err != nil {
			t.Fatal(err)
		}
		before := e.custody(device.Name).Spec
		shared := e.installation(device, "alloc-shared-key", "request-shared-key")
		e.settle(device.Name)
		e.requirePhase(shared, ops.PhaseFailed, ReasonSharedPublicKey)
		if after := e.custody(device.Name).Spec; after.ActiveOperation != nil || after.Fence != before.Fence {
			t.Fatalf("a refused installation changed custody: %+v", after)
		}
	})

	t.Run("6: no other live Device may record the same BMC key", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		key := fmt.Sprintf("%064x", n)
		fence := e.custody(device.Name).Spec.Fence
		twin := e.device(fmt.Sprintf("server-twin-%03d", n), uid(900+n), key)
		shared := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(shared, ops.PhaseFailed, ReasonSharedPublicKey)
		e.requireUntouched(device.Name, fence)
		// A retired Device no longer counts.
		for _, lifecycle := range []inventory.DeviceLifecycle{inventory.DeviceDecommissioning, inventory.DeviceRetired} {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(twin), twin); err != nil {
				t.Fatal(err)
			}
			twin.Spec.Lifecycle = lifecycle
			if err := e.admin.Update(e.ctx, twin); err != nil {
				t.Fatal(err)
			}
		}
		e.discover(device, key, e.clock.Now())
		admitted := e.staffOp(device, "ok")
		e.settle(device.Name)
		e.requirePhase(admitted, ops.PhaseAdmitted, "")
	})

	t.Run("names: deterministic kinds must use their rule, staff kinds a generated name", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-name"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		wrong := &DeviceTestProviderOperation{ObjectMeta: metav1.ObjectMeta{Name: "authored-name", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(device, providerUser, allocated("alloc-name")), Input: "a"}}
		e.create(wrong)
		e.settle(device.Name)
		e.requirePhase(wrong, ops.PhaseFailed, ReasonNameMismatch)
		e.requireUntouched(device.Name, fence)

		free := fresh()
		authored := &DeviceTestStaffOperation{ObjectMeta: metav1.ObjectMeta{Name: "authored-staff", Namespace: "default"}, Spec: testSpec{OperationEnvelope: envelope(free, staffUser, service("authored")), Input: "a"}}
		e.create(authored)
		e.settle(free.Name)
		e.requirePhase(authored, ops.PhaseFailed, ReasonNameMismatch)
	})

	t.Run("kind-specific checks refuse with their own reason", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := e.staffOp(device, "refuse")
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, reasonTestRefuse)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a refusal longer than the status limit still ends Failed", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := e.staffOp(device, "long")
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, reasonTestRefuse)
		if got := utf8.RuneCountInString(status.Message); got != MaxMessageRunes || !strings.Contains(status.Message, truncatedMarker) || !strings.HasPrefix(status.Message, "éé") {
			t.Fatalf("message is %d runes: %q", got, status.Message)
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a site result longer than the status limit still ends Failed", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.staffOp(device, "ok")
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: ops.PhaseFailed, Message: strings.Repeat("é", 5000)}); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, "")
		last := e.custody(device.Name).Spec.LastResult
		for _, message := range []string{status.Message, last.Message} {
			if got := utf8.RuneCountInString(message); got != MaxMessageRunes || !strings.Contains(message, truncatedMarker) {
				t.Fatalf("message is %d runes: %q", got, message)
			}
		}
	})

	t.Run("bootstrap needs its sealed payload", func(t *testing.T) {
		e := e.sub(t)
		installation := func(device *inventory.Device, allocation, request string, bootstrap *ops.SealedInput, bootInterface string) *ops.DeviceInstallation {
			return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(allocation, request), Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: ops.DeviceInstallationSpec{
				OperationEnvelope: envelope(device, providerUser, allocated(allocation)),
				Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, Bootstrap: bootstrap, BootInterface: bootInterface, TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
			}}
		}
		seal := func(operation, allocation string) *ops.SealedPayload {
			payload, err := sealed.Seal(sealed.Payload{SSHAuthorizedKeys: "ssh-ed25519 AAAAExampleOnly"}, operation, allocation, "default")
			if err != nil {
				t.Fatal(err)
			}
			return payload
		}
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-boot"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		// A reference to a payload that was never written.
		absent := installation(device, "alloc-boot", "request-1", &ops.SealedInput{Ref: sealed.Name(InstallationName("alloc-boot", "request-1"), imageDigest), Digest: imageDigest}, "primary")
		e.create(absent)
		// A payload whose contents changed after its digest was taken.
		tamperedName := InstallationName("alloc-boot", "request-2")
		tampered := seal(tamperedName, "alloc-boot")
		reference := &ops.SealedInput{Ref: tampered.Name, Digest: tampered.Spec.Digest}
		tampered.Spec.Data = []byte(`{"sshAuthorizedKeys":"ssh-ed25519 AAAAOther"}`)
		e.create(tampered)
		e.create(installation(device, "alloc-boot", "request-2", reference, "primary"))
		missing := installation(device, "alloc-boot", "request-3", nil, "absent")
		e.create(missing)
		e.settle(device.Name)
		e.requirePhase(absent, ops.PhaseFailed, ReasonBootstrapUnavailable)
		e.requirePhase(installation(device, "alloc-boot", "request-2", nil, ""), ops.PhaseFailed, ReasonBootstrapUnavailable)
		e.requirePhase(missing, ops.PhaseFailed, ReasonBootInterfaceUnknown)
		e.requireUntouched(device.Name, fence)

		// The payload it names, unchanged, is admitted.
		other := fresh()
		if err := e.coord.Claim(e.ctx, other.Name, other.UID, "alloc-good"); err != nil {
			t.Fatal(err)
		}
		goodName := InstallationName("alloc-good", "request-1")
		good := seal(goodName, "alloc-good")
		e.create(good)
		admitted := installation(other, "alloc-good", "request-1", &ops.SealedInput{Ref: good.Name, Digest: good.Spec.Digest}, "primary")
		e.create(admitted)
		e.settle(other.Name)
		e.requirePhase(admitted, ops.PhaseAdmitted, "")

		// A Device served by a site that cannot receive bootstrap data is
		// refused at admission, before its fence moves, even with a good
		// payload.
		federated := fresh()
		e.sites.mu.Lock()
		e.sites.noPayloads[federated.Name] = true
		e.sites.mu.Unlock()
		if err := e.coord.Claim(e.ctx, federated.Name, federated.UID, "alloc-fed"); err != nil {
			t.Fatal(err)
		}
		fedFence := e.custody(federated.Name).Spec.Fence
		fedPayload := seal(InstallationName("alloc-fed", "request-1"), "alloc-fed")
		e.create(fedPayload)
		refused := installation(federated, "alloc-fed", "request-1", &ops.SealedInput{Ref: fedPayload.Name, Digest: fedPayload.Spec.Digest}, "primary")
		e.create(refused)
		e.settle(federated.Name)
		e.requirePhase(refused, ops.PhaseFailed, ReasonBootstrapUnsupported)
		e.requireUntouched(federated.Name, fedFence)
	})

	t.Run("a bootstrap Secret is refused by name for every requester", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-secret"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		ref := &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
		provider := func(request string, bootstrap *ops.SealedInput) *ops.DeviceInstallation {
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName("alloc-secret", request), Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: ops.DeviceInstallationSpec{
				OperationEnvelope: envelope(device, providerUser, allocated("alloc-secret")),
				Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, Bootstrap: bootstrap, BootstrapSecretRef: ref, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
			}}
			e.create(operation)
			return operation
		}
		secretOnly := provider("request-1", nil)
		both := provider("request-2", &ops.SealedInput{Ref: "sealed-example", Digest: imageDigest})
		e.settle(device.Name)
		for _, test := range []struct {
			operation       *ops.DeviceInstallation
			reason, message string
		}{
			{secretOnly, ReasonBootstrapUnsupported, "only a staff installation names a bootstrap Secret"},
			{both, ReasonServiceInstallInputs, "an installation names a bootstrap Secret or a sealed payload, not both"},
		} {
			if status := e.requirePhase(test.operation, ops.PhaseFailed, test.reason); status.Message != test.message {
				t.Fatalf("%s: message = %q", test.operation.Name, status.Message)
			}
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a boot address must still be bound to its claim", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-net"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		name := func(request string) string { return InstallationName("alloc-net", request) }
		// claim creates the operation's own claim and returns the input that
		// names it.
		claim := func(request, phase, address string) *ops.BootNetworkInput {
			created := e.ipClaim(bootaddress.ClaimName(name(request)), name(request), "DeviceInstallation", phase, address)
			return &ops.BootNetworkInput{AddressClaim: bootaddress.Reference(created.GetName()), Address: address}
		}
		withAddress := func(request string, input *ops.BootNetworkInput) *ops.DeviceInstallation {
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name(request), Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: ops.DeviceInstallationSpec{
				OperationEnvelope: envelope(device, providerUser, allocated("alloc-net")),
				Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}, BootNetwork: input,
			}}
			e.create(operation)
			return operation
		}
		// A claim deleted and recreated under its name, with the same labels
		// and address, after its operation was created is not the claim the
		// operation was built from.
		recreated := claim("recreated", "Bound", "198.51.100.10")
		recreatedOperation := withAddress("recreated", recreated)
		old := &unstructured.Unstructured{}
		old.SetGroupVersionKind(bootaddress.GVK)
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: recreated.AddressClaim.Name}, old); err != nil {
			t.Fatal(err)
		}
		if err := e.admin.Delete(e.ctx, old); err != nil {
			t.Fatal(err)
		}
		// Creation times have one-second resolution.
		time.Sleep(1100 * time.Millisecond)
		claim("recreated", "Bound", "198.51.100.10")
		otherAddress := claim("other-address", "Bound", "198.51.100.11")
		otherAddress.Address = "198.51.100.99"
		good := claim("bound", "Bound", "198.51.100.13")
		refused := []*ops.DeviceInstallation{
			recreatedOperation,
			withAddress("other-address", otherAddress),
			withAddress("unbound", claim("unbound", "Pending", "198.51.100.12")),
			withAddress("missing", &ops.BootNetworkInput{AddressClaim: bootaddress.Reference(bootaddress.ClaimName(name("missing"))), Address: good.Address}),
			// Another operation's bound claim is not this operation's.
			withAddress("foreign", good),
		}
		logged := e.logs()
		e.settle(device.Name)
		for _, operation := range refused {
			input := operation.Spec.BootNetwork
			if status := e.requirePhase(operation, ops.PhaseFailed, ReasonBootAddressMismatch); strings.Contains(status.Message, input.AddressClaim.Name) || strings.Contains(status.Message, input.Address) {
				t.Errorf("the customer reads the claim in %q", status.Message)
			}
			if !strings.Contains(logged.String(), input.AddressClaim.Name) {
				t.Errorf("the log does not name claim %s: %s", input.AddressClaim.Name, logged)
			}
		}
		e.requireUntouched(device.Name, fence)
		// No customer reads a wipe or a staff installation, so theirs keep it.
		for _, operation := range []ops.Operation{&ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "alloc-net-wipe-1", Namespace: "default"}, Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(device, releaseUser, allocated("alloc-net"))}},
			&ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: "staff-install", Namespace: "default"}}} {
			refusal := checkAddressClaim(e.ctx, &Admission{Device: device, Reader: e.admin, Registry: e.coord.Registry, Operation: operation}, "DeviceWipe", *good)
			if refusal == nil || refusal.Reason != ReasonBootAddressMismatch || refusal.Detail != "" || !strings.Contains(refusal.Message, good.AddressClaim.Name) || !strings.Contains(refusal.Message, good.Address) || !strings.Contains(refusal.Message, "not the operation's own") {
				t.Errorf("%T: refusal = %+v, want the claim, its address and the cause", operation, refusal)
			}
		}
		admitted := withAddress("bound", good)
		// While IPAM cannot be read, the claim's state is unknown: the
		// operation waits, admitted no further, and is checked again.
		outage := e.coordinator(ipamDown{e.admin})
		if outcome := settleWith(t, e.ctx, outage, device.Name); outcome.RequeueAfter == 0 {
			t.Fatalf("an undecided check did not ask to run again: %+v", outcome)
		}
		e.requirePhase(admitted, ops.PhasePending, ReasonBootAddress)
		e.requireUntouched(device.Name, fence)
		e.settle(device.Name)
		if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Name != admitted.Name || active.Snapshot.BootMACAddress == "" {
			t.Fatalf("active = %+v, want the bound installation with the boot MAC from inventory", active)
		}
		// A wipe network-boots too, so its boot interface must have a MAC.
		releasing := fresh()
		if err := e.coord.Claim(e.ctx, releasing.Name, releasing.UID, "alloc-net-wipe"); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, releasing.Name, "alloc-net-wipe"); err != nil {
			t.Fatal(err)
		}
		wipeFence := e.custody(releasing.Name).Spec.Fence
		wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: WipeName("alloc-net-wipe", 1), Namespace: "default"}, Spec: ops.DeviceWipeSpec{
			OperationEnvelope: envelope(releasing, releaseUser, allocated("alloc-net-wipe")), Step: 1, Policy: ops.CleaningPolicyReference{Name: "tenant-reuse-v1", Generation: 1, Digest: policyDigest}, Assurance: ops.AssuranceClear, Drives: e.wipePlan(releasing, "alloc-net-wipe"), BootInterface: "absent",
		}}
		e.create(wipe)
		e.settle(releasing.Name)
		e.requirePhase(wipe, ops.PhaseFailed, ReasonBootInterfaceUnknown)
		e.requireUntouched(releasing.Name, wipeFence)
	})

	t.Run("a boot address claim of a kind with no check fails for good", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-kind"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		name := InstallationName("alloc-kind", "request-1")
		// A claim of the unknown kind exists with the operation's labels and
		// address; no check can read it, so it never counts.
		e.ipClaim(bootaddress.ClaimName(name), name, "DeviceInstallation", "Bound", "198.51.100.20")
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: "request-1"}}, Spec: ops.DeviceInstallationSpec{
			OperationEnvelope: envelope(device, providerUser, allocated("alloc-kind")),
			Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
			BootNetwork: &ops.BootNetworkInput{AddressClaim: fleetv1.TypedReference{APIGroup: "networking.example.com", Kind: "AddressLease", Name: bootaddress.ClaimName(name)}, Address: "198.51.100.20"},
		}}
		e.create(operation)
		if outcome := e.settle(device.Name); outcome.RequeueAfter != 0 {
			t.Fatalf("an unsupported claim kind asked to be checked again: %+v", outcome)
		}
		status := e.requirePhase(operation, ops.PhaseFailed, ReasonBootAddressUnsupported)
		if !strings.Contains(status.Message, "networking.example.com/AddressLease") {
			t.Fatalf("message = %q, want the claim's group and kind", status.Message)
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff operation not admitted within five minutes expires", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := e.staffOp(device, "ok")
		// The coordinator was down for five minutes.
		e.clock.Advance(DefaultStaffExpiry + time.Minute)
		e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now())
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired)
		e.requireUntouched(device.Name, fence)
	})
}

func TestBoundMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want int
	}{
		"empty":            {"", 0},
		"at the limit":     {strings.Repeat("é", MaxMessageRunes), MaxMessageRunes},
		"one over":         {strings.Repeat("é", MaxMessageRunes+1), MaxMessageRunes},
		"four-byte runes":  {strings.Repeat("\U000E0001", 5000), MaxMessageRunes},
		"invalid encoding": {strings.Repeat("\xff", 5000), MaxMessageRunes},
	} {
		t.Run(name, func(t *testing.T) {
			got := BoundMessage(tc.in)
			if utf8.RuneCountInString(got) != tc.want {
				t.Fatalf("BoundMessage = %d runes, want %d", utf8.RuneCountInString(got), tc.want)
			}
			if utf8.RuneCountInString(tc.in) <= MaxMessageRunes {
				if got != tc.in {
					t.Fatal("a message within the limit changed")
				}
			} else if !utf8.ValidString(got) || !strings.Contains(got, truncatedMarker) {
				t.Fatalf("truncated message %q is not valid UTF-8 holding the marker", got)
			}
			if BoundMessage(got) != got {
				t.Fatal("truncating a truncated message changed it")
			}
		})
	}
}

func TestResultStatusBoundsTheMessage(t *testing.T) {
	status := resultStatus(ops.OperationResult{Phase: ops.PhaseFailed, Message: strings.Repeat("é", 5000)}, &ops.OperationStatus{})
	if got := utf8.RuneCountInString(status.Message); status.Phase != ops.PhaseFailed || got != MaxMessageRunes || !strings.Contains(status.Message, truncatedMarker) {
		t.Fatalf("phase %s, message is %d runes", status.Phase, got)
	}
}

func TestBoundMessageKeepsTheHeadAndTheTail(t *testing.T) {
	head, tail := "the server never fetched the loader", "; the worker enrolled the boot root before failing, and that is not undone"
	got := BoundMessage(head + strings.Repeat("é", 5000) + tail)
	if utf8.RuneCountInString(got) != MaxMessageRunes || !strings.HasPrefix(got, head) || !strings.HasSuffix(got, tail) || strings.Count(got, truncatedMarker) != 1 {
		t.Fatalf("message is %d runes: %q", utf8.RuneCountInString(got), got)
	}
}
