package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	"golang.org/x/crypto/ssh"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/staging"
)

const (
	testNamespace = "default"
	machineUID    = "00000000-0000-4000-8000-000000000001"
	testDigest    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

// apiWorld is a project's Bare Metal API, faked. keysAccepted says whether
// the Installation schema has the SSH key field; without it, strict field
// checking refuses keys and other checking drops them, as the API server
// does.
type apiWorld struct {
	t            *testing.T
	client       client.WithWatch
	mu           sync.Mutex
	keysAccepted bool
	// ignoreStrict drops keys even under strict field checking.
	ignoreStrict bool
	// ignoreDryRun stores a dry-run create.
	ignoreDryRun bool
	// dropKeysOnCreate drops keys on the real create only.
	dropKeysOnCreate bool
	// createErr, when set, is returned by the real create, after storing
	// the object when createStores is true.
	createErr    error
	createStores bool
	creates      int
	dryRuns      int
	// onGet changes an Installation as a read returns it, by read count.
	onGet map[string]func(read int, installation *fleetv1.Installation)
	reads map[string]int
	// missing reads of these names answer not found.
	missing map[string]bool
	// machineAgain, once replaced is set, is what a read of a Machine
	// returns, or nil when it is gone.
	machineAgain func() *fleetv1.Machine
	replaced     bool
}

func newAPIWorld(t *testing.T, objects ...client.Object) *apiWorld {
	t.Helper()
	withProject(t, &fakeEntitlements{items: []servicesv1alpha1.ServiceEntitlement{entitlement(servicesv1alpha1.EntitlementPhaseActive, metav1.ConditionTrue, "Entitled")}})
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	w := &apiWorld{t: t, onGet: map[string]func(int, *fleetv1.Installation){}, reads: map[string]int{}, missing: map[string]bool{}}
	w.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: w.create,
		Get:    w.get,
	}).Build()
	stub(t, &newMetalClient, func(credentials) (client.Client, error) { return w.client, nil })
	stub(t, &isTerminal, func(any) bool { return true })
	stub(t, &pollInterval, time.Millisecond)
	return w
}

func (w *apiWorld) create(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
	options := &client.CreateOptions{}
	options.ApplyOptions(opts)
	installation, ok := object.(*fleetv1.Installation)
	dryRun := slices.Contains(options.DryRun, metav1.DryRunAll)
	w.mu.Lock()
	if dryRun {
		w.dryRuns++
	} else {
		w.creates++
	}
	w.mu.Unlock()
	if ok && len(installation.Spec.SSHAuthorizedKeys) > 0 && !w.keysAccepted {
		if options.FieldValidation == metav1.FieldValidationStrict && !w.ignoreStrict {
			return apierrors.NewBadRequest(`Installation in version "v1alpha1" cannot be handled as a Installation: strict decoding error: unknown field "spec.sshAuthorizedKeys"`)
		}
		installation.Spec.SSHAuthorizedKeys = nil
	}
	if ok && w.keysAccepted {
		// The CRD's rule: keys need the fixed bootstrap name, and the name
		// needs keys.
		named := installation.Spec.BootstrapConfigRef != nil && installation.Spec.BootstrapConfigRef.Name == fleetv1.SSHKeysBootstrapName
		if named != (len(installation.Spec.SSHAuthorizedKeys) > 0) {
			return apierrors.NewInvalid(fleetv1.GroupVersion.WithKind("Installation").GroupKind(), installation.Name, nil)
		}
	}
	if ok && !dryRun && w.dropKeysOnCreate {
		installation.Spec.SSHAuthorizedKeys = nil
	}
	if dryRun && w.ignoreDryRun {
		return c.Create(ctx, object)
	}
	if !dryRun && w.createErr != nil {
		if w.createStores {
			if err := c.Create(ctx, object); err != nil {
				return err
			}
		}
		return w.createErr
	}
	return c.Create(ctx, object, opts...)
}

func (w *apiWorld) get(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if m, ok := object.(*fleetv1.Machine); ok && w.replaced {
		again := w.machineAgain()
		if again == nil {
			return apierrors.NewNotFound(fleetv1.GroupVersion.WithResource("machines").GroupResource(), key.Name)
		}
		*m = *again
		return nil
	}
	installation, ok := object.(*fleetv1.Installation)
	if ok && w.missing[key.Name] {
		return apierrors.NewNotFound(fleetv1.GroupVersion.WithResource("installations").GroupResource(), key.Name)
	}
	if err := c.Get(ctx, key, object, opts...); err != nil {
		return err
	}
	if ok {
		w.mu.Lock()
		w.reads[key.Name]++
		read, change := w.reads[key.Name], w.onGet[key.Name]
		w.mu.Unlock()
		if change != nil {
			change(read, installation)
		}
	}
	return nil
}

func (w *apiWorld) installations() []fleetv1.Installation {
	w.t.Helper()
	var list fleetv1.InstallationList
	if err := w.client.List(context.Background(), &list); err != nil {
		w.t.Fatal(err)
	}
	return list.Items
}

func machine(name string, current string) *fleetv1.Machine {
	m := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name, UID: types.UID(machineUID)}}
	m.Status.Phase = "Ready"
	m.Status.AllocatedHardware = &fleetv1.AllocatedHardwareStatus{Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64"}, Firmware: &fleetv1.HardwareFirmware{BootMode: "UEFI"}}}
	if current != "" {
		m.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: current}
	}
	return m
}

// adopted is a Machine whose server ran a workload before Fleet took it over.
func adopted(m *fleetv1.Machine, reason string) *fleetv1.Machine {
	m.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: reason}}
	return m
}

func image(name, availability string, login bool) *fleetv1.MachineImage {
	i := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
	i.Spec.Source = &fleetv1.SourceReference{Name: name}
	i.Status.Resolved = &fleetv1.ImageDefinition{Family: "debian", Version: "12.8", Architecture: "amd64", FirmwareModes: []string{"UEFI"}, Digest: testDigest}
	if login {
		i.Status.Resolved.LoginUser = "debian"
		i.Status.Resolved.BootstrapFormats = []string{fleetv1.BootstrapNoCloud}
	}
	switch availability {
	case imageAvailable:
		i.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue, Reason: "Published"}}
	case imageWithdrawn:
		i.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionFalse, Reason: "Withdrawn"}}
	}
	return i
}

// What an ended Installation did to the disk, as status.outcome.diskEffect says.
const (
	diskUnchanged      = "Unchanged"
	diskMayHaveChanged = "MayHaveChanged"
	diskWritten        = "Written"
)

// outcomeFor is an ended Installation's outcome with the disk effect given,
// or nil for none.
func outcomeFor(phase, disk string) *fleetv1.InstallationOutcome {
	if disk == "" {
		return nil
	}
	switch {
	case phase == phaseReady:
		return &fleetv1.InstallationOutcome{Result: fleetv1.InstallResultInstalled, DiskEffect: disk, Retry: fleetv1.InstallationRetry{Safety: "Safe"}, Next: fleetv1.InstallNextNone}
	case disk == diskUnchanged:
		return &fleetv1.InstallationOutcome{Result: fleetv1.InstallResultFailed, DiskEffect: disk, Retry: fleetv1.InstallationRetry{Safety: "Safe"}, Next: fleetv1.InstallNextTryAgain}
	}
	return &fleetv1.InstallationOutcome{Result: fleetv1.InstallResultFailed, DiskEffect: disk,
		Retry: fleetv1.InstallationRetry{Safety: "Unsafe", Reason: "The disk may have changed. Reinstall to replace what's on it."}, Next: fleetv1.InstallNextReinstall}
}

// refused is a failed Installation whose outcome does not offer the same
// request again: the cause's reason and words, what to do, and the next
// request.
func refused(i *fleetv1.Installation, reason, message, safety, advice, next string) *fleetv1.Installation {
	i.Status.Outcome.Cause = &fleetv1.InstallationCause{Reason: reason, Message: message}
	i.Status.Outcome.Retry, i.Status.Outcome.Next = fleetv1.InstallationRetry{Safety: safety, Reason: message + " " + advice}, next
	return failed(i, reason, message)
}

// overtakenByInstall is a failed Installation that another install came before, as
// the service records it.
func overtakenByInstall(i *fleetv1.Installation) *fleetv1.Installation {
	return refused(i, "OvertakenByInstall", "Another install on this machine came first.", "AfterFix", "Reinstall to replace what the machine runs now.", fleetv1.InstallNextReinstall)
}

func installation(name, machineName, predecessor, imageName, phase, disk string, created time.Time) *fleetv1.Installation {
	i := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name, CreationTimestamp: metav1.NewTime(created)}}
	i.Spec.MachineRef.Name = machineName
	i.Spec.ImageRef.Name = imageName
	i.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "None"}
	if predecessor != noPredecessor {
		i.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: predecessor}
	}
	i.Status.Phase, i.Status.Outcome = phase, outcomeFor(phase, disk)
	if phase != "" {
		i.Status.MachineUID = machineUID
	}
	if phase == phaseReady || phase == phaseFailed {
		completed := metav1.NewTime(created.Add(20 * time.Minute))
		i.Status.CompletedAt = &completed
	}
	if phase == phaseReady {
		i.Status.ResolvedImage = &fleetv1.ResolvedImage{Name: imageName + "-amd64", Digest: testDigest}
	}
	return i
}

func failed(i *fleetv1.Installation, reason, message string) *fleetv1.Installation {
	i.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: message}}
	return i
}

var t0 = time.Date(2026, 11, 2, 13, 40, 0, 0, time.UTC)

