package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/sealed"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const publicCloudConfig = "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - \"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleOnly <ops@example>\"\n"

const secondSite = "site-example-b"

// customerInstall readies an allocation's HTTPS installation of the Device:
// the allocation, its clean handoff and the claim. It returns the operation
// without creating it, so a test can change its spec first.
func (e *env) customerInstall(device *inventory.Device, request string, mutate func(*ops.DeviceInstallationSpec)) *ops.DeviceInstallation {
	e.t.Helper()
	name := "alloc-" + device.Name
	spec := serviceInstallSpec(device)
	spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
	spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
	e.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
		target.CleanHandoff = e.handoffWipe(device, target, "prior-"+name, 1, nil)
		target.HTTPSInstall = spec.HTTPSInstall
		target.TargetDisks = spec.TargetDisks
	})
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, name); err != nil {
		e.t.Fatal(err)
	}
	if mutate != nil {
		mutate(&spec)
	}
	return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, request), Namespace: device.Namespace,
		Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: spec}
}

func publicData(text string) func(*ops.DeviceInstallationSpec) {
	return func(spec *ops.DeviceInstallationSpec) { spec.PublicUserData = text }
}

func inputsSize(t *testing.T, spec ops.DeviceInstallationSpec) int {
	t.Helper()
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

// padTo sets public user-data that makes the spec exactly size bytes as
// JSON, within the field's 8192 characters.
func padTo(t *testing.T, spec *ops.DeviceInstallationSpec, size int) {
	t.Helper()
	spec.PublicUserData = "a"
	// Each '<' is six bytes as JSON and each 'a' one.
	more := size - inputsSize(t, *spec) + 1
	spec.PublicUserData = strings.Repeat("<", more/6) + strings.Repeat("a", more%6)
	if got := inputsSize(t, *spec); got != size || len(spec.PublicUserData) > 8192 {
		t.Fatalf("padded to %d bytes with %d characters, want %d", got, len(spec.PublicUserData), size)
	}
}

func TestPublicUserDataAdmission(t *testing.T) {
	e := startEnv(t)
	n := 7400
	fresh := func(e *env) *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	// refused creates the installation and requires it to fail with the
	// reason and message, leaving custody unraised.
	refused := func(e *env, device *inventory.Device, operation *ops.DeviceInstallation, reason, message string) {
		e.t.Helper()
		fence := e.custody(device.Name).Spec.Fence
		e.create(operation)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseFailed, reason)
		if !strings.Contains(status.Message, message) {
			e.t.Fatalf("message %q, want %q", status.Message, message)
		}
		e.requireUntouched(device.Name, fence)
	}

	t.Run("an allocation's HTTPS installation is admitted with the text", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		e.create(operation)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		if operation.Spec.PublicUserData != publicCloudConfig {
			t.Fatalf("stored %q", operation.Spec.PublicUserData)
		}
		if digest, _ := SpecDigest(operation.Spec); status.InputDigest != digest {
			t.Fatalf("input digest %s, want %s", status.InputDigest, digest)
		}
	})

	t.Run("a staff installation is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		spec := serviceInstallSpec(device)
		spec.PublicUserData = publicCloudConfig
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-install-", Namespace: "default"}, Spec: spec}
		refused(e, device, operation, ReasonBootstrapUnsupported, "a staff installation takes no public user-data")
	})

	t.Run("without httpsInstall it is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), func(spec *ops.DeviceInstallationSpec) {
			spec.HTTPSInstall, spec.PublicUserData = nil, publicCloudConfig
		})
		refused(e, device, operation, ReasonBootstrapUnsupported, "only an HTTPS installation carries public user-data")
	})

	t.Run("beside a sealed payload it is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), func(spec *ops.DeviceInstallationSpec) {
			spec.PublicUserData = publicCloudConfig
			spec.Bootstrap = &ops.SealedInput{Ref: "payload-example", Digest: imageDigest}
		})
		refused(e, device, operation, ReasonServiceInstallInputs, "not both")
	})

	t.Run("beside a staff bootstrap Secret it is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.bootstrapCoordinator(digestKey(t))
		e.cloudInitSecret("cloud-init-beside", sealed.CloudInitSecretType, userData(cloudInitUserData))
		spec := serviceInstallSpec(device)
		spec.PublicUserData = publicCloudConfig
		named("cloud-init-beside", "")(&spec)
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-install-", Namespace: "default"}, Spec: spec}
		refused(e, device, operation, ReasonServiceInstallInputs, "not both")
		if copies := e.copies(operation.Name); len(copies) != 0 {
			t.Fatalf("%d sealed copies of a refused installation", len(copies))
		}
	})

	t.Run("a customer's bootstrap Secret beside it is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), func(spec *ops.DeviceInstallationSpec) {
			spec.PublicUserData = publicCloudConfig
			named("cloud-init-customer", "")(spec)
		})
		refused(e, device, operation, ReasonBootstrapUnsupported, "only a staff installation names a bootstrap Secret")
	})

	const notCarried = "does not report that it carries public user-data"

	t.Run("a site that does not report the capability is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.sites.answerUserData(testSite, device.Name, false, nil)
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		refused(e, device, operation, ReasonBootstrapUnsupported, notCarried)
	})

	t.Run("a site that does not carry it still installs without the field", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.sites.answerUserData(testSite, device.Name, false, nil)
		operation := e.customerInstall(device, uid(n), nil)
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("one of two serving sites saying no is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.sites.mu.Lock()
		e.sites.serving[device.Name] = []string{testSite, secondSite}
		e.sites.fences[secondSite+"/"+device.Name] = 0
		e.sites.mu.Unlock()
		e.sites.answerUserData(secondSite, device.Name, false, nil)
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		refused(e, device, operation, ReasonBootstrapUnsupported, notCarried)
	})

	// The delivery check answers first: no site offers any method.
	t.Run("a Device no site serves is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		e.sites.mu.Lock()
		e.sites.serving[device.Name] = []string{}
		e.sites.mu.Unlock()
		refused(e, device, operation, ReasonDeliveryNotOffered, "no site serving the Device")
	})

	t.Run("a site that cannot be asked leaves it Pending until it answers", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		e.sites.answerUserData(testSite, device.Name, false, errors.New("site unreachable"))
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		fence := e.custody(device.Name).Spec.Fence
		e.create(operation)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhasePending, ReasonBootstrapUnsupported)
		if !strings.Contains(status.Message, "could not be asked") {
			t.Fatalf("message %q", status.Message)
		}
		e.requireUntouched(device.Name, fence)
		e.sites.answerUserData(testSite, device.Name, true, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("a site that has reported nothing yet is waited for, not refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh(e)
		operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
		e.sites.answerUserData(testSite, device.Name, false, nil)
		e.sites.mu.Lock()
		e.sites.unknown = true
		e.sites.mu.Unlock()
		defer func() {
			e.sites.mu.Lock()
			e.sites.unknown = false
			e.sites.mu.Unlock()
		}()
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhasePending, "")
	})

	for name, text := range map[string]string{
		// 6 bytes each: 49152 bytes of text alone.
		"8192 characters of <": strings.Repeat("<", 8192),
		// 2 bytes each: 16384 bytes of text alone, so the rest of the spec
		// takes it over the limit.
		"8192 line breaks": strings.Repeat("\n", 8192),
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			e := e.sub(t)
			device := fresh(e)
			operation := e.customerInstall(device, uid(n), publicData(text))
			refused(e, device, operation, ReasonServiceInstallInputs, fmt.Sprintf("is %d bytes as JSON, and a site takes at most 16384", inputsSize(t, operation.Spec)))
		})
	}

	for size, want := range map[int]struct {
		phase  ops.Phase
		reason string
	}{MaxAssignmentInputs: {ops.PhaseAdmitted, ""}, MaxAssignmentInputs + 1: {ops.PhaseFailed, ReasonServiceInstallInputs}} {
		t.Run(fmt.Sprintf("a spec of %d bytes", size), func(t *testing.T) {
			e := e.sub(t)
			device := fresh(e)
			operation := e.customerInstall(device, uid(n), nil)
			padTo(t, &operation.Spec, size)
			e.create(operation)
			e.settle(device.Name)
			e.requirePhase(operation, want.phase, want.reason)
			// The bytes the courier delivers are the stored spec's.
			if got := inputsSize(t, operation.Spec); got != size {
				t.Fatalf("the stored spec is %d bytes, want %d", got, size)
			}
		})
	}
}