// executeWith runs the plugin with ctx and stdin.
func executeWith(ctx context.Context, stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(ctx, args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func keyFile(t *testing.T) string {
	t.Helper()
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519.pub")
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " alice@example.com\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallCreatesAfterConfirmation(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "install", "worker-01", "--image", "debian-12", "--no-ssh-key")
	if code != 0 {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	for _, want := range []string{"Install an OS on Machine worker-01", "Project:", "project-a", "no installation recorded", "Nobody will be able to log in", "Anything on it is lost.", "Type the Machine name", "installations wait " + name + " --project project-a"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if stdout != "Installation "+name+" created. The service installs it next.\n" {
		t.Errorf("stdout = %q", stdout)
	}
	items := w.installations()
	if len(items) != 1 || items[0].Name != name || items[0].Spec.ExpectedPredecessor.Type != "None" || items[0].Spec.ImageRef.Name != "debian-12" || items[0].Spec.MachineRef.Name != "worker-01" {
		t.Fatalf("installations = %+v", items)
	}
}

// printedCommand is the arguments of the command that stderr ends with.
func printedCommand(t *testing.T, stderr string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	args, found := strings.CutPrefix(strings.TrimSpace(lines[len(lines)-1]), "datumctl metal ")
	if !found {
		t.Fatalf("no command to run:\n%s", stderr)
	}
	return strings.Fields(args)
}

// install --yes on an adopted server that Fleet has installed nothing on
// refuses and says why. The command it prints makes the same request.
func TestInstallOverAWorkload(t *testing.T) {
	for _, reason := range []string{staging.ReasonAdopted, staging.ReasonAdoptedUnobserved, staging.ReasonAdoptedNetwork} {
		t.Run(reason, func(t *testing.T) {
			w := newAPIWorld(t, adopted(machine("worker-01", ""), reason), image("debian-12", imageAvailable, true))
			w.keysAccepted = true
			key := keyFile(t)
			code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--name", "worker-01-os", "--yes")
			if code != exitError || stdout != "" || !strings.Contains(stderr, "already runs a workload that Fleet did not install") || !strings.Contains(stderr, "Nothing was sent") || w.creates != 0 || w.dryRuns != 0 {
				t.Fatalf("install = %d %q %q, creates %d, dry runs %d", code, stdout, stderr, w.creates, w.dryRuns)
			}

			args := append(printedCommand(t, stderr), "--yes")
			args[slices.Index(args, "KEY-FILE")] = key
			code, _, stderr = execute(args...)
			if code != 0 || w.creates != 1 || !strings.Contains(stderr, "runs a workload Fleet did not install") || !strings.Contains(stderr, "including the workload the server already runs") || strings.Contains(stderr, "no installation recorded") {
				t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates)
			}
			if items := w.installations(); len(items) != 1 || items[0].Name != "worker-01-os" || !replacesWorkload(&items[0]) {
				t.Fatalf("installations = %+v", items)
			}
		})
	}
}

// After a failed install that may have written the disk, the refusal and the
// plan speak of the workload in the past.
func TestInstallOverAWorkloadAfterAFailure(t *testing.T) {
	w := newAPIWorld(t, adopted(machine("worker-01", ""), staging.ReasonAdopted), image("debian-12", imageAvailable, true),
		failed(installation("worker-01-x", "worker-01", noPredecessor, "debian-11", phaseFailed, diskMayHaveChanged, t0), "StepFailed", "Synthetic."))
	code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
	if code != exitError || !strings.Contains(stderr, "already ran a workload that Fleet did not install, and an install erases what is left of it") || w.creates != 0 {
		t.Fatalf("install = %d %q, creates %d", code, stderr, w.creates)
	}
	args := append(printedCommand(t, stderr), "--yes")
	code, _, stderr = execute(args...)
	if code != 0 || w.creates != 1 || !strings.Contains(stderr, "ran a workload Fleet did not install") || !strings.Contains(stderr, "what is left of the workload the server already ran") || strings.Contains(stderr, "runs") {
		t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates)
	}
}

// withOS is a Machine whose OS status reads state, with no current install.
func withOS(m *fleetv1.Machine, state string) *fleetv1.Machine {
	m.Status.OperatingSystem = &fleetv1.OperatingSystemStatus{State: state}
	return m
}

// A Machine can have an OS, or may have one, and name no current installation.
// --yes alone does not say that it may go, reinstall points at the command that
// does, and a rerun of that command never installs a second time.
func TestInstallOverAnOSNothingNames(t *testing.T) {
	// The service refuses ExistingWorkload once an install has succeeded.
	none := fleetv1.InstallationPredecessor{Type: "None"}
	for state, test := range map[string]struct{ warns, plan string }{
		fleetv1.OSInstalled: {"has an OS installed that Fleet can't tie to a named installation", "OS installed, by an installation Fleet can't name"},
		fleetv1.OSUnknown:   {"can't tell which OS Machine worker-01 has", "OS unknown"},
	} {
		t.Run(state, func(t *testing.T) {
			bare := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key"}
			var args []string
			for _, command := range [][]string{append(slices.Clone(bare), "--yes"), {"reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"}} {
				w := newAPIWorld(t, withOS(machine("worker-01", ""), state), image("debian-12", imageAvailable, true))
				code, stdout, stderr := execute(command...)
				if code != exitError || stdout != "" || w.creates != 0 || !strings.Contains(stderr, test.warns) || !strings.Contains(stderr, "replaces what is on the boot disk") {
					t.Fatalf("%v = %d %q %q, creates %d", command, code, stdout, stderr, w.creates)
				}
				args = append(printedCommand(t, stderr), "--yes")
				if args[0] != "install" || !slices.Contains(args, "--replace-workload") {
					t.Fatalf("%v prints %v", command, args)
				}
				code, _, stderr = execute(args...)
				if code != 0 || w.creates != 1 || !strings.Contains(stderr, test.plan) || !strings.Contains(stderr, "replaces what is on the Machine's boot disk") || strings.Contains(stderr, "no installation recorded") {
					t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates)
				}
				if items := w.installations(); len(items) != 1 || items[0].Spec.ExpectedPredecessor != none {
					t.Fatalf("installations = %+v", items)
				}
				if code, _, stderr := execute(args...); code != 0 || w.creates != 1 {
					t.Fatalf("rerun of %v = %d %q, creates %d", args, code, stderr, w.creates)
				}
			}

			// After the install succeeded, a rerun still finds it.
			name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
			done := installation(name, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
			w := newAPIWorld(t, machine("worker-01", name), image("debian-12", imageAvailable, true), done)
			if code, stdout, stderr := execute(args...); code != 0 || w.creates != 0 || !strings.Contains(stdout, name+" already exists and is ready") {
				t.Fatalf("rerun once ready = %d %q %q, creates %d", code, stdout, stderr, w.creates)
			}

			// The command after a failure asks the same under a new name.
			broken := failed(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, diskMayHaveChanged, t0), "StepFailed", "Synthetic.")
			w = newAPIWorld(t, withOS(machine("worker-01", ""), state), image("debian-12", imageAvailable, true), broken)
			_, stdout, _ := execute("installations", "describe", name)
			again := append(printedCommand(t, stdout), "--yes")
			if code, _, stderr := execute(again...); code != 0 || w.creates != 1 || !slices.Contains(again, "--replace-workload") {
				t.Fatalf("%v = %d %q, creates %d", again, code, stderr, w.creates)
			}
			for _, item := range w.installations() {
				if item.Spec.ExpectedPredecessor != none {
					t.Fatalf("installations = %+v", w.installations())
				}
			}

			// A request of the name that says ExistingWorkload is found too.
			over := installation("worker-01-os", "worker-01", noPredecessor, "debian-12", "Installing", "", t0)
			over.Spec.ExpectedPredecessor.Type = fleetv1.PredecessorExistingWorkload
			w = newAPIWorld(t, withOS(machine("worker-01", ""), state), image("debian-12", imageAvailable, true), over)
			if code, stdout, stderr := execute(append(slices.Clone(bare), "--name", "worker-01-os", "--replace-workload", "--yes")...); code != 0 || w.creates != 0 || !strings.Contains(stdout, "already exists") {
				t.Fatalf("rerun by name = %d %q %q", code, stdout, stderr)
			}

			// At a terminal the plan says it and the Machine's name confirms it.
			w = newAPIWorld(t, withOS(machine("worker-01", ""), state), image("debian-12", imageAvailable, true))
			code, _, stderr := executeWith(context.Background(), "worker-01\n", bare...)
			plan, _, asked := strings.Cut(stderr, "Type the Machine name")
			if items := w.installations(); !asked || code != 0 || !strings.Contains(plan, "replaces what is on the Machine's boot disk") || len(items) != 1 || items[0].Spec.ExpectedPredecessor != none {
				t.Fatalf("install = %d %q, installations %+v", code, stderr, items)
			}
		})
	}

	// Nothing on the disk, or a current installation, needs no flag.
	w := newAPIWorld(t, withOS(machine("worker-01", ""), fleetv1.OSNotInstalled), image("debian-12", imageAvailable, true))
	if code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"); code != 0 || w.creates != 1 {
		t.Fatalf("install = %d %q", code, stderr)
	}
	w = newAPIWorld(t, withOS(machine("worker-01", "worker-01-a"), fleetv1.OSInstalled), image("debian-12", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0))
	if code, _, stderr := execute("reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes"); code != 0 || w.creates != 1 || strings.Contains(stderr, "can't") {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

// unbound is a Machine as Fleet reports one that is not bound: no hardware,
// and one reason on Bound and Ready.
func unbound(m *fleetv1.Machine, reason string) *fleetv1.Machine {
	m.Status.Phase, m.Status.AllocatedHardware = "Pending", nil
	for _, kind := range []string{"Bound", "Ready"} {
		m.Status.Conditions = append(m.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionFalse, Reason: reason})
	}
	return m
}

// While Fleet has lost custody of a bound Machine's server, its status does
// not say whether the server was adopted, so install --yes refuses.
func TestInstallWhileCustodyIsLost(t *testing.T) {
	w := newAPIWorld(t, unbound(machine("worker-01", ""), staging.ReasonCustodyLost), image("debian-12", imageAvailable, true))
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
	if code != exitError || stdout != "" || !strings.Contains(stderr, "cannot tell whether the server runs a workload") || !strings.Contains(stderr, "Nothing was sent") || w.creates != 0 {
		t.Fatalf("install = %d %q %q, creates %d", code, stdout, stderr, w.creates)
	}
	args := append(printedCommand(t, stderr), "--yes")
	code, _, stderr = execute(args...)
	if code != 0 || w.creates != 1 || !strings.Contains(stderr, "may run a workload Fleet did not install") || strings.Contains(stderr, "no installation recorded") {
		t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates)
	}
	if items := w.installations(); len(items) != 1 || !replacesWorkload(&items[0]) {
		t.Fatalf("installations = %+v", items)
	}

	// With an Installation on record, the server runs what Fleet installed.
	w = newAPIWorld(t, unbound(machine("worker-01", "worker-01-a"), staging.ReasonCustodyLost), image("debian-12", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0))
	code, _, stderr = execute("reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes")
	if code != 0 || strings.Contains(stderr, "workload") || w.creates != 1 {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

// A Machine that was never bound installs with --yes alone.
func TestInstallBeforeTheMachineIsBound(t *testing.T) {
	bare := machine("worker-01", "")
	bare.Status = fleetv1.MachineStatus{}
	for name, m := range map[string]*fleetv1.Machine{
		"no status":         bare,
		"no capacity":       unbound(machine("worker-01", ""), "InsufficientCapacity"),
		"awaiting delivery": unbound(machine("worker-01", ""), fleetv1.ReasonAwaitingDelivery),
	} {
		w := newAPIWorld(t, m, image("debian-12", imageAvailable, true))
		code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
		if code != 0 || w.creates != 1 || !strings.Contains(stderr, "no installation recorded") || strings.Contains(stderr, "workload") {
			t.Fatalf("%s: install = %d %q, creates %d", name, code, stderr, w.creates)
		}
		if items := w.installations(); len(items) != 1 || items[0].Spec.ExpectedPredecessor != (fleetv1.InstallationPredecessor{Type: "None"}) {
			t.Fatalf("%s: installations = %+v", name, items)
		}
	}
}

// At a terminal the plan names the workload, and typing the Machine's name
// is enough, as for a reinstall.
func TestInstallOverAWorkloadConfirmed(t *testing.T) {
	args := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key"}
	for _, answer := range []string{"yes\n", "worker-01\n"} {
		w := newAPIWorld(t, adopted(machine("worker-01", ""), staging.ReasonAdopted), image("debian-12", imageAvailable, true))
		code, _, stderr := executeWith(context.Background(), answer, args...)
		plan, _, asked := strings.Cut(stderr, "Type the Machine name")
		if !asked || !strings.Contains(plan, "runs a workload Fleet did not install") || !strings.Contains(plan, "including the workload the server already runs") {
			t.Fatalf("install = %d %q", code, stderr)
		}
		wantCode, wantCreates := exitDeclined, 0
		if answer == "worker-01\n" {
			wantCode, wantCreates = 0, 1
		}
		if code != wantCode || w.creates != wantCreates {
			t.Fatalf("answer %q = %d %q, creates %d", answer, code, stderr, w.creates)
		}
		if items := w.installations(); len(items) != wantCreates || wantCreates == 1 && !replacesWorkload(&items[0]) {
			t.Fatalf("answer %q: installations = %+v", answer, items)
		}
	}
}

// The service refused an install that did not mention the workload. The
// command it leads to asks under another derived name, even when the Machine
// does not show the workload, and a rerun finds the request that ran.
func TestInstallAfterTheServiceRefusedForAWorkload(t *testing.T) {
	bare := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key"}
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	for state, m := range map[string]*fleetv1.Machine{
		"adopted":      adopted(machine("worker-01", ""), staging.ReasonAdopted),
		"not shown":    machine("worker-01", ""),
		"custody lost": unbound(machine("worker-01", ""), staging.ReasonCustodyLost),
	} {
		t.Run(state, func(t *testing.T) {
			w := newAPIWorld(t, m, image("debian-12", imageAvailable, true),
				refused(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), staging.ReasonWorkloadNotAcknowledged, "Synthetic.", "AfterFix", "Install again and say to replace the workload.", fleetv1.InstallNextReplaceWorkload))
			code, _, stderr := execute(append(slices.Clone(bare), "--yes")...)
			if code != exitError || w.creates != 0 || !strings.Contains(stderr, "already runs a workload that Fleet did not install") {
				t.Fatalf("rerun = %d %q, creates %d", code, stderr, w.creates)
			}
			args := append(printedCommand(t, stderr), "--yes")
			if code, _, stderr := execute(args...); !slices.Contains(args, "--replace-workload") || slices.Contains(args, "--name") || code != 0 || w.creates != 1 {
				t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates)
			}
			var made *fleetv1.Installation
			for _, item := range w.installations() {
				if item.Name != name {
					made = &item
				}
			}
			if made == nil || made.Name != derivedName(m, overWorkload, "debian-12") || !replacesWorkload(made) {
				t.Fatalf("installations = %+v", w.installations())
			}
			made.Status = installation("", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0).Status
			if err := w.client.Update(context.Background(), made); err != nil {
				t.Fatal(err)
			}
			for _, rerun := range [][]string{args, append(slices.Clone(bare), "--yes"), bare, append(slices.Clone(bare), "--name", made.Name)} {
				if code, stdout, stderr := execute(rerun...); code != 0 || w.creates != 1 || !strings.Contains(stdout, made.Name+" already exists and is ready") {
					t.Fatalf("%v = %d %q %q, creates %d", rerun, code, stdout, stderr, w.creates)
				}
			}
			if _, stdout, _ := execute("installations", "describe", made.Name); !strings.Contains(stdout, "any workload Fleet did not install") {
				t.Fatalf("describe:\n%s", stdout)
			}
		})
	}
}

// A CLI from before ExistingWorkload sent None with --replace-workload. A rerun
// of the same command finds that request, whatever became of it, and the
// command to try again after a failure makes a new one.
func TestReplaceWorkloadFindsAnEarlierVersionsRequest(t *testing.T) {
	args := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replace-workload", "--yes"}
	derived := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	for _, name := range []string{derived, "worker-01-os"} {
		command := args
		if name != derived {
			command = append(slices.Clone(args), "--name", name)
		}
		for phase, want := range map[string]int{"": 0, "Installing": 0, phaseReady: 0, phaseFailed: exitError} {
			earlier := installation(name, "worker-01", noPredecessor, "debian-12", phase, "", t0)
			if phase == phaseFailed {
				earlier = failed(earlier, "StepFailed", "Synthetic.")
				earlier.Status.Outcome = outcomeFor(phaseFailed, diskMayHaveChanged)
			}
			w := newAPIWorld(t, adopted(machine("worker-01", ""), staging.ReasonAdopted), image("debian-12", imageAvailable, true), earlier)
			code, stdout, stderr := execute(command...)
			if code != want || w.creates != 0 || !strings.Contains(stdout, "Installation "+name+" already exists") {
				t.Fatalf("%s %q: install = %d %q %q, creates %d", name, phase, code, stdout, stderr, w.creates)
			}
			if phase != phaseFailed {
				continue
			}
			retry := append(printedCommand(t, stderr), "--yes")
			if code, _, stderr := execute(retry...); code != 0 || w.creates != 1 {
				t.Fatalf("%v = %d %q, creates %d", retry, code, stderr, w.creates)
			}
			if !slices.ContainsFunc(w.installations(), func(i fleetv1.Installation) bool { return i.Name != name && replacesWorkload(&i) }) {
				t.Fatalf("%v: installations = %+v", retry, w.installations())
			}
		}
	}

	// Another request under that name is not this one.
	other := installation(derived, "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0)
	other.Spec.BootstrapConfigRef, other.Spec.SSHAuthorizedKeys = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}, []string{"ssh-ed25519 AAAA"}
	w := newAPIWorld(t, adopted(machine("worker-01", ""), staging.ReasonAdopted), image("debian-12", imageAvailable, true), other)
	if code, _, stderr := execute(args...); code != 0 || w.creates != 1 {
		t.Fatalf("install = %d %q, creates %d", code, stderr, w.creates)
	}
}

// An install with --replace-workload failed, and the Machine shows no workload
// any more. The command to try again makes a new request instead of finding the
// failed one, also when the first name it would take is in use.
func TestRetryOnceTheMachineShowsNoWorkload(t *testing.T) {
	m := machine("worker-01", "")
	over, bare := derivedName(m, overWorkload, "debian-12"), derivedName(m, noPredecessor, "debian-12")
	first := failed(installation(over, "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Synthetic.")
	first.Spec.ExpectedPredecessor.Type = fleetv1.PredecessorExistingWorkload
	taken := failed(installation(bare, "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Synthetic.")
	for want, objects := range map[string][]client.Object{bare: {first}, bare + "-2": {first, taken}} {
		w := newAPIWorld(t, append(objects, m, image("debian-12", imageAvailable, true))...)
		for _, args := range [][]string{
			{"installations", "describe", over},
			{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replace-workload", "--yes"},
		} {
			_, stdout, stderr := execute(args...)
			retry := printedCommand(t, stdout+stderr)
			if name := slices.Index(retry, "--name"); name < 0 || retry[name+1] != want || w.creates != 0 {
				t.Fatalf("%v prints %v, creates %d; want --name %s", args, retry, w.creates, want)
			}
		}
		_, stdout, _ := execute("installations", "describe", over)
		retry := append(printedCommand(t, stdout), "--yes")
		if code, _, stderr := execute(retry...); code != 0 || w.creates != 1 {
			t.Fatalf("%v = %d %q, creates %d", retry, code, stderr, w.creates)
		}
	}
}

// answering runs during, once, before it gives the prompt its answer.
type answering struct {
	io.Reader
	during func()
}

func (a *answering) Read(p []byte) (int, error) {
	if during := a.during; during != nil {
		a.during = nil
		during()
	}
	return a.Reader.Read(p)
}

// The Machine is read again after the prompt. When it is not what the plan
// showed, nothing is sent.
func TestTheMachineIsReadAgainAfterThePrompt(t *testing.T) {
	install := []string{"install", "worker-01", "--image", "debian-13", "--no-ssh-key"}
	reinstall := []string{"reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key"}
	first := func() *fleetv1.Installation {
		return installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	}
	second := func(phase, disk string) *fleetv1.Installation {
		return installation("worker-01-b", "worker-01", "worker-01-a", "debian-12", phase, disk, t0.Add(time.Hour))
	}
	recreated := func(m *fleetv1.Machine) *fleetv1.Machine {
		m.UID = "00000000-0000-4000-8000-0000000000bb"
		return m
	}
	deleting := func(m *fleetv1.Machine) *fleetv1.Machine {
		now := metav1.Now()
		m.DeletionTimestamp, m.Finalizers = &now, []string{"example.com/held"}
		return m
	}
	for name, test := range map[string]struct {
		args          []string
		before, after *fleetv1.Machine
		// also is created during the prompt.
		also *fleetv1.Installation
		want string
	}{
		"install, unchanged":                      {install, machine("worker-01", ""), machine("worker-01", ""), nil, ""},
		"install, gone":                           {install, machine("worker-01", ""), nil, nil, "does not exist any more"},
		"install, recreated":                      {install, machine("worker-01", ""), recreated(machine("worker-01", "")), nil, "another Machine of the same name"},
		"install, deleting":                       {install, machine("worker-01", ""), deleting(machine("worker-01", "")), nil, "is being deleted"},
		"install, a workload shows":               {install, machine("worker-01", ""), adopted(machine("worker-01", ""), staging.ReasonAdopted), nil, "workload"},
		"install, an OS shows":                    {install, machine("worker-01", ""), withOS(machine("worker-01", ""), fleetv1.OSInstalled), nil, "workload"},
		"install, custody lost":                   {install, machine("worker-01", ""), unbound(machine("worker-01", ""), staging.ReasonCustodyLost), nil, "workload"},
		"install, installed since":                {install, machine("worker-01", ""), machine("worker-01", "worker-01-a"), first(), "current installation changed"},
		"reinstall, unchanged":                    {reinstall, machine("worker-01", "worker-01-a"), machine("worker-01", "worker-01-a"), nil, ""},
		"reinstall, recreated":                    {reinstall, machine("worker-01", "worker-01-a"), recreated(machine("worker-01", "worker-01-a")), nil, "another Machine of the same name"},
		"reinstall, deleting":                     {reinstall, machine("worker-01", "worker-01-a"), deleting(machine("worker-01", "worker-01-a")), nil, "is being deleted"},
		"reinstall, installed since":              {reinstall, machine("worker-01", "worker-01-a"), machine("worker-01", "worker-01-b"), second(phaseReady, diskWritten), "current installation changed"},
		"reinstall, one that may have written it": {reinstall, machine("worker-01", "worker-01-a"), machine("worker-01", "worker-01-a"), second(phaseFailed, diskMayHaveChanged), "current installation changed"},
	} {
		t.Run(name, func(t *testing.T) {
			objects := []client.Object{test.before, image("debian-13", imageAvailable, true)}
			if test.args[0] == "reinstall" {
				objects = append(objects, first())
			}
			w := newAPIWorld(t, objects...)
			var again *fleetv1.Machine
			w.machineAgain = func() *fleetv1.Machine { return again }
			stdin := &answering{Reader: strings.NewReader("worker-01\n"), during: func() {
				again = test.after
				w.replaced = true
				if test.also != nil {
					if err := w.client.Create(context.Background(), test.also); err != nil {
						t.Fatal(err)
					}
				}
				w.creates = 0
			}}
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), test.args, stdin, &stdout, &stderr)
			if test.want == "" {
				if code != 0 || w.creates != 1 {
					t.Fatalf("%v = %d %q, creates %d", test.args, code, stderr.String(), w.creates)
				}
				return
			}
			if _, refusal, _ := strings.Cut(stderr.String(), "to continue: "); code != exitError || w.creates != 0 || stdout.Len() != 0 || !strings.Contains(refusal, test.want) || !strings.Contains(refusal, "Nothing was sent") {
				t.Fatalf("%v = %d %q, creates %d", test.args, code, stderr.String(), w.creates)
			}
		})
	}
}

// --replace-workload is sent also when the Machine shows no workload.
func TestReplaceWorkloadIsAlwaysSent(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	if code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replace-workload", "--yes"); code != 0 {
		t.Fatalf("install = %d %q", code, stderr)
	}
	if items := w.installations(); len(items) != 1 || !replacesWorkload(&items[0]) {
		t.Fatalf("installations = %+v", items)
	}
}

// The commands printed after a lost answer, after a failure and by reinstall
// keep the intent to replace the workload, so they run with --yes.
func TestReplaceWorkloadInPrintedCommands(t *testing.T) {
	newWorld := func(objects ...client.Object) *apiWorld {
		return newAPIWorld(t, append(objects, adopted(machine("worker-01", ""), staging.ReasonAdopted), image("debian-12", imageAvailable, true))...)
	}
	proceeds := func(w *apiWorld, stderr string) {
		t.Helper()
		args := append(printedCommand(t, stderr), "--yes")
		before := w.creates
		if code, _, stderr := execute(args...); !slices.Contains(args, "--replace-workload") || code != 0 || w.creates != before+1 {
			t.Fatalf("%v = %d %q, creates %d", args, code, stderr, w.creates-before)
		}
	}

	w := newWorld()
	w.createErr = errors.New("connection reset by peer")
	code, _, stderr := executeWith(context.Background(), "worker-01\n", "install", "worker-01", "--image", "debian-12", "--no-ssh-key")
	if code != exitNotProven {
		t.Fatalf("lost install = %d %q", code, stderr)
	}
	w.createErr = nil
	proceeds(w, strings.Replace(stderr, "Or run again, which finds it: ", "", 1))

	for disk, want := range map[string]string{
		diskUnchanged:      "already runs a workload that Fleet did not install",
		diskMayHaveChanged: "already ran a workload that Fleet did not install",
	} {
		w = newWorld(failed(installation("worker-01-x", "worker-01", noPredecessor, "debian-12", phaseFailed, disk, t0), "StepFailed", "Synthetic."))
		code, stdout, _ := execute("installations", "describe", "worker-01-x")
		if code != 0 || !strings.Contains(stdout, want) {
			t.Fatalf("describe = %d %q", code, stdout)
		}
		proceeds(w, stdout)
	}

	for _, args := range [][]string{
		{"reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key"},
		{"reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes"},
	} {
		w = newWorld()
		code, _, stderr = execute(args...)
		if code != exitError || !strings.Contains(stderr, "already runs a workload that Fleet did not install") || w.creates != 0 {
			t.Fatalf("%v = %d %q", args, code, stderr)
		}
		proceeds(w, stderr)
	}
}

// The Machine keeps the reason Adopted after an install, which then points to
// reinstall and speaks of no workload.
func TestAdoptedMachineOnceInstalled(t *testing.T) {
	first := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	for _, current := range []string{"worker-01-a", ""} {
		w := newAPIWorld(t, adopted(machine("worker-01", current), staging.ReasonAdopted), image("debian-13", imageAvailable, true), first)
		code, _, stderr := execute("install", "worker-01", "--image", "debian-13", "--no-ssh-key", "--replace-workload", "--yes")
		if code != exitError || !strings.Contains(stderr, "--replaces worker-01-a") || strings.Contains(stderr, "workload") || w.creates != 0 {
			t.Fatalf("install = %d %q", code, stderr)
		}
	}
	w := newAPIWorld(t, adopted(machine("worker-01", "worker-01-a"), staging.ReasonAdopted), image("debian-13", imageAvailable, true), first)
	code, _, stderr := execute("reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key", "--replaces", "worker-01-a", "--yes")
	if code != 0 || strings.Contains(stderr, "workload") || w.creates != 1 {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

func TestInstallDeclined(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	code, _, stderr := executeWith(context.Background(), "worker-02\n", "install", "worker-01", "--image", "debian-12", "--no-ssh-key")
	if code != exitDeclined || !strings.Contains(stderr, "Nothing was sent") || w.creates != 0 {
		t.Fatalf("install = %d %q, creates %d", code, stderr, w.creates)
	}
}

// Without a terminal, --yes is required, and nothing is read or sent.
func TestInstallNeedsYesWithoutATerminal(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true))
	stub(t, &isTerminal, func(any) bool { return false })
	for _, args := range [][]string{
		{"install", "worker-01", "--image", "debian-12", "--no-ssh-key"},
		{"reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a"},
	} {
		code, _, stderr := execute(args...)
		if code != exitUsage || !strings.Contains(stderr, "--yes") {
			t.Fatalf("%v = %d %q", args, code, stderr)
		}
	}
	if w.creates != 0 || len(w.installations()) != 0 {
		t.Fatal("a request was sent")
	}
}