// originalSiteRefuses is the bootstrap condition of HTTPSInstall.CheckInputs
// in internal/site/redfishwork/httpsinstall.go as every site build had it from
// 2026-12-09 (ad272fe8) until public user-data was added. Such a build does not
// know spec.publicUserData. It is copied so that this test does not follow the
// current worker. Do not update it.
func originalSiteRefuses(t *testing.T, inputs []byte, snapshot *ops.DeviceSnapshot) bool {
	t.Helper()
	var spec struct {
		Authority          ops.Authority                 `json:"authority"`
		Bootstrap          *ops.SealedInput              `json:"bootstrap"`
		BootstrapSecretRef *ops.BootstrapSecretReference `json:"bootstrapSecretRef"`
	}
	if err := json.Unmarshal(inputs, &spec); err != nil {
		t.Fatal(err)
	}
	return spec.Authority.AllocationRef != nil && (spec.Bootstrap != nil || spec.BootstrapSecretRef != nil || snapshot.Extra["bootstrapDigest"] != "")
}

// TestAnOlderSiteRefusesPublicUserData: a site rolled back to a build that
// predates the field can still have an earlier yes in its report, so it can be
// handed the assignment. It would ignore the text and erase the disk, but it
// refuses the snapshot that admission records.
func TestAnOlderSiteRefusesPublicUserData(t *testing.T) {
	e := startEnv(t)
	for index, tc := range []struct {
		name, text string
	}{{"with public user-data", publicCloudConfig}, {"without it", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			e := e.sub(t)
			n := 7700 + index
			device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
			operation := e.customerInstall(device, uid(n), publicData(tc.text))
			e.create(operation)
			e.settle(device.Name)
			status := e.requirePhase(operation, ops.PhaseAdmitted, "")
			// What delivery.Assignment hands the site: custody's snapshot and
			// the stored spec.
			snapshot := e.custody(device.Name).Spec.ActiveOperation.Snapshot
			inputs, err := json.Marshal(operation.Spec)
			if err != nil {
				t.Fatal(err)
			}
			carries := tc.text != ""
			if got := originalSiteRefuses(t, inputs, &snapshot); got != carries {
				t.Errorf("an older site refuses the assignment: %v, want %v", got, carries)
			}
			want, wantKey := "", ""
			if carries {
				wantKey = "00000000"
				_, _, want = sealed.PublicUserData(operation.Name, tc.text)
			}
			for from, extra := range map[string]map[string]string{"custody": snapshot.Extra, "status": status.Snapshot.Extra} {
				if digest, found := extra[sealed.SnapshotDigest]; digest != want || found != carries {
					t.Errorf("%s: snapshot digest %q (%v), want %q", from, digest, found, want)
				}
				if key, found := extra[sealed.SnapshotDigestKey]; key != wantKey || found != carries {
					t.Errorf("%s: snapshot digest key %q (%v), want %q", from, key, found, wantKey)
				}
				for _, key := range []string{sealed.SnapshotSecretName, sealed.SnapshotSecretUID, sealed.SnapshotSecretResourceVersion} {
					if value, found := extra[key]; found {
						t.Errorf("%s: snapshot %s = %q, though no Secret was read", from, key, value)
					}
				}
			}
			if status.ResolvedBootstrap != nil {
				t.Errorf("resolvedBootstrap = %+v, though no Secret was read", status.ResolvedBootstrap)
			}
		})
	}
}