func TestInstallUsage(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true))
	key := keyFile(t)
	empty := filepath.Join(t.TempDir(), "empty.pub")
	if err := os.WriteFile(empty, []byte("# no key here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args   []string
		stderr string
	}{
		{[]string{"install", "worker-01", "--no-ssh-key", "--yes"}, "--image is required"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--yes"}, "choose how to log in"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--ssh-key", key, "--yes"}, "cannot both be given"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--timeout", "5m", "--yes"}, "--timeout needs --wait"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--name", "Not_Valid", "--yes"}, "is not a valid name"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--ssh-key", "/nonexistent", "--yes"}, "--ssh-key: open /nonexistent"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--ssh-key", empty, "--yes"}, "holds no key"},
		{[]string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "-o", "wide"}, "--output must be"},
		{[]string{"install", "--image", "debian-12"}, "accepts 1 arg"},
	} {
		if code, _, stderr := execute(tc.args...); code != exitUsage || !strings.Contains(stderr, tc.stderr) {
			t.Errorf("%v = %d %q, want %q", tc.args, code, stderr, tc.stderr)
		}
	}
	if w.creates != 0 || w.dryRuns != 0 {
		t.Fatal("a request was sent")
	}
}

// The checks refuse a request that would certainly fail, before anything is
// written.
func TestInstallRefusesBeforeWriting(t *testing.T) {
	cases := []struct {
		name    string
		objects []client.Object
		args    []string
		stderr  string
	}{
		{"machine missing", []client.Object{image("debian-12", imageAvailable, true)},
			[]string{"install", "worker-01"}, `Machine "worker-01" does not exist`},
		{"already installed", []client.Object{machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)},
			[]string{"install", "worker-01"}, "datumctl metal reinstall worker-01 --image debian-12 --no-ssh-key --replaces worker-01-a"},
		{"ready but not yet current", []client.Object{machine("worker-01", ""), image("debian-12", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)},
			[]string{"install", "worker-01"}, "already has an OS installed by worker-01-a"},
		{"unfinished", []client.Object{machine("worker-01", ""), image("debian-12", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-11", "Installing", "", t0)},
			[]string{"install", "worker-01"}, "installations wait worker-01-a"},
		{"not yet seen", []client.Object{machine("worker-01", ""), image("debian-12", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-11", "", "", t0)},
			[]string{"install", "worker-01"}, "has not finished"},
		{"withdrawn image", []client.Object{machine("worker-01", ""), image("debian-11", imageWithdrawn, true)},
			[]string{"install", "worker-01", "--image", "debian-11"}, "withdrawn"},
		{"unpublished image", []client.Object{machine("worker-01", ""), image("debian-11", "", true)},
			[]string{"install", "worker-01", "--image", "debian-11"}, "not finished publishing"},
		{"image missing", []client.Object{machine("worker-01", "")},
			[]string{"install", "worker-01"}, "not published to this project"},
		{"keys for an image without a login", []client.Object{machine("worker-01", ""), image("talos-1-9", imageAvailable, false)},
			[]string{"install", "worker-01", "--image", "talos-1-9", "--ssh-key", "KEY"}, "takes no SSH keys"},
		{"no current to replace", []client.Object{machine("worker-01", ""), image("debian-12", imageAvailable, true)},
			[]string{"reinstall", "worker-01", "--replaces", "worker-01-a"}, "datumctl metal install worker-01 --image debian-12 --no-ssh-key"},
		{"replaces another", []client.Object{machine("worker-01", "worker-01-b"), image("debian-12", imageAvailable, true), installation("worker-01-b", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)},
			[]string{"reinstall", "worker-01", "--replaces", "worker-01-a"}, "runs worker-01-b, not worker-01-a"},
		{"reinstall while unfinished", []client.Object{machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0), installation("worker-01-b", "worker-01", "worker-01-a", "debian-11", "Pending", "", t0.Add(time.Hour))},
			[]string{"reinstall", "worker-01", "--replaces", "worker-01-a"}, "installations wait worker-01-b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newAPIWorld(t, tc.objects...)
			args := slices.Clone(tc.args)
			if !slices.Contains(args, "--image") {
				args = append(args, "--image", "debian-12")
			}
			if i := slices.Index(args, "KEY"); i >= 0 {
				args[i] = keyFile(t)
			} else {
				args = append(args, "--no-ssh-key")
			}
			code, stdout, stderr := execute(append(args, "--yes")...)
			if code != exitError || !strings.Contains(stderr, tc.stderr) || stdout != "" {
				t.Fatalf("%v = %d %q %q", args, code, stdout, stderr)
			}
			if w.creates != 0 || w.dryRuns != 0 {
				t.Fatalf("creates %d, dry runs %d", w.creates, w.dryRuns)
			}
		})
	}
}

// An Installation recorded for an earlier Machine of the same name does not
// count, so the new Machine can be installed.
func TestInstallIgnoresAnEarlierMachine(t *testing.T) {
	earlier := installation("worker-01-old", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	earlier.Status.MachineUID = "00000000-0000-4000-8000-0000000000aa"
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true), earlier)
	if code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"); code != 0 {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	if len(w.installations()) != 2 {
		t.Fatal("no Installation was created")
	}
}

// Running the same command twice finds the first request.
func TestInstallTwiceFindsTheRequest(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	args := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"}
	if code, _, stderr := execute(args...); code != 0 {
		t.Fatalf("first = %d %q", code, stderr)
	}
	code, stdout, stderr := execute(args...)
	if code != 0 || !strings.Contains(stdout, "already exists: not yet seen by the service") {
		t.Fatalf("second = %d %q %q", code, stdout, stderr)
	}
	if len(w.installations()) != 1 || w.creates != 1 {
		t.Fatalf("installations %d, creates %d", len(w.installations()), w.creates)
	}

	// After it succeeded, the rerun exits 0 rather than pointing to
	// reinstall.
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	done := installation(name, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	var stored fleetv1.Installation
	if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &stored); err != nil {
		t.Fatal(err)
	}
	stored.Status = done.Status
	if err := w.client.Update(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	var m fleetv1.Machine
	if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "worker-01"}, &m); err != nil {
		t.Fatal(err)
	}
	m.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	if err := w.client.Update(context.Background(), &m); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = execute(args...)
	if code != 0 || !strings.Contains(stdout, "already exists and is ready") || w.creates != 1 {
		t.Fatalf("third = %d %q %q", code, stdout, stderr)
	}

}

func TestInstallNameConflict(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true), installation("taken", "worker-02", noPredecessor, "debian-12", phaseReady, diskWritten, t0))
	code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "--name", "taken")
	if code != exitError || !strings.Contains(stderr, "already exists with another request") || w.creates != 0 {
		t.Fatalf("install = %d %q", code, stderr)
	}
}

// A lost answer exits 3 and names the request; a rerun finds it.
func TestInstallLostAnswer(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.createErr, w.createStores = apierrors.NewTimeoutError("synthetic timeout", 0), true
	args := []string{"install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"}
	code, stdout, stderr := execute(args...)
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	if code != exitNotProven || stdout != "" || !strings.Contains(stderr, "may exist") || !strings.Contains(stderr, "--name "+name) {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	w.createErr = nil
	code, stdout, _ = execute(args...)
	if code != 0 || !strings.Contains(stdout, "already exists") || len(w.installations()) != 1 {
		t.Fatalf("rerun = %d %q, %d installations", code, stdout, len(w.installations()))
	}

	// A clear refusal is exit 1, and a connection error is lost.
	for err, want := range map[error]int{
		apierrors.NewForbidden(fleetv1.GroupVersion.WithResource("installations").GroupResource(), "x", errors.New("denied")): exitError,
		errors.New("connection reset by peer"):              exitNotProven,
		apierrors.NewInternalError(errors.New("synthetic")): exitNotProven,
		context.Canceled: exitNotProven,
	} {
		w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
		w.createErr = err
		if code, _, stderr := execute(args...); code != want {
			t.Errorf("create error %v: exit %d, want %d: %s", err, code, want, stderr)
		}
	}
}

// An API older than the SSH key field: strict checking refuses keys in the dry
// run, before the prompt, and nothing is created.
func TestInstallSSHKeysRefusedByAnOlderAPI(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "install", "worker-01", "--image", "debian-12", "--ssh-key", keyFile(t))
	if code != exitError || stdout != "" || !strings.Contains(stderr, "does not accept SSH keys yet") || strings.Contains(stderr, "Type the Machine name") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	if w.creates != 0 || w.dryRuns != 1 || len(w.installations()) != 0 {
		t.Fatalf("creates %d, dry runs %d", w.creates, w.dryRuns)
	}
	if strings.Contains(stderr, "ssh-ed25519") {
		t.Fatal("the key was printed")
	}
}

// An API that drops the keys instead of refusing them is caught by the
// keys missing from the dry run's answer.
func TestInstallSSHKeysDroppedInTheDryRun(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.ignoreStrict = true
	code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", keyFile(t), "--yes")
	if code != exitError || !strings.Contains(stderr, "drops them") || w.creates != 0 {
		t.Fatalf("install = %d %q, creates %d", code, stderr, w.creates)
	}
}

// A dry run that stored the request is reported, and never confirmed.
func TestInstallDryRunNotHonored(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.keysAccepted, w.ignoreDryRun = true, true
	code, _, stderr := executeWith(context.Background(), "worker-01\n", "install", "worker-01", "--image", "debian-12", "--ssh-key", keyFile(t))
	if code != exitNotProven || !strings.Contains(stderr, "should have stored nothing") || strings.Contains(stderr, "Type the Machine name") || w.creates != 0 {
		t.Fatalf("install = %d %q", code, stderr)
	}
}

func TestInstallSSHKeysOnceAccepted(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.keysAccepted = true
	key := keyFile(t)
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--yes")
	if code != 0 || !strings.Contains(stderr, "1 SSH key, for user debian") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	items := w.installations()
	if len(items) != 1 || len(items[0].Spec.SSHAuthorizedKeys) != 1 || !strings.HasPrefix(items[0].Spec.SSHAuthorizedKeys[0], "ssh-ed25519 ") {
		t.Fatalf("installations = %+v", items)
	}
	if ref := items[0].Spec.BootstrapConfigRef; ref == nil || ref.Name != fleetv1.SSHKeysBootstrapName {
		t.Fatalf("bootstrapConfigRef = %+v, want %s", ref, fleetv1.SSHKeysBootstrapName)
	}

	// The same command again finds the same request, fixed name and all.
	if code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--yes"); code != 0 || !strings.Contains(stdout, "already exists") || w.creates != 1 {
		t.Fatalf("rerun = %d %q %q, creates %d", code, stdout, stderr, w.creates)
	}
	// Another key is another request: a conflict that names the keys, and
	// not the fixed name as bootstrap data.
	if code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", keyFile(t), "--yes"); code != exitError || !strings.Contains(stderr, "1 SSH key") || strings.Contains(stderr, "bootstrap data") || w.creates != 1 {
		t.Fatalf("other key = %d %q, creates %d", code, stderr, w.creates)
	}

	// Keys dropped by the real create are reported as created other than
	// confirmed.
	w = newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.keysAccepted, w.dropKeysOnCreate = true, true
	code, stdout, stderr = execute("install", "worker-01", "--image", "debian-12", "--ssh-key", keyFile(t), "--yes", "-o", "json")
	var created fleetv1.Installation
	if code != exitNotProven || !strings.Contains(stderr, "WITHOUT the SSH keys") || !strings.Contains(stderr, "before it writes the disk") || json.Unmarshal([]byte(stdout), &created) != nil || created.Name == "" {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
}