// TestAnOlderManagerCanWriteStatusForPublicUserData: a manager that predates
// public user-data copies every bootstrap record in the snapshot to
// status.resolvedBootstrap. If the CRD refused that write, the manager could
// neither expire nor stop the installation, and the server would stay held.
func TestAnOlderManagerCanWriteStatusForPublicUserData(t *testing.T) {
	e := startEnv(t)
	const n = 7710
	device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
	e.create(operation)
	e.settle(device.Name)
	status := e.requirePhase(operation, ops.PhaseAdmitted, "")
	// What activeStatus wrote before it left out a record that names no Secret.
	record := sealed.RecordFromSnapshot(status.Snapshot)
	if record == nil {
		t.Fatal("the snapshot records no digest")
	}
	record.ResolvedAt = *status.AdmittedAt
	operation.Status.ResolvedBootstrap = record
	if err := e.admin.Status().Update(e.ctx, operation); err != nil {
		t.Fatalf("the CRD refuses an older manager's status: %v", err)
	}
	if got := e.status(operation).ResolvedBootstrap; got == nil || got.Digest != record.Digest || got.DigestKey != sealed.PublicUserDataDigestKey || got.SecretName != "" {
		t.Fatalf("stored resolvedBootstrap = %+v, want %+v", got, record)
	}
	// This manager, back in charge, removes it: no Secret was resolved.
	e.settle(device.Name)
	if got := e.requirePhase(operation, ops.PhaseAdmitted, "").ResolvedBootstrap; got != nil {
		t.Fatalf("resolvedBootstrap = %+v after the current manager's reconcile", got)
	}
}

// TestPublicUserDataEvidence: success needs the installer to have verified
// the digest of the admitted text; a failure may carry it or none.
func TestPublicUserDataEvidence(t *testing.T) {
	e := startEnv(t)
	n := 7500
	right := func(operation *ops.DeviceInstallation) string {
		_, _, digest := sealed.PublicUserData(operation.Name, operation.Spec.PublicUserData)
		return digest
	}
	none := func(*ops.DeviceInstallation) string { return "" }
	wrong := func(*ops.DeviceInstallation) string { return "sha256:" + strings.Repeat("1", 64) }
	// The digest of the same text for another operation.
	another := func(operation *ops.DeviceInstallation) string {
		_, _, digest := sealed.PublicUserData(operation.Name+"-other", operation.Spec.PublicUserData)
		return digest
	}
	for name, tc := range map[string]struct {
		result   ops.Phase
		verified func(*ops.DeviceInstallation) string
		phase    ops.Phase
		reason   string
	}{
		"success with the digest":                 {ops.PhaseSucceeded, right, ops.PhaseSucceeded, ""},
		"success with no digest":                  {ops.PhaseSucceeded, none, ops.PhaseFailed, ReasonInvalidEvidence},
		"success with a wrong digest":             {ops.PhaseSucceeded, wrong, ops.PhaseFailed, ReasonInvalidEvidence},
		"success with another operation's digest": {ops.PhaseSucceeded, another, ops.PhaseFailed, ReasonInvalidEvidence},
		"failure with no digest":                  {ops.PhaseFailed, none, ops.PhaseFailed, ReasonStepFailed},
		"failure with the digest":                 {ops.PhaseFailed, right, ops.PhaseFailed, ReasonStepFailed},
		"failure with a wrong digest":             {ops.PhaseFailed, wrong, ops.PhaseFailed, ReasonInvalidEvidence},
	} {
		t.Run(name, func(t *testing.T) {
			e := e.sub(t)
			n++
			device := e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
			operation := e.customerInstall(device, uid(n), publicData(publicCloudConfig))
			e.create(operation)
			e.settle(device.Name)
			status := e.requirePhase(operation, ops.PhaseAdmitted, "")
			evidence := firstBoot(status, device)
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: InstallWindowClosedStep, CompletedAt: evidence.FirstBoot.ReportedAt})
			if tc.result == ops.PhaseFailed {
				evidence = ops.InstallationEvidence{Steps: evidence.Steps}
			}
			evidence.InstallerVerifiedBootstrap = tc.verified(operation)
			active := e.custody(device.Name).Spec.ActiveOperation
			result := SiteResult{Site: testSite, Device: device.Name, Operation: active.OperationReference, Fence: active.Fence, Phase: tc.result, Evidence: []byte(encode(t, evidence))}
			if tc.result == ops.PhaseFailed {
				result.Reason, result.Message = ReasonStepFailed, "the disk did not boot"
			}
			if err := e.coord.AcceptResult(e.ctx, result); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, tc.phase, tc.reason)
		})
	}
}