func TestInstallRefusesAPrivateKey(t *testing.T) {
	newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	path := filepath.Join(t.TempDir(), "id_ed25519")
	secret := "-----BEGIN OPENSSH PRIVATE KEY-----\nc3ludGhldGlj\n-----END OPENSSH PRIVATE KEY-----\n"
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--ssh-key", path, "--yes")
	if code != exitUsage || !strings.Contains(stderr, "holds a private key") || strings.Contains(stdout+stderr, "c3ludGhldGlj") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
}

// An image that takes no keys needs no key decision, and --no-ssh-key
// changes nothing.
func TestInstallImageWithoutLogin(t *testing.T) {
	for _, extra := range [][]string{nil, {"--no-ssh-key"}} {
		newAPIWorld(t, machine("worker-01", ""), image("talos-1-9", imageAvailable, false))
		code, _, stderr := execute(append([]string{"install", "worker-01", "--image", "talos-1-9", "--yes"}, extra...)...)
		if code != 0 || !strings.Contains(stderr, "this image takes no SSH keys") {
			t.Fatalf("install %v = %d %q", extra, code, stderr)
		}
	}
}

// With -o json, stdout holds only the Installation; the plan and the
// follow-up go to stderr.
func TestInstallJSONOutput(t *testing.T) {
	newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "install", "worker-01", "--image", "debian-12", "--no-ssh-key", "-o", "json")
	var created fleetv1.Installation
	if code != 0 || json.Unmarshal([]byte(stdout), &created) != nil {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
	if created.Kind != "Installation" || created.APIVersion != "metal.datumapis.com/v1alpha1" || created.Spec.MachineRef.Name != "worker-01" {
		t.Fatalf("created = %+v", created)
	}
	if !strings.Contains(stderr, "Install an OS on Machine") || strings.Contains(stdout, "Install an OS") || strings.Contains(stdout, "Follow it") {
		t.Fatalf("stdout %q, stderr %q", stdout, stderr)
	}

	// A refusal before writing leaves stdout empty.
	code, stdout, _ = execute("install", "worker-01", "--image", "nonexistent", "--no-ssh-key", "--yes", "-o", "json")
	if code != exitError || stdout != "" {
		t.Fatalf("refusal = %d %q", code, stdout)
	}
}

func TestReinstall(t *testing.T) {
	current := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	w := newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true), image("debian-13", imageAvailable, true), current)
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key")
	if code != 0 {
		t.Fatalf("reinstall = %d %q %q", code, stdout, stderr)
	}
	name := derivedName(machine("worker-01", ""), "worker-01-a", "debian-13")
	for _, want := range []string{"Reinstall Machine worker-01", "Current:", "worker-01-a, debian-12, installed 2026-11-02 14:00 UTC", name + ", replaces worker-01-a", "including the current OS and its data"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	var created fleetv1.Installation
	if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &created); err != nil {
		t.Fatal(err)
	}
	if created.Spec.ExpectedPredecessor != (fleetv1.InstallationPredecessor{Type: "Installation", Name: "worker-01-a"}) {
		t.Fatalf("predecessor = %+v", created.Spec.ExpectedPredecessor)
	}
}

// A rerun of a reinstall at a terminal, after it finished, reports it
// rather than planning to replace it; a first install never counts.
func TestReinstallRerunAfterItFinished(t *testing.T) {
	m := machine("worker-01", "")
	name := derivedName(m, "worker-01-a", "debian-13")
	m.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	w := newAPIWorld(t, m, image("debian-13", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation(name, "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)))
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key")
	if code != 0 || !strings.Contains(stderr, "Nothing was reinstalled") || !strings.Contains(stderr, "--replaces "+name) || strings.Contains(stderr, "Type the Machine name") || w.creates != 0 {
		t.Fatalf("reinstall = %d %q %q", code, stdout, stderr)
	}

	// The first install is not a reinstall: reinstalling the same image
	// plans a real reinstall.
	first := derivedName(m, noPredecessor, "debian-12")
	m = machine("worker-01", first)
	w = newAPIWorld(t, m, image("debian-12", imageAvailable, true), installation(first, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0))
	code, _, stderr = executeWith(context.Background(), "worker-01\n", "reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key")
	if code != 0 || strings.Contains(stderr, "Nothing was reinstalled") || w.creates != 1 {
		t.Fatalf("reinstall after install = %d %q", code, stderr)
	}
}

// At a terminal, a reinstall with other SSH keys over the result of the same
// command plans a new one that replaces it. A rerun with the same keys finds
// its own request, before and after it finished, and --yes still refuses.
func TestReinstallWithOtherSSHKeys(t *testing.T) {
	oldKey, newKey := keyFile(t), keyFile(t)
	oldKeys, err := readKeys([]string{oldKey})
	if err != nil {
		t.Fatal(err)
	}
	reinstall := func(flags ...string) []string {
		return append([]string{"reinstall", "worker-01", "--image", "debian-13"}, flags...)
	}
	for rotation, test := range map[string]struct {
		had      []string
		now, was []string
	}{
		"another key": {oldKeys, reinstall("--ssh-key", newKey), reinstall("--ssh-key", oldKey)},
		"a first key": {nil, reinstall("--ssh-key", newKey), reinstall("--no-ssh-key")},
		"no key":      {oldKeys, reinstall("--no-ssh-key"), reinstall("--ssh-key", oldKey)},
	} {
		t.Run(rotation, func(t *testing.T) {
			ran := derivedName(machine("worker-01", ""), "worker-01-a", "debian-13")
			first := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
			second := installation(ran, "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour))
			if second.Spec.SSHAuthorizedKeys = test.had; test.had != nil {
				second.Spec.BootstrapConfigRef = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}
			}
			w := newAPIWorld(t, machine("worker-01", ran), image("debian-13", imageAvailable, true), first, second)
			w.keysAccepted = true

			// The same keys find the request that ran.
			if code, _, stderr := executeWith(context.Background(), "worker-01\n", test.was...); code != 0 || w.creates != 0 || !strings.Contains(stderr, "Nothing was reinstalled") {
				t.Fatalf("%v = %d %q, creates %d", test.was, code, stderr, w.creates)
			}
			// Another comment is no other key, so it plans nothing.
			if test.had != nil {
				renamed := filepath.Join(t.TempDir(), "renamed.pub")
				if err := os.WriteFile(renamed, []byte(strings.Replace(test.had[0], "alice@", "bob@", 1)), 0o600); err != nil {
					t.Fatal(err)
				}
				if code, _, stderr := executeWith(context.Background(), "worker-01\n", reinstall("--ssh-key", renamed)...); code != exitError || w.creates != 0 || !strings.Contains(stderr, "Nothing was changed") {
					t.Fatalf("another comment = %d %q, creates %d", code, stderr, w.creates)
				}
			}
			// --yes does not say that the disk may go.
			if code, _, stderr := execute(append(slices.Clone(test.now), "--yes")...); code != exitUsage || w.creates != 0 || w.dryRuns != 0 || !strings.Contains(stderr, "--replaces "+ran) {
				t.Fatalf("with --yes = %d %q, creates %d", code, stderr, w.creates)
			}
			if code, _, stderr := executeWith(context.Background(), "no\n", test.now...); code != exitDeclined || w.creates != 0 || !strings.Contains(stderr, "with other SSH keys") {
				t.Fatalf("declined = %d %q, creates %d", code, stderr, w.creates)
			}
			code, _, stderr := executeWith(context.Background(), "worker-01\n", test.now...)
			if code != 0 || w.creates != 1 || !strings.Contains(stderr, "replaces "+ran) || !strings.Contains(stderr, "including the current OS and its data") {
				t.Fatalf("%v = %d %q, creates %d", test.now, code, stderr, w.creates)
			}
			key := client.ObjectKey{Namespace: testNamespace, Name: derivedName(machine("worker-01", ""), ran, "debian-13")}
			made := &fleetv1.Installation{}
			if err := w.client.Get(context.Background(), key, made); err != nil {
				t.Fatal(err)
			}
			if predecessorOf(made) != ran || slices.Equal(made.Spec.SSHAuthorizedKeys, test.had) {
				t.Fatalf("made %+v", made.Spec)
			}

			// A rerun finds it while it waits.
			if code, stdout, stderr := execute(test.now...); code != 0 || w.creates != 1 || !strings.Contains(stdout, made.Name+" already exists") {
				t.Fatalf("rerun = %d %q %q, creates %d", code, stdout, stderr, w.creates)
			}
			// And once it finished.
			made.Status = installation("", "worker-01", ran, "debian-13", phaseReady, diskWritten, t0.Add(2*time.Hour)).Status
			if err := w.client.Update(context.Background(), made); err != nil {
				t.Fatal(err)
			}
			m := &fleetv1.Machine{}
			if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "worker-01"}, m); err != nil {
				t.Fatal(err)
			}
			m.Status.CurrentInstallationRef.Name = made.Name
			if err := w.client.Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if code, _, stderr := executeWith(context.Background(), "worker-01\n", test.now...); code != 0 || w.creates != 1 || !strings.Contains(stderr, "Nothing was reinstalled") {
				t.Fatalf("rerun after it finished = %d %q, creates %d", code, stderr, w.creates)
			}
		})
	}
}

// reinstall --yes with neither --replaces nor --name refuses, whatever image
// it names, and says which flag to add. With that flag it proceeds. When the
// Machine already runs this request's result, it does not offer the flag.
func TestReinstallYesWithoutReplaces(t *testing.T) {
	first := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	name := derivedName(machine("worker-01", ""), "worker-01-a", "debian-13")
	second := installation(name, "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour))
	for _, tc := range []struct {
		name, current, image string
		installations        []client.Object
	}{
		{"first run", "worker-01-a", "debian-13", []client.Object{first}},
		{"rerun with another image", name, "debian-14", []client.Object{first, second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAPIWorld(t, append([]client.Object{machine("worker-01", tc.current), image(tc.image, imageAvailable, true)}, tc.installations...)...)
			stub(t, &isTerminal, func(any) bool { return false })
			args := []string{"reinstall", "worker-01", "--image", tc.image, "--no-ssh-key", "--yes"}
			code, stdout, stderr := execute(args...)
			_, add, found := strings.Cut(strings.TrimSpace(stderr), "add: ")
			if code != exitUsage || stdout != "" || !strings.Contains(stderr, "Machine worker-01 runs "+tc.current+", which may be the result of an earlier run.") || !strings.Contains(stderr, "Only if you mean to erase "+tc.current) || !strings.Contains(stderr, "Nothing was sent") || !found || w.creates != 0 || w.dryRuns != 0 {
				t.Fatalf("reinstall = %d %q %q, creates %d", code, stdout, stderr, w.creates)
			}

			// What the refusal says to add makes the same command work, once.
			args = append(args, strings.Fields(add)...)
			for range 2 {
				if code, stdout, stderr := execute(args...); code != 0 || w.creates != 1 {
					t.Fatalf("%v = %d %q %q, creates %d", args, code, stdout, stderr, w.creates)
				}
			}
			created := &fleetv1.Installation{}
			if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: derivedName(machine("worker-01", ""), tc.current, tc.image)}, created); err != nil {
				t.Fatal(err)
			}
			if predecessorOf(created) != tc.current {
				t.Fatalf("predecessor = %+v", created.Spec.ExpectedPredecessor)
			}
		})
	}
}