// TestPublicUserDataChecks covers the refusals directly, where admission's
// other checks would answer first.
func TestPublicUserDataChecks(t *testing.T) {
	installation := func(change func(*ops.DeviceInstallationSpec)) *ops.DeviceInstallation {
		spec := ops.DeviceInstallationSpec{PublicUserData: publicCloudConfig, HTTPSInstall: &ops.HTTPSInstallInput{}}
		spec.Authority = allocated("alloc-example")
		change(&spec)
		return &ops.DeviceInstallation{Spec: spec}
	}
	for name, tc := range map[string]struct {
		change func(*ops.DeviceInstallationSpec)
		reason string
	}{
		"accepted":                {func(*ops.DeviceInstallationSpec) {}, ""},
		"no field, staff":         {func(s *ops.DeviceInstallationSpec) { s.PublicUserData, s.Authority = "", service("example") }, ""},
		"staff with httpsInstall": {func(s *ops.DeviceInstallationSpec) { s.Authority = service("example") }, ReasonBootstrapUnsupported},
		"no httpsInstall":         {func(s *ops.DeviceInstallationSpec) { s.HTTPSInstall = nil }, ReasonBootstrapUnsupported},
		"beside bootstrap":        {func(s *ops.DeviceInstallationSpec) { s.Bootstrap = &ops.SealedInput{} }, ReasonServiceInstallInputs},
		"beside the Secret":       {func(s *ops.DeviceInstallationSpec) { s.BootstrapSecretRef = &ops.BootstrapSecretReference{} }, ReasonServiceInstallInputs},
	} {
		refusal := checkPublicUserData(installation(tc.change))
		if (refusal == nil) != (tc.reason == "") || refusal != nil && refusal.Reason != tc.reason {
			t.Errorf("%s: %+v, want reason %q", name, refusal, tc.reason)
		}
	}
	refusal := checkSitesCarryPublicUserData(context.Background(), &Admission{Device: &inventory.Device{}}, installation(func(*ops.DeviceInstallationSpec) {}))
	if refusal == nil || refusal.Retry || refusal.Reason != ReasonBootstrapUnsupported {
		t.Errorf("no Sites: %+v", refusal)
	}

	refusal = checkSitesCarryPublicUserData(context.Background(), &Admission{Device: &inventory.Device{}, Sites: carryingSites{}}, installation(func(*ops.DeviceInstallationSpec) {}))
	if refusal == nil || refusal.Retry || refusal.Reason != ReasonBootstrapUnsupported {
		t.Errorf("no serving site: %+v", refusal)
	}

	ordinary := installation(func(*ops.DeviceInstallationSpec) {}).Spec
	if refusal := checkInputsSize(ordinary); refusal != nil {
		t.Errorf("an ordinary spec: %+v", refusal)
	}
	for size, ok := range map[int]bool{MaxAssignmentInputs - 1: true, MaxAssignmentInputs: true, MaxAssignmentInputs + 1: false} {
		spec := ordinary
		padTo(t, &spec, size)
		if refusal := checkInputsSize(spec); (refusal == nil) != ok {
			t.Errorf("%d bytes: %+v", size, refusal)
		}
	}
	if MaxAssignmentInputs != 16<<10 {
		t.Errorf("MaxAssignmentInputs = %d, want 16 KiB", MaxAssignmentInputs)
	}
}

// TestPublicUserDataCarriedOnlyWhereEveryServingSiteSaysSo fails closed,
// also with no Sites at all.
func TestPublicUserDataCarriedOnlyWhereEveryServingSiteSaysSo(t *testing.T) {
	device := &inventory.Device{}
	both := []string{"site-a", "site-b"}
	for name, test := range map[string]struct {
		sites Sites
		want  bool
		fails bool
	}{
		"every serving site carries":    {carryingSites{carries: map[string]bool{"site-a": true, "site-b": true}, serving: both}, true, false},
		"one serving site does not say": {carryingSites{carries: map[string]bool{"site-a": true}, serving: both}, false, false},
		"the other does not say":        {carryingSites{carries: map[string]bool{"site-b": true}, serving: both}, false, false},
		"no site serves the Device":     {carryingSites{carries: map[string]bool{"site-a": true}}, false, false},
		"a site cannot be read":         {carryingSites{carries: map[string]bool{"site-a": true}, serving: both[:1], err: errors.New("unreachable")}, false, true},
		"no sites":                      {nil, false, false},
	} {
		carried, err := PublicUserDataCarried(context.Background(), test.sites, device)
		if carried != test.want || (err != nil) != test.fails {
			t.Errorf("%s: %v, %v", name, carried, err)
		}
	}
}

// carryingSites serves one Device from the sites it names, each reporting
// whether it carries public user-data.
type carryingSites struct {
	twoSites
	carries map[string]bool
	serving []string
	err     error
}

func (c carryingSites) Serving(*inventory.Device) []string { return c.serving }
func (c carryingSites) PublicUserData(_ context.Context, site string, _ *inventory.Device) (bool, error) {
	return c.carries[site], c.err
}

// TestPublicUserDataSchema: the API server bounds the field at 1 to 8192
// characters and keeps what it accepts.
func TestPublicUserDataSchema(t *testing.T) {
	e := startEnv(t)
	device := e.device("server-example-schema", uid(7600), fmt.Sprintf("%064x", 7600))
	// Unstructured, so an empty string is sent rather than omitted.
	create := func(name, text string) error {
		spec := serviceInstallSpec(device)
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: spec})
		if err != nil {
			t.Fatal(err)
		}
		unstructuredObject := &unstructured.Unstructured{Object: object}
		unstructuredObject.SetGroupVersionKind(ops.GroupVersion.WithKind("DeviceInstallation"))
		if err := unstructured.SetNestedField(object, text, "spec", "publicUserData"); err != nil {
			t.Fatal(err)
		}
		return e.admin.Create(e.ctx, unstructuredObject)
	}
	for name, text := range map[string]string{"empty": "", "over-long": strings.Repeat("a", 8193)} {
		if err := create("install-"+name, text); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.publicUserData") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, text := range map[string]string{
		"one":    "a",
		"full":   strings.Repeat("a", 8192),
		"quoted": publicCloudConfig,
		// The bound counts characters, not bytes.
		"multibyte": strings.Repeat("é", 8192),
	} {
		if err := create("install-"+name, text); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		stored := &ops.DeviceInstallation{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: "default", Name: "install-" + name}, stored); err != nil {
			t.Fatal(err)
		}
		if stored.Spec.PublicUserData != text {
			t.Errorf("%s: stored %d bytes, want %d", name, len(stored.Spec.PublicUserData), len(text))
		}
	}
}