// A rerun of the same reinstall --yes, after it finished, says that the
// Machine runs its result, and that --replaces would erase the disk again.
func TestReinstallYesRerunNamesItsResult(t *testing.T) {
	name := derivedName(machine("worker-01", ""), "worker-01-a", "debian-13")
	w := newAPIWorld(t, machine("worker-01", name), image("debian-13", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation(name, "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)))
	stub(t, &isTerminal, func(any) bool { return false })
	code, stdout, stderr := execute("reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key", "--yes")
	if code != exitUsage || stdout != "" || !strings.Contains(stderr, "runs "+name+", which is already the result of this request. Nothing was sent.") ||
		!strings.Contains(stderr, "--replaces "+name+" would erase the disk again") || strings.Contains(stderr, "add: ") || w.creates != 0 || w.dryRuns != 0 {
		t.Fatalf("rerun = %d %q %q, creates %d", code, stdout, stderr, w.creates)
	}
}

// A fixed --name is enough with --yes: it replaces the current installation,
// and a rerun after that finished creates nothing, whatever image it names.
func TestReinstallYesWithName(t *testing.T) {
	first := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	args := []string{"reinstall", "worker-01", "--no-ssh-key", "--yes", "--name", "worker-01-os-2", "--image"}
	w := newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-13", imageAvailable, true), first)
	stub(t, &isTerminal, func(any) bool { return false })
	if code, _, stderr := execute(append(args, "debian-13")...); code != 0 || w.creates != 1 || !strings.Contains(stderr, "worker-01-os-2, replaces worker-01-a") {
		t.Fatalf("reinstall = %d %q, creates %d", code, stderr, w.creates)
	}

	w = newAPIWorld(t, machine("worker-01", "worker-01-os-2"), image("debian-13", imageAvailable, true), image("debian-14", imageAvailable, true), first,
		installation("worker-01-os-2", "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)))
	stub(t, &isTerminal, func(any) bool { return false })
	if code, _, stderr := execute(append(args, "debian-13")...); code != 0 || w.creates != 0 {
		t.Fatalf("rerun = %d %q, creates %d", code, stderr, w.creates)
	}
	if code, _, stderr := execute(append(args, "debian-14")...); code != exitError || !strings.Contains(stderr, "another request") || w.creates != 0 {
		t.Fatalf("rerun with another image = %d %q, creates %d", code, stderr, w.creates)
	}
}

// Two reinstalls of one predecessor: the service runs one and refuses the
// other. The loser's wait exits 1 and points at the new current
// installation; the CLI does not retry.
func TestReinstallPredecessorConflict(t *testing.T) {
	m := machine("worker-01", "worker-01-b")
	loser := overtakenByInstall(installation("worker-01-c", "worker-01", "worker-01-a", "debian-12", phaseFailed, diskUnchanged, t0.Add(time.Hour)))
	loser.Status.CompletedAt = nil
	w := newAPIWorld(t, m, image("debian-12", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation("worker-01-b", "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)),
		loser)
	code, stdout, stderr := execute("installations", "wait", "worker-01-c")
	if code != exitError || !strings.Contains(stderr, "OvertakenByInstall") || strings.Contains(stderr, "try again") || !strings.Contains(stderr, "The disk was not written.") ||
		!strings.Contains(stderr, "The Machine now runs worker-01-b") || !strings.Contains(stderr, "reinstall worker-01 --image debian-12 --no-ssh-key --replaces worker-01-b --project project-a") ||
		!strings.Contains(stdout, "failed") {
		t.Fatalf("wait = %d %q %q", code, stdout, stderr)
	}
	if w.creates != 0 {
		t.Fatal("wait wrote")
	}

	// A script whose --replaces names the old one is refused before
	// writing, with the current one named.
	code, _, stderr = execute("reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes")
	if code != exitError || !strings.Contains(stderr, "runs worker-01-b, not worker-01-a") || w.creates != 0 {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

func TestWaitExitCodes(t *testing.T) {
	pending := func(name string) *fleetv1.Installation {
		i := installation(name, "worker-01", noPredecessor, "debian-12", "Pending", "", t0)
		i.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Delayed", Message: "Datum couldn't start the install yet. It keeps trying."}}
		return i
	}
	t.Run("ready", func(t *testing.T) {
		w := newAPIWorld(t, machine("worker-01", ""), pending("i"))
		w.onGet["i"] = func(read int, i *fleetv1.Installation) {
			if read >= 3 {
				done := installation("i", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
				i.Status = done.Status
			}
		}
		code, stdout, stderr := execute("installations", "wait", "i")
		if code != 0 || !strings.Contains(stderr, "Waiting: Datum couldn't start the install yet.") || !strings.Contains(stdout, "Ready: installed debian-12-amd64, "+testDigest) || !strings.Contains(stdout, "No login") || strings.Contains(stdout, "ssh-keygen") {
			t.Fatalf("wait = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("ready with login", func(t *testing.T) {
		done := installation("i", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
		done.Status.Login = &fleetv1.InstallationLogin{User: "debian", Address: "192.0.2.10"}
		newAPIWorld(t, machine("worker-01", "i"), done)
		code, stdout, stderr := execute("installations", "wait", "i")
		want := "Log in with: ssh debian@192.0.2.10\nThe install made a new SSH host key. If ssh says it changed, run: ssh-keygen -R 192.0.2.10\n"
		if code != 0 || !strings.HasSuffix(stdout, want) {
			t.Fatalf("wait = %d %q %q", code, stdout, stderr)
		}
		if strings.Contains(stdout, "StrictHostKeyChecking") || strings.Contains(stdout, "UserKnownHostsFile") {
			t.Fatalf("wait suggests turning off host key checks: %q", stdout)
		}
	})
	t.Run("failed", func(t *testing.T) {
		newAPIWorld(t, machine("worker-01", ""), failed(installation("i", "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Fleet could not finish the installation."))
		if code, _, stderr := execute("installations", "wait", "i"); code != exitError || !strings.Contains(stderr, "StepFailed") {
			t.Fatalf("wait = %d %q", code, stderr)
		}
	})
	t.Run("missing", func(t *testing.T) {
		newAPIWorld(t, machine("worker-01", ""))
		if code, _, stderr := execute("installations", "wait", "i"); code != exitError || !strings.Contains(stderr, "does not exist") {
			t.Fatalf("wait = %d %q", code, stderr)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		newAPIWorld(t, machine("worker-01", ""), pending("i"))
		code, stdout, stderr := execute("installations", "wait", "i", "--timeout", "30ms", "-o", "json")
		var last fleetv1.Installation
		if code != exitNotProven || !strings.Contains(stderr, "continues") || json.Unmarshal([]byte(stdout), &last) != nil || last.Status.Phase != "Pending" {
			t.Fatalf("wait = %d %q %q", code, stdout, stderr)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		w := newAPIWorld(t, machine("worker-01", ""), pending("i"))
		w.onGet["i"] = func(read int, _ *fleetv1.Installation) {
			if read >= 2 {
				w.missing["i"] = true
			}
		}
		if code, _, stderr := execute("installations", "wait", "i"); code != exitNotProven || !strings.Contains(stderr, "outcome is unknown") {
			t.Fatalf("wait = %d %q", code, stderr)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		newAPIWorld(t, machine("worker-01", ""), pending("i"))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if code, _, stderr := executeWith(ctx, "", "installations", "wait", "i"); code != exitInterrupted || !strings.Contains(stderr, "continues") {
			t.Fatalf("wait = %d %q", code, stderr)
		}
	})
	t.Run("install --wait", func(t *testing.T) {
		w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
		name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
		w.onGet[name] = func(read int, i *fleetv1.Installation) {
			if read >= 2 {
				i.Status = failed(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, diskMayHaveChanged, t0), "DeadlineExceeded", "The installation did not finish in the time allowed.").Status
			}
		}
		code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "--wait", "-o", "json")
		var last fleetv1.Installation
		if code != exitError || json.Unmarshal([]byte(stdout), &last) != nil || last.Status.Phase != phaseFailed || !strings.Contains(stderr, "Reinstall before using the Machine.") {
			t.Fatalf("install --wait = %d %q %q", code, stdout, stderr)
		}
	})
}

// Failure guidance follows what is known about the disk.
func TestFailureGuidance(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	cases := []struct {
		name, disk, reason string
		current            string
		want, notWant      []string
	}{
		{"unchanged", diskUnchanged, "StepFailed", "", []string{"The disk was not written.", "To try again", "install worker-01 --image debian-12 --no-ssh-key --name " + name + "-2"}, []string{"Reinstall before"}},
		{"may have changed", diskMayHaveChanged, "StepFailed", "", []string{"The disk may have been written", "Reinstall before using the Machine.", "has no current installation", "--name " + name + "-2"}, []string{"The disk was not written."}},
		{"no outcome, from an older manager", "", "StepFailed", "", []string{"Synthetic sentence.", "The disk may have been written", "recorded no outcome"}, []string{"datumctl metal", "try again"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newAPIWorld(t, machine("worker-01", tc.current), failed(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, tc.disk, t0), tc.reason, "Synthetic sentence."))
			code, stdout, _ := execute("installations", "describe", name)
			if code != 0 {
				t.Fatalf("describe = %d %q", code, stdout)
			}
			for _, want := range tc.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("lacks %q:\n%s", want, stdout)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(stdout, notWant) {
					t.Errorf("has %q:\n%s", notWant, stdout)
				}
			}
		})
	}
}

// The outcome's next request, not its reason, decides what is suggested.
func TestFailureGuidanceFollowsTheOutcome(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	for next, test := range map[string]struct{ safety, disk, advice string }{
		fleetv1.InstallNextChooseImage:        {"AfterFix", diskUnchanged, "Choose another image."},
		fleetv1.InstallNextFixKeys:            {"AfterFix", diskUnchanged, "Fix the SSH keys, then install again."},
		fleetv1.InstallNextInstallWithoutKeys: {"AfterFix", diskUnchanged, "Install without SSH keys."},
		fleetv1.InstallNextNewMachine:         {"Unsafe", diskMayHaveChanged, "Create a new machine to install."},
		fleetv1.InstallNextContactSupport:     {"AfterFix", diskUnchanged, "Contact support."},
		fleetv1.InstallNextTryAgain:           {"AfterFix", diskUnchanged, "Install again under a new name."},
		"SomethingNewer":                      {"SomethingNewer", diskUnchanged, "Do something newer."},
	} {
		t.Run(next, func(t *testing.T) {
			newAPIWorld(t, machine("worker-01", ""), refused(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, test.disk, t0), "Synthetic", "Synthetic sentence.", test.safety, test.advice, next))
			code, stdout, _ := execute("installations", "describe", name)
			if code != 0 || !strings.Contains(stdout, "\n"+test.advice+"\n") || strings.Contains(stdout, "datumctl metal") || strings.Contains(stdout, "To try again") ||
				strings.Contains(stdout, "Reinstall before using the Machine.") != (test.disk == diskMayHaveChanged) {
				t.Fatalf("describe = %d:\n%s", code, stdout)
			}
		})
	}
}

// A failed install that a later install replaced no longer leaves the
// Machine's OS unknown, on describe or on a rerun of the same install. One
// that finished after the current install still does.
func TestFailureGuidanceAfterALaterInstall(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	earlier := failed(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, diskMayHaveChanged, t0), "StepFailed", "Synthetic sentence.")
	later := installation(name+"-2", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0.Add(time.Hour))
	t.Run("replaced since", func(t *testing.T) {
		newAPIWorld(t, machine("worker-01", later.Name), earlier.DeepCopyObject().(*fleetv1.Installation), later.DeepCopyObject().(*fleetv1.Installation), image("debian-12", imageAvailable, true))
		code, stdout, _ := execute("installations", "describe", name)
		if code != 0 || !strings.Contains(stdout, "but "+later.Name+" has installed over it since.") || strings.Contains(stdout, "Reinstall before") || !strings.Contains(stdout, "now runs "+later.Name+".") || strings.Contains(stdout, "datumctl metal") {
			t.Fatalf("describe = %d:\n%s", code, stdout)
		}
		code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
		if code != exitError || !strings.Contains(stderr, "has installed over it since.") || strings.Contains(stderr, "Reinstall before") || !strings.Contains(stderr, "now runs "+later.Name+".") || strings.Contains(stderr, "datumctl metal") {
			t.Fatalf("rerun = %d:\n%s", code, stderr)
		}
	})
	t.Run("failed after the current install", func(t *testing.T) {
		after := failed(installation(name+"-3", "worker-01", later.Name, "debian-12", phaseFailed, diskMayHaveChanged, t0.Add(2*time.Hour)), "StepFailed", "Synthetic sentence.")
		newAPIWorld(t, machine("worker-01", later.Name), earlier.DeepCopyObject().(*fleetv1.Installation), later.DeepCopyObject().(*fleetv1.Installation), after)
		code, stdout, _ := execute("installations", "describe", after.Name)
		if code != 0 || !strings.Contains(stdout, "Reinstall before using the Machine.") || strings.Contains(stdout, "installed over it since") {
			t.Fatalf("describe = %d:\n%s", code, stdout)
		}
	})
	t.Run("failed on an earlier Machine of the same name", func(t *testing.T) {
		old := earlier.DeepCopyObject().(*fleetv1.Installation)
		old.Status.MachineUID = "00000000-0000-0000-0000-0000000000aa"
		newAPIWorld(t, machine("worker-01", later.Name), old, later.DeepCopyObject().(*fleetv1.Installation))
		code, stdout, _ := execute("installations", "describe", name)
		if code != 0 || !strings.Contains(stdout, "Reinstall before using the Machine.") || strings.Contains(stdout, "installed over it since") {
			t.Fatalf("describe = %d:\n%s", code, stdout)
		}
	})
	t.Run("disk not written", func(t *testing.T) {
		unchanged := earlier.DeepCopyObject().(*fleetv1.Installation)
		unchanged.Status.Outcome = outcomeFor(phaseFailed, diskUnchanged)
		newAPIWorld(t, machine("worker-01", later.Name), unchanged, later.DeepCopyObject().(*fleetv1.Installation))
		code, stdout, _ := execute("installations", "describe", name)
		if code != 0 || !strings.Contains(stdout, "The disk was not written.") || strings.Contains(stdout, "installed over it since") ||
			!strings.Contains(stdout, "now runs "+later.Name+".") || strings.Contains(stdout, "try again") || strings.Contains(stdout, "datumctl metal") {
			t.Fatalf("describe = %d:\n%s", code, stdout)
		}

		// One with an unknown result ran after the later install.
		after := failed(installation(name+"-3", "worker-01", later.Name, "debian-12", phaseFailed, diskMayHaveChanged, t0.Add(2*time.Hour)), "StepFailed", "Synthetic sentence.")
		newAPIWorld(t, machine("worker-01", later.Name), unchanged, later.DeepCopyObject().(*fleetv1.Installation), after)
		code, stdout, _ = execute("installations", "describe", name)
		if code != 0 || !strings.Contains(stdout, after.Name+" may have written the disk") || strings.Contains(stdout, "try again") || !strings.Contains(stdout, "--replaces "+later.Name) {
			t.Fatalf("describe with an unknown result since = %d:\n%s", code, stdout)
		}
	})
	t.Run("the predecessor is still current", func(t *testing.T) {
		retry := failed(installation(name+"-3", "worker-01", later.Name, "debian-13", phaseFailed, diskUnchanged, t0.Add(2*time.Hour)), "StepFailed", "Synthetic sentence.")
		newAPIWorld(t, machine("worker-01", later.Name), later.DeepCopyObject().(*fleetv1.Installation), retry)
		code, stdout, _ := execute("installations", "describe", retry.Name)
		if code != 0 || !strings.Contains(stdout, "To try again, run:") || !strings.Contains(stdout, "--replaces "+later.Name) {
			t.Fatalf("describe = %d:\n%s", code, stdout)
		}
	})
}

func TestImages(t *testing.T) {
	provider := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "definition"}, Spec: fleetv1.MachineImageSpec{Definition: &fleetv1.ImageDefinition{Family: "debian"}}}
	newAPIWorld(t, image("debian-12", imageAvailable, true), image("debian-11", imageWithdrawn, true), image("talos-1-9", imageAvailable, false), image("pending", "", true), provider)
	code, stdout, stderr := execute("images", "list")
	if code != 0 {
		t.Fatalf("images list = %d %q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 5 || !strings.HasPrefix(lines[0], "NAME") || strings.Contains(stdout, "definition") {
		t.Fatalf("images list:\n%s", stdout)
	}
	for prefix, availability := range map[string]string{"debian-11": "Withdrawn", "debian-12": "Available", "pending": "Unknown", "talos-1-9": "Available"} {
		row := lines[slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix+" ") })]
		if !strings.HasSuffix(row, availability) {
			t.Errorf("row %q, want %s", row, availability)
		}
	}
	if row := lines[slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "talos") })]; !strings.Contains(row, " - ") {
		t.Errorf("talos row shows a login user: %q", row)
	}
	code, stdout, _ = execute("images", "get", "debian-11")
	if code != 0 || !strings.Contains(stdout, "Available:     Withdrawn") || !strings.Contains(stdout, testDigest) {
		t.Fatalf("images get = %d %q", code, stdout)
	}
	code, stdout, _ = execute("images", "list", "-o", "json")
	var list fleetv1.MachineImageList
	if code != 0 || json.Unmarshal([]byte(stdout), &list) != nil || list.Kind != "MachineImageList" || len(list.Items) != 4 {
		t.Fatalf("images list -o json = %d %q", code, stdout)
	}
}

func TestInstallationsListAndDescribe(t *testing.T) {
	m := machine("worker-01", "worker-01-a")
	stale := failed(installation("worker-01-b", "worker-01", "worker-01-a", "debian-13", phaseFailed, diskMayHaveChanged, t0.Add(time.Hour)), "StepFailed", "Fleet could not finish the installation.")
	ready := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	ready.Status.Login = &fleetv1.InstallationLogin{User: "debian", Address: "203.0.113.10"}
	other := installation("worker-02-a", "worker-02", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	newAPIWorld(t, m, machine("worker-02", "worker-02-a"), ready, stale, other)

	code, stdout, stderr := execute("installations", "list", "--machine", "worker-01")
	if code != 0 {
		t.Fatalf("list = %d %q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "worker-01-b") || !strings.HasSuffix(lines[2], "stale") || strings.Contains(stdout, "worker-02") {
		t.Fatalf("list:\n%s", stdout)
	}
	code, stdout, _ = execute("installations", "describe", "worker-01-a")
	for _, want := range []string{"current installation, but a later install may have written the disk", "Installed:     debian-12-amd64, " + testDigest, "Replaces:      nothing (a first install)", "ssh debian@203.0.113.10 (a later install may have written the disk"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("describe lacks %q:\n%s", want, stdout)
		}
	}
	if code != 0 {
		t.Fatalf("describe = %d", code)
	}
	if code, _, _ := execute("installations", "describe", "worker-01-a", "-o", "json"); code != exitUsage {
		t.Fatalf("describe -o json = %d", code)
	}
	code, stdout, _ = execute("installations", "get", "worker-01-a", "-o", "yaml")
	if code != 0 || !strings.Contains(stdout, "kind: Installation") {
		t.Fatalf("get -o yaml = %d %q", code, stdout)
	}
	if code, _, stderr := execute("installations", "list", "--machine", "worker-09"); code != exitError || !strings.Contains(stderr, "does not exist") {
		t.Fatalf("list missing machine = %d %q", code, stderr)
	}
	code, stdout, _ = execute("installations", "list", "--machine", "worker-02")
	if code != 0 || !strings.Contains(stdout, "worker-02-a") || !strings.HasSuffix(strings.TrimSpace(stdout), "yes") {
		t.Fatalf("list worker-02:\n%s", stdout)
	}
}

func TestDerivedName(t *testing.T) {
	m := machine("worker-01", "")
	if a, b := derivedName(m, noPredecessor, "debian-12"), derivedName(m, noPredecessor, "debian-12"); a != b || !strings.HasPrefix(a, "worker-01-") || len(a) != len("worker-01-")+8 {
		t.Fatalf("names %q %q", a, b)
	}
	if derivedName(m, noPredecessor, "debian-12") == derivedName(m, "worker-01-a", "debian-12") || derivedName(m, noPredecessor, "debian-12") == derivedName(m, noPredecessor, "debian-13") {
		t.Fatal("different requests share a name")
	}
	recreated := machine("worker-01", "")
	recreated.UID = "00000000-0000-4000-8000-0000000000bb"
	if derivedName(m, noPredecessor, "debian-12") == derivedName(recreated, noPredecessor, "debian-12") {
		t.Fatal("a recreated Machine gets the same name")
	}
	long := machine(strings.Repeat("a", 60)+"-b", "")
	if name := derivedName(long, noPredecessor, "debian-12"); len(name)+len("-99") > 63 {
		t.Fatalf("name %q is %d characters", name, len(name))
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"project-a": "project-a", "/tmp/a b": "'/tmp/a b'", "it's": `'it'\''s'`, "": "''"} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

// A wait follows one object: another created under the same name is the
// first one's deletion, never its result.
func TestWaitNoticesARecreatedInstallation(t *testing.T) {
	first := installation("i", "worker-01", noPredecessor, "debian-12", "Pending", "", t0)
	first.UID = "00000000-0000-4000-8000-0000000000c1"
	w := newAPIWorld(t, machine("worker-01", ""), first)
	w.onGet["i"] = func(read int, i *fleetv1.Installation) {
		if read >= 2 {
			other := installation("i", "worker-02", noPredecessor, "other-image", phaseReady, diskWritten, t0)
			other.UID = "00000000-0000-4000-8000-0000000000c2"
			*i = *other
		}
	}
	code, stdout, stderr := execute("installations", "wait", "i")
	if code != exitNotProven || !strings.Contains(stderr, "deleted while waiting") || strings.Contains(stdout, "Ready") {
		t.Fatalf("wait = %d %q %q", code, stdout, stderr)
	}
}

// install --wait follows the Installation it created: if that one is gone,
// the outcome is unknown, not a refusal.
func TestInstallWaitCreatedThenDeleted(t *testing.T) {
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.missing[derivedName(machine("worker-01", ""), noPredecessor, "debian-12")] = true
	code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "--wait")
	if code != exitNotProven || !strings.Contains(stderr, "outcome is unknown") {
		t.Fatalf("install --wait = %d %q", code, stderr)
	}
}

// A change of reason with the same message is reported.
func TestWaitReportsAChangeOfReason(t *testing.T) {
	pending := installation("i", "worker-01", noPredecessor, "debian-12", "Pending", "", t0)
	pending.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "A", Message: "Same sentence."}}
	w := newAPIWorld(t, machine("worker-01", ""), pending)
	w.onGet["i"] = func(read int, i *fleetv1.Installation) {
		if read >= 2 {
			i.Status.Conditions[0].Reason = "B"
		}
		if read >= 3 {
			i.Status = installation("i", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0).Status
		}
	}
	code, _, stderr := execute("installations", "wait", "i")
	if code != 0 || strings.Count(stderr, "Pending: Same sentence.") != 2 {
		t.Fatalf("wait = %d %q", code, stderr)
	}
}

// The guidance of a failed wait is printed even when the history cannot be
// read; the reason is said.
func TestWaitFailedWithoutHistory(t *testing.T) {
	newAPIWorld(t, machine("worker-01", ""), failed(installation("i", "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Synthetic."))
	scheme := runtime.NewScheme()
	_ = fleetv1.AddToScheme(scheme)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(failed(installation("i", "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Synthetic.")).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("synthetic list failure")
		},
	}).Build()
	stub(t, &newMetalClient, func(credentials) (client.Client, error) { return base, nil })
	code, _, stderr := execute("installations", "wait", "i")
	if code != exitError || !strings.Contains(stderr, "synthetic list failure") {
		t.Fatalf("wait = %d %q", code, stderr)
	}
}

// Someone else creates the same request between the lookup and the write:
// the CLI reports theirs.
func TestInstallCreateRace(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.createErr, w.createStores = apierrors.NewAlreadyExists(fleetv1.GroupVersion.WithResource("installations").GroupResource(), name), true
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
	if code != 0 || !strings.Contains(stdout, "already exists") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}

	// The same at the dry run.
	w = newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
	w.keysAccepted = true
	key := keyFile(t)
	keys, err := readKeys([]string{key})
	if err != nil {
		t.Fatal(err)
	}
	theirs := installation(name, "worker-01", noPredecessor, "debian-12", "", "", t0)
	theirs.Spec.SSHAuthorizedKeys = keys
	theirs.Spec.BootstrapConfigRef = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}
	w.client = fake.NewClientBuilder().WithScheme(w.client.Scheme()).WithObjects(machine("worker-01", ""), image("debian-12", imageAvailable, true)).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, theirs.DeepCopyObject().(*fleetv1.Installation)); err != nil {
				return err
			}
			return apierrors.NewAlreadyExists(fleetv1.GroupVersion.WithResource("installations").GroupResource(), name)
		},
	}).Build()
	code, stdout, stderr = execute("install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--yes")
	if code != 0 || !strings.Contains(stdout, "already exists") || strings.Contains(stderr, "should have stored nothing") {
		t.Fatalf("install with keys = %d %q %q", code, stdout, stderr)
	}
}

// A rerun that finds the same request failed exits 1 with its guidance.
func TestInstallRerunFindsAFailure(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true),
		failed(installation(name, "worker-01", noPredecessor, "debian-12", phaseFailed, diskUnchanged, t0), "StepFailed", "Fleet could not finish the installation."))
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
	if code != exitError || !strings.Contains(stdout, "already exists and failed") || !strings.Contains(stderr, "--name "+name+"-2") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
}

// A rerun finds the request before any other check, even when the image
// has since gone from the project.
func TestInstallRerunBeforeChecks(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	newAPIWorld(t, machine("worker-01", name), installation(name, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0))
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "-o", "json")
	var found fleetv1.Installation
	if code != 0 || json.Unmarshal([]byte(stdout), &found) != nil || found.Name != name {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
}

// A rerun of a request that is ready and current repeats its login hint.
func TestInstallRerunReadyShowsLogin(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	key := keyFile(t)
	install := []string{"install", "worker-01", "--image", "debian-12", "--ssh-key", key, "--yes"}
	for _, current := range []string{name, ""} {
		w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true))
		w.keysAccepted = true
		if code, _, stderr := execute(install...); code != 0 || w.creates != 1 {
			t.Fatalf("install = %d %q", code, stderr)
		}
		if current != "" {
			m := &fleetv1.Machine{}
			if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: "worker-01"}, m); err != nil {
				t.Fatal(err)
			}
			m.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: current}
			if err := w.client.Update(context.Background(), m); err != nil {
				t.Fatal(err)
			}
		}
		created := &fleetv1.Installation{}
		if err := w.client.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, created); err != nil {
			t.Fatal(err)
		}
		created.Status = installation(name, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0).Status
		created.Status.Login = &fleetv1.InstallationLogin{User: "debian", Address: "192.0.2.11"}
		if err := w.client.Update(context.Background(), created); err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := execute(install...)
		if code != 0 || !strings.Contains(stdout, "already exists and is ready") || w.creates != 1 {
			t.Fatalf("rerun = %d %q %q", code, stdout, stderr)
		}
		if current == "" {
			// A Machine that names no current installation gets no login.
			if strings.Contains(stdout, "Log in") || strings.Contains(stdout, "ssh-keygen") {
				t.Fatalf("rerun, no current installation, shows a login: %q", stdout)
			}
			continue
		}
		if !strings.HasSuffix(stdout, "Log in with: ssh debian@192.0.2.11\nThe install made a new SSH host key. If ssh says it changed, run: ssh-keygen -R 192.0.2.11\n") {
			t.Fatalf("rerun = %q", stdout)
		}
		code, stdout, stderr = execute(append(install, "-o", "json")...)
		if code != 0 || strings.Contains(stdout, "ssh-keygen") || strings.Contains(stdout, "Log in") {
			t.Fatalf("rerun -o json = %d %q %q", code, stdout, stderr)
		}
	}
}

func TestInstallWaitFindsTheRequest(t *testing.T) {
	name := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	w := newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true), installation(name, "worker-01", noPredecessor, "debian-12", "Installing", "", t0))
	w.onGet[name] = func(read int, i *fleetv1.Installation) {
		if read >= 2 {
			i.Status = installation(name, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0).Status
		}
	}
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes", "--wait")
	if code != 0 || !strings.Contains(stderr, "already exists") || !strings.Contains(stdout, "Ready: installed") || w.creates != 0 {
		t.Fatalf("install --wait = %d %q %q", code, stdout, stderr)
	}
}

// The plan says when the disk may hold an OS from a failed install, and
// when a reinstall's current installation is stale.
func TestPlanWarnings(t *testing.T) {
	newAPIWorld(t, machine("worker-01", ""), image("debian-12", imageAvailable, true),
		failed(installation("worker-01-x", "worker-01", noPredecessor, "debian-11", phaseFailed, diskMayHaveChanged, t0), "StepFailed", "Synthetic."))
	if code, _, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes"); code != 0 || !strings.Contains(stderr, "may hold an OS from the failed Installation worker-01-x") {
		t.Fatalf("install = %d %q", code, stderr)
	}

	// An older failure does not make a later current installation stale.
	older := failed(installation("worker-01-x", "worker-01", noPredecessor, "debian-11", phaseFailed, diskMayHaveChanged, t0), "StepFailed", "Synthetic.")
	current := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0.Add(2*time.Hour))
	newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true), older, current)
	if code, _, stderr := execute("reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes"); code != 0 || strings.Contains(stderr, "may not be running") {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}

	// A later one does.
	later := failed(installation("worker-01-y", "worker-01", "worker-01-a", "debian-11", phaseFailed, diskMayHaveChanged, t0.Add(3*time.Hour)), "StepFailed", "Synthetic.")
	newAPIWorld(t, machine("worker-01", "worker-01-a"), image("debian-12", imageAvailable, true), current, later)
	if code, _, stderr := execute("reinstall", "worker-01", "--image", "debian-12", "--no-ssh-key", "--replaces", "worker-01-a", "--yes"); code != 0 || !strings.Contains(stderr, "may not be running worker-01-a any more") {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

// A stale current installation is never reported as this request: the
// reinstall is planned.
func TestReinstallRerunSkipsAStaleCurrent(t *testing.T) {
	m := machine("worker-01", "")
	name := derivedName(m, "worker-01-a", "debian-13")
	m.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: name}
	w := newAPIWorld(t, m, image("debian-13", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation(name, "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)),
		failed(installation("worker-01-z", "worker-01", name, "debian-12", phaseFailed, diskMayHaveChanged, t0.Add(2*time.Hour)), "StepFailed", "Synthetic."))
	code, _, stderr := executeWith(context.Background(), "worker-01\n", "reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key")
	if code != 0 || strings.Contains(stderr, "Nothing was reinstalled") || !strings.Contains(stderr, "may not be running") || w.creates != 1 {
		t.Fatalf("reinstall = %d %q", code, stderr)
	}
}

// A script's reinstall succeeds, and a lost answer pins --replaces.
func TestReinstallScripted(t *testing.T) {
	objects := []client.Object{machine("worker-01", "worker-01-a"), image("debian-13", imageAvailable, true), installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)}
	w := newAPIWorld(t, objects...)
	stub(t, &isTerminal, func(any) bool { return false })
	args := []string{"reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key", "--replaces", "worker-01-a", "--yes"}
	if code, stdout, stderr := execute(args...); code != 0 || !strings.Contains(stdout, "created") || w.creates != 1 {
		t.Fatalf("reinstall = %d %q %q", code, stdout, stderr)
	}
	w = newAPIWorld(t, objects...)
	w.createErr = errors.New("connection reset by peer")
	code, _, stderr := execute(args...)
	if code != exitNotProven || !strings.Contains(stderr, "reinstall worker-01 --image debian-13 --no-ssh-key --replaces worker-01-a --name "+derivedName(machine("worker-01", ""), "worker-01-a", "debian-13")) {
		t.Fatalf("lost reinstall = %d %q", code, stderr)
	}
}

// An install overtaken by one that may have written the disk names that one
// and says that the Machine's OS is unknown, whether or not the Machine has a
// current installation.
func TestGuidanceOvertakenByAnUnknownResult(t *testing.T) {
	for current, want := range map[string]string{"worker-01-a": "--replaces worker-01-a", "": "has no current installation"} {
		newAPIWorld(t, machine("worker-01", current),
			installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
			failed(installation("worker-01-c", "worker-01", "worker-01-a", "debian-12", phaseFailed, diskMayHaveChanged, t0.Add(time.Hour)), "TimedOut", "Synthetic."),
			overtakenByInstall(installation("worker-01-b", "worker-01", "worker-01-a", "debian-13", phaseFailed, diskUnchanged, t0.Add(time.Hour))))
		code, stdout, _ := execute("installations", "describe", "worker-01-b")
		if code != 0 || !strings.Contains(stdout, "Installation worker-01-c may have written the disk, so the Machine's OS is unknown.") || !strings.Contains(stdout, want) || strings.Contains(stdout, "try again") {
			t.Fatalf("current %q: describe = %d %q", current, code, stdout)
		}
	}
}

func TestScope(t *testing.T) {
	opts := apiOptions{namespace: "ns-b", kubeconfig: "/tmp/a b", context: "lab"}
	if got := opts.scope(nil); got != " --kubeconfig '/tmp/a b' --context lab --namespace ns-b" {
		t.Fatalf("scope = %q", got)
	}
}

// A reinstall rerun with --name but no --replaces, after it finished and
// became current, finds the request instead of planning to replace it.
func TestReinstallRerunWithNameAfterItFinished(t *testing.T) {
	m := machine("worker-01", "worker-01-os-2")
	w := newAPIWorld(t, m, image("debian-13", imageAvailable, true),
		installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation("worker-01-os-2", "worker-01", "worker-01-a", "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)))
	code, stdout, stderr := executeWith(context.Background(), "worker-01\n", "reinstall", "worker-01", "--image", "debian-13", "--no-ssh-key", "--name", "worker-01-os-2")
	if code != 0 || !strings.Contains(stdout, "already exists and is ready") || strings.Contains(stderr, "another request") || strings.Contains(stderr, "Type the Machine name") || w.creates != 0 {
		t.Fatalf("reinstall = %d %q %q", code, stdout, stderr)
	}
}

// A rerun of the first install, after the Machine was reinstalled, says
// the Machine now runs another installation.
func TestInstallRerunAfterAReinstall(t *testing.T) {
	first := derivedName(machine("worker-01", ""), noPredecessor, "debian-12")
	newAPIWorld(t, machine("worker-01", "worker-01-b"), image("debian-12", imageAvailable, true),
		installation(first, "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0),
		installation("worker-01-b", "worker-01", first, "debian-13", phaseReady, diskWritten, t0.Add(time.Hour)))
	code, stdout, stderr := execute("install", "worker-01", "--image", "debian-12", "--no-ssh-key", "--yes")
	if code != 0 || !strings.Contains(stdout, "already exists and is ready") || !strings.Contains(stderr, "Machine worker-01 now runs worker-01-b, not "+first) || strings.Contains(stdout, "Log in") || strings.Contains(stdout, "ssh-keygen") || strings.Contains(stdout, "No login") {
		t.Fatalf("install = %d %q %q", code, stdout, stderr)
	}
}

// Objects printed as JSON or YAML carry no managedFields, and printing
// does not change the caller's object.
func TestPrintObjectDropsManagedFields(t *testing.T) {
	fields := []metav1.ManagedFieldsEntry{{Manager: "synthetic-manager", Operation: metav1.ManagedFieldsOperationUpdate}}
	one := installation("worker-01-a", "worker-01", noPredecessor, "debian-12", phaseReady, diskWritten, t0)
	one.ManagedFields = fields
	list := &fleetv1.InstallationList{Items: []fleetv1.Installation{*one.DeepCopyObject().(*fleetv1.Installation)}}
	for _, output := range []string{"json", "yaml"} {
		for _, object := range []runtime.Object{typed(one, "Installation"), typed(list, "InstallationList")} {
			var out strings.Builder
			if err := printObject(&out, output, object); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "managedFields") || strings.Contains(out.String(), "synthetic-manager") || !strings.Contains(out.String(), "worker-01-a") {
				t.Fatalf("%s %T: %s", output, object, out.String())
			}
		}
	}
	if len(one.ManagedFields) != 1 || len(list.Items[0].ManagedFields) != 1 {
		t.Fatal("printing changed the object")
	}
}

// A key file is read up to a limit. A PEM private key block is refused by
// file, and any other entry that says "PRIVATE KEY", even in its comment, by
// the service's own rule. Neither error quotes the file.
func TestReadKeysLimitsAndPrivateKeyBlocks(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.pub")
	if err := os.WriteFile(big, []byte(strings.Repeat("#", maxKeyFile+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeys([]string{big}); err == nil || !strings.Contains(err.Error(), "larger than 64 KiB") {
		t.Fatalf("big file: %v", err)
	}

	data, err := os.ReadFile(keyFile(t))
	if err != nil {
		t.Fatal(err)
	}
	commented := filepath.Join(dir, "commented.pub")
	line := strings.TrimSpace(strings.TrimSuffix(string(data), "alice@example.com\n")) + " not a PRIVATE KEY\n"
	if err := os.WriteFile(commented, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeys([]string{commented}); err == nil || !strings.Contains(err.Error(), "private key") || strings.Contains(err.Error(), "ssh-ed25519") {
		t.Fatalf("commented key: %v", err)
	}

	rsa := filepath.Join(dir, "id_rsa")
	if err := os.WriteFile(rsa, []byte("-----BEGIN RSA PRIVATE KEY-----\nc3ludGhldGlj\n-----END RSA PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKeys([]string{rsa}); err == nil || !strings.Contains(err.Error(), "holds a private key") || strings.Contains(err.Error(), "c3ludGhldGlj") {
		t.Fatalf("rsa: %v", err)
	}
}

// The phase Installing begins at admission, which does not show that the
// server is installing.
func TestProgressLineSaysOnlyWhatTheServiceSays(t *testing.T) {
	for reason, want := range map[string]string{"WaitingForSite": "Under way: Synthetic sentence.", "ServerBusy": "Waiting: Synthetic sentence.", "Installing": "Installing: Synthetic sentence."} {
		i := installation("i", "worker-01", noPredecessor, "debian-12", "Installing", "", t0)
		i.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: "Synthetic sentence."}}
		if got := progressLine(i); got != want {
			t.Errorf("%s: %q, want %q", reason, got, want)
		}
	}
}
