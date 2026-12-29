package staging

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
	"go.datum.net/fleet/internal/sshkeys"
)

const (
	// loginAddress is in the public range and assigned to nobody.
	loginAddress = "2000::1"
	keyComment   = "alice@example.com"
)

// sshKey is a new public key and the comment a customer's copy of it carries.
func sshKey(t *testing.T) (canonical, asPasted string) {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	canonical = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	return canonical, canonical + " " + keyComment
}

// httpsWorker stands for a hardware site's HTTPS install worker: it says
// whether it carries public user-data, and reports what the installer and the
// first boot would.
type httpsWorker struct {
	simwork.Installation
	carries atomic.Bool
	// installerCode, when set, is why the installer stops.
	installerCode string
	// from, when set, is where the first-boot report comes from.
	from   string
	mu     sync.Mutex
	inputs []ops.DeviceInstallationSpec
}

func (w *httpsWorker) CarriesPublicUserData() bool { return w.carries.Load() }

func (w *httpsWorker) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (w *httpsWorker) received() []ops.DeviceInstallationSpec {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.inputs)
}

func (w *httpsWorker) Run(ctx context.Context, work *site.Work) (any, error) {
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.inputs = append(w.inputs, spec)
	w.mu.Unlock()
	if w.installerCode != "" {
		return nil, &custody.Refusal{Reason: custody.ReasonStepFailed, Message: custody.InstallerFailedPrefix + w.installerCode}
	}
	var evidence ops.InstallationEvidence
	for _, name := range []string{"write-image", custody.InstallWindowClosedStep} {
		if err := work.Step(ctx, site.Step{Name: name,
			Send:    func(context.Context) error { return nil },
			Observe: func(context.Context, json.RawMessage) (bool, error) { return true, nil }}); err != nil {
			return nil, err
		}
		at, _ := work.JournaledAt(name)
		evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metav1.NewTime(at.UTC())})
	}
	_, digest, err := custody.ServiceInstallImage(spec)
	if err != nil {
		return nil, err
	}
	serial, err := custody.ServiceInstallSerial(spec)
	if err != nil {
		return nil, err
	}
	if spec.PublicUserData != "" {
		_, _, evidence.InstallerVerifiedBootstrap = sealed.PublicUserData(work.Operation.Name, spec.PublicUserData)
	}
	from := w.from
	if from == "" {
		from = loginAddress
	}
	evidence.FirstBoot = &ops.FirstBootEvidence{SystemUUID: strings.ToLower(work.Snapshot.SystemUUID), RootDiskSerial: serial,
		ImageDigest: digest, BootMode: fleetv1.FirmwareUEFI, ReportedAt: metav1.NewTime(time.Now().UTC().Truncate(time.Second)), From: from}
	return evidence, nil
}

// sshStack is a stack whose one server takes HTTPS installs at a site that
// carries SSH keys and whose SSH from the internet was tested.
func sshStack(t *testing.T) (*stack, *installer, *inventory.Device, *httpsWorker) {
	t.Helper()
	s := startStack(t)
	worker := &httpsWorker{}
	worker.carries.Store(true)
	s.kinds["DeviceInstallation"] = worker
	s.runner.InternetSSH = true
	device := s.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := s.admin.Status().Update(s.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := s.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	s.allocator.PhysicalHTTPS, s.allocator.UnverifiedHandoff = true, true
	s.loop.Coordinator.Config.UnverifiedHandoff = true
	return s, s.installer(), device, worker
}

// publishSSHImage publishes an image that takes SSH keys for debian, as
// changed by change.
func (i *installer) publishSSHImage(name string, change func(*fleetv1.ImageDefinition)) {
	i.t.Helper()
	definition := &fleetv1.ImageDefinition{DisplayName: imageDisplayName, BuildDate: imageBuildDate, Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest,
		HTTPSInstall:     &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)},
		BootstrapFormats: []string{fleetv1.BootstrapNoCloud}, LoginUser: "debian"}
	if change != nil {
		change(definition)
	}
	i.create(&fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace},
		Spec: fleetv1.MachineImageSpec{Availability: fleetv1.ImageAvailable, Definition: definition}})
	i.receiveImage(name)
}

// askWithKeys is ask for an Installation that sets SSH keys, with the fixed
// name that goes with them.
func (i *installer) askWithKeys(machine *fleetv1.Machine, image string, keys ...string) *fleetv1.Installation {
	i.t.Helper()
	i.n++
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "with-keys-" + uid(i.n)}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: machine.Name}, ImageRef: fleetv1.LocalReference{Name: image},
		ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}, SSHAuthorizedKeys: keys,
		BootstrapConfigRef: &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}}}
	if err := i.public.Create(i.ctx, installation); err != nil {
		i.t.Fatal(err)
	}
	return installation
}

// run reconciles until the Installation reaches a final phase.
func (i *installer) run(installation *fleetv1.Installation) *fleetv1.Installation {
	i.t.Helper()
	i.reconcile(installation)
	i.until("the Installation ends", func() bool {
		i.reconcile(installation)
		phase := i.current(installation).Status.Phase
		return phase == InstallationReady || phase == InstallationFailed
	})
	return i.current(installation)
}

// TestAnSSHKeyReachesTheSiteAndTheCustomerGetsALogin takes one key from the
// Installation through the handler, custody, the courier and the site API to
// the site's worker, and back to the Installation's status.
func TestAnSSHKeyReachesTheSiteAndTheCustomerGetsALogin(t *testing.T) {
	s, i, device, worker := sshStack(t)
	i.publishSSHImage(imageName, nil)
	machine := i.bound("with-keys")
	key, pasted := sshKey(t)
	installation := i.askWithKeys(machine, imageName, pasted)

	i.reconcile(installation)
	i.reconcile(installation)
	created := i.operations()
	if len(created) != 1 {
		t.Fatalf("operations = %d, want 1", len(created))
	}
	text := created[0].Spec.PublicUserData
	config := map[string]any{}
	if err := yaml.UnmarshalStrict([]byte(text), &config); err != nil || !strings.HasPrefix(text, "#cloud-config\n") {
		t.Fatalf("user data %q: %v", text, err)
	}
	if keys, ok := config["ssh_authorized_keys"].([]any); !ok || len(config) != 1 || len(keys) != 1 || keys[0] != key {
		t.Fatalf("user data = %v, want only the key %q", config, key)
	}
	if strings.Contains(text, keyComment) {
		t.Fatalf("the comment reached the operation: %q", text)
	}
	if user := created[0].Annotations[ops.AnnotationLoginUser]; user != "debian" {
		t.Fatalf("login user annotation = %q", user)
	}
	if got := i.current(installation).Status; got.Login != nil || got.Disk != "" {
		t.Fatalf("a running installation already says %+v, disk %q", got.Login, got.Disk)
	}

	// Custody admits it.
	if err := s.loop.Settle(s.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	if status := i.operations()[0].Status; status.Admission == nil || status.Phase.Ended() && status.Phase != ops.PhaseSucceeded {
		t.Fatalf("custody did not admit it: %+v", status)
	}
	s.until("the operation succeeds", func() bool { return i.operations()[0].Status.Phase == ops.PhaseSucceeded })
	if received := worker.received(); len(received) == 0 || received[0].PublicUserData != text {
		t.Fatalf("the site received %+v", received)
	}

	before := i.current(installation)
	var writes []fleetv1.InstallationStatus
	public := i.handler.Public
	i.handler.Public = interceptor.NewClient(public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if written, ok := object.(*fleetv1.Installation); ok {
			writes = append(writes, written.DeepCopyObject().(*fleetv1.Installation).Status)
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
	i.reconcile(installation)
	ready := i.current(installation)
	assertInstallation(t, ready, InstallationReady, "InstallationAdmitted", "FirstBootVerified", metav1.ConditionTrue)
	if before.Status.Phase == InstallationReady {
		t.Fatal("the result was written before this event")
	}
	want := fleetv1.InstallationLogin{User: "debian", Address: loginAddress}
	if ready.Status.Disk != fleetv1.DiskInstalled || ready.Status.Login == nil || *ready.Status.Login != want {
		t.Fatalf("status = %+v, login = %+v", ready.Status, ready.Status.Login)
	}
	// One write carries the phase, the login and the disk, and nothing is
	// written again while the login stands.
	i.reconcile(installation)
	if len(writes) != 1 || writes[0].Phase != InstallationReady || writes[0].Disk != fleetv1.DiskInstalled || writes[0].Login == nil || *writes[0].Login != want {
		t.Fatalf("status writes = %+v", writes)
	}
	i.handler.Public = public

	// A real API server stores what the handler wrote.
	remote := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: ready.Name}, Spec: ready.Spec}
	s.create(remote)
	remote.Status = ready.Status
	if err := s.admin.Status().Update(s.ctx, remote); err != nil {
		t.Fatal(err)
	}
	var stored fleetv1.Installation
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(remote), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Disk != fleetv1.DiskInstalled || stored.Status.Login == nil || *stored.Status.Login != *ready.Status.Login {
		t.Fatalf("stored %+v", stored.Status)
	}
}

// TestAFailedInstallationWithKeysGivesNoLogin ends at the installer, before
// the disk is written and after.
func TestAFailedInstallationWithKeysGivesNoLogin(t *testing.T) {
	for code, disk := range map[string]string{"image-digest-mismatch": fleetv1.DiskUnchanged, "image-new-fault": fleetv1.DiskMayHaveChanged} {
		t.Run(code, func(t *testing.T) {
			_, i, _, worker := sshStack(t)
			worker.installerCode = code
			i.publishSSHImage(imageName, nil)
			_, pasted := sshKey(t)
			failed := i.run(i.askWithKeys(i.bound("failing"), imageName, pasted))
			if failed.Status.Phase != InstallationFailed || failed.Status.Disk != disk || failed.Status.Login != nil {
				t.Fatalf("status = %+v", failed.Status)
			}
			ready := apiMeta.FindStatusCondition(failed.Status.Conditions, "Ready")
			said := map[string]string{fleetv1.DiskUnchanged: notWritten, fleetv1.DiskMayHaveChanged: mayHaveErased}[disk]
			if !strings.Contains(ready.Message, said) || strings.Contains(ready.Message, "spec.bootstrapConfigRef") {
				t.Fatalf("message = %q", ready.Message)
			}
		})
	}
}

// countedClaims is a boot address source that only counts what it is asked
// to attach or claim.
type countedClaims struct{ asked *atomic.Int32 }

func (c countedClaims) Requester(client.Client, string, string) bootaddress.Source { return c }
func (c countedClaims) Attach(context.Context, *fleetv1.MachineAllocation, string) error {
	c.asked.Add(1)
	return nil
}
func (c countedClaims) Claim(context.Context, string, string) (*ops.BootNetworkInput, error) {
	c.asked.Add(1)
	return nil, bootaddress.ErrPending
}
func (countedClaims) Release(context.Context, string) (bool, error)        { return true, nil }
func (countedClaims) Detach(context.Context, string) (bool, error)         { return true, nil }
func (countedClaims) Operations(context.Context, string) ([]string, error) { return nil, nil }
func (countedClaims) ClaimKind() schema.GroupKind                          { return bootaddress.GVK.GroupKind() }

// requireNothingMade fails if a refused or waiting Installation left an
// operation, a boot address claim or a sealed payload.
func (i *installer) requireNothingMade(when string, machine *fleetv1.Machine) {
	i.t.Helper()
	if made := i.operations(); len(made) != 0 {
		i.t.Fatalf("%s: left %d DeviceInstallations", when, len(made))
	}
	var payloads ops.SealedPayloadList
	if err := i.admin.List(i.ctx, &payloads, client.InNamespace(providerNamespace)); err != nil {
		i.t.Fatal(err)
	}
	if len(payloads.Items) != 0 {
		i.t.Fatalf("%s: left %d sealed payloads", when, len(payloads.Items))
	}
	held, err := i.allocator.Get(i.ctx, machineIdentity(i.project, machine))
	if err != nil || held == nil {
		i.t.Fatalf("%s: allocation = %v, %v", when, held, err)
	}
	if len(held.Status.BootClaims) != 0 {
		i.t.Fatalf("%s: left boot claims %+v", when, held.Status.BootClaims)
	}
}

func (i *installer) requireRefused(when string, machine *fleetv1.Machine, installation *fleetv1.Installation, reason, message string, secrets ...string) {
	i.t.Helper()
	i.reconcile(installation)
	failed := i.current(installation)
	assertInstallation(i.t, failed, InstallationFailed, reason, reason, metav1.ConditionFalse)
	if failed.Status.Disk != fleetv1.DiskUnchanged || failed.Status.Login != nil || failed.Status.ResolvedImage != nil {
		i.t.Fatalf("%s: status = %+v", when, failed.Status)
	}
	for _, condition := range failed.Status.Conditions {
		if !strings.Contains(condition.Message, message) {
			i.t.Fatalf("%s: message %q, want %q", when, condition.Message, message)
		}
		for _, secret := range secrets {
			if strings.Contains(condition.Message, secret) {
				i.t.Fatalf("%s: the message quotes the key: %q", when, condition.Message)
			}
		}
	}
	i.requireNothingMade(when, machine)
}

// TestEveryRefusalOfSSHKeysCreatesNothing refuses through the handler for
// each cause, then installs on the same Machine.
func TestEveryRefusalOfSSHKeysCreatesNothing(t *testing.T) {
	s, i, _, worker := sshStack(t)
	i.publishSSHImage(imageName, nil)
	i.publishSSHImage("no-formats", func(d *fleetv1.ImageDefinition) { d.BootstrapFormats = nil })
	i.publishSSHImage("no-user", func(d *fleetv1.ImageDefinition) { d.LoginUser = "" })
	i.publishImage("no-https", fleetv1.ImageAvailable)
	machine := i.bound("refusing")
	key, pasted := sshKey(t)
	body := strings.Fields(key)[1]

	refuse := func(when, image, reason, message string, keys ...string) {
		t.Helper()
		i.requireRefused(when, machine, i.askWithKeys(machine, image, keys...), reason, message, body, keyComment, "PRIVATE-MARKER")
	}
	refuse("a bad key", imageName, sshkeys.ReasonInvalid, "Entry 1 of spec.sshAuthorizedKeys", `command="PRIVATE-MARKER" `+pasted)
	refuse("a bad second key", imageName, sshkeys.ReasonInvalid, "Entry 2 of spec.sshAuthorizedKeys", pasted, "PRIVATE-MARKER")
	refuse("six keys", imageName, sshkeys.ReasonInvalid, "at most 5", pasted, pasted, pasted, pasted, pasted, pasted)
	refuse("an image without bootstrapFormats", "no-formats", catalog.ReasonImageIncompatible, "This image cannot take SSH keys. Nothing was installed.", pasted)
	refuse("an image without loginUser", "no-user", catalog.ReasonImageIncompatible, "does not say which user SSH keys are for. Nothing was installed.", pasted)

	worker.carries.Store(false)
	refuse("a site that does not carry the data", imageName, custody.ReasonBootstrapUnsupported, "Fleet can't put SSH keys on servers at this location yet. Nothing was installed.", pasted)
	worker.carries.Store(true)

	s.runner.InternetSSH = false
	const untested = "SSH login isn't available at this location yet. Nothing was installed."
	installation := i.askWithKeys(machine, imageName, pasted)
	i.requireRefused("a site without tested SSH", machine, installation, allocation.ReasonSSHLoginUnavailable, untested, body)
	for _, condition := range i.current(installation).Status.Conditions {
		if condition.Message != untested {
			t.Fatalf("message = %q, want exactly %q", condition.Message, untested)
		}
	}
	s.runner.InternetSSH = true
	// The refusal is final, whatever the site says later.
	i.reconcile(installation)
	if i.current(installation).Status.Phase != InstallationFailed {
		t.Fatal("a refused Installation was handled again")
	}
	i.requireNothingMade("after the site said yes", machine)

	// The same Machine and key install once nothing refuses them.
	if ready := i.run(i.askWithKeys(machine, imageName, pasted)); ready.Status.Phase != InstallationReady || ready.Status.Login == nil {
		t.Fatalf("status = %+v", ready.Status)
	}
}

// TestSSHKeysAreRefusedOnAServerWithoutHTTPSInstall installs over network
// boot, which carries no public user-data, with a source of boot addresses
// that would be asked if Fleet got that far.
func TestSSHKeysAreRefusedOnAServerWithoutHTTPSInstall(t *testing.T) {
	s := startStack(t)
	worker := &httpsWorker{}
	worker.carries.Store(true)
	s.kinds["DeviceInstallation"] = worker
	s.runner.InternetSSH = true
	s.server(1)
	i := s.installer()
	i.publishSSHImage(imageName, nil)
	i.publishSSHImage("no-https", func(d *fleetv1.ImageDefinition) { d.HTTPSInstall = nil })
	machine := i.bound("netboot")
	asked := &atomic.Int32{}
	s.allocator.BootAddresses = countedClaims{asked}
	_, pasted := sshKey(t)

	i.requireRefused("a plain image", machine, i.askWithKeys(machine, "no-https", pasted), custody.ReasonBootstrapUnsupported,
		"Fleet can't put SSH keys on servers at this location yet. Nothing was installed.")
	i.requireRefused("an HTTPS image", machine, i.askWithKeys(machine, imageName, pasted), "UnsupportedInstallation", "nothing was installed")
	if asked.Load() != 0 {
		t.Fatalf("a refused Installation asked for a boot address %d times", asked.Load())
	}
	// The same source is asked for an Installation without keys.
	plain := i.ask(machine, "no-https", "")
	i.handler.ReconcileEvent(i.ctx, manager.ProjectRequest{AuthorityID: i.project.AuthorityID, ProjectUID: i.project.UID, Namespace: plain.Namespace, Name: plain.Name, UID: plain.UID})
	if asked.Load() == 0 {
		t.Fatal("the boot address source is not wired, so this test proves nothing")
	}
}

// siteAnswers is the allocator's Sites, with a site that cannot be asked or
// has not reported.
type siteAnswers struct {
	custody.Sites
	unreported       bool
	unread, untested error
	asked            atomic.Int32
}

func (s *siteAnswers) DeliveryMethods(ctx context.Context, name string, device *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	s.asked.Add(1)
	if s.unreported {
		return nil, false, nil
	}
	return s.Sites.DeliveryMethods(ctx, name, device)
}
func (s *siteAnswers) PublicUserData(ctx context.Context, name string, device *inventory.Device) (bool, error) {
	if s.unread != nil {
		return false, s.unread
	}
	// A site that has not reported has not said it carries anything.
	if s.unreported {
		return false, nil
	}
	return s.Sites.PublicUserData(ctx, name, device)
}
func (s *siteAnswers) InternetSSH(ctx context.Context, name string, device *inventory.Device) (bool, error) {
	if s.untested != nil {
		return false, s.untested
	}
	if s.unreported {
		return false, nil
	}
	return s.Sites.InternetSSH(ctx, name, device)
}

// TestSSHKeysWaitForASiteAndThenInstall leaves the Installation Pending, with
// nothing made, until the site answers.
func TestSSHKeysWaitForASiteAndThenInstall(t *testing.T) {
	s, i, _, _ := sshStack(t)
	i.publishSSHImage(imageName, nil)
	machine := i.bound("waiting")
	sites := s.allocator.Sites
	_, pasted := sshKey(t)
	installation := i.askWithKeys(machine, imageName, pasted)
	unreachable := errors.New(`Get "https://192.0.2.77:8443": connection refused`)
	for when, answers := range map[string]*siteAnswers{
		"a site that has not reported":      {Sites: sites, unreported: true},
		"a site not asked about the data":   {Sites: sites, unread: unreachable},
		"a site not asked about tested SSH": {Sites: sites, untested: unreachable},
	} {
		s.allocator.Sites = answers
		request := manager.ProjectRequest{AuthorityID: i.project.AuthorityID, ProjectUID: i.project.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
		if out := i.handler.ReconcileEvent(i.ctx, request); out.RetryError == nil {
			t.Fatalf("%s: not retried", when)
		}
		waiting := i.current(installation)
		assertInstallation(t, waiting, InstallationPending, "SiteUnavailable", "SiteUnavailable", metav1.ConditionUnknown)
		for _, condition := range waiting.Status.Conditions {
			if strings.Contains(condition.Message, "192.0.2") {
				t.Fatalf("%s: the customer reads %q", when, condition.Message)
			}
		}
		if waiting.Status.Disk != "" {
			t.Fatalf("%s: disk = %q before a result", when, waiting.Status.Disk)
		}
		i.requireNothingMade(when, machine)
	}
	s.allocator.Sites = sites
	if ready := i.run(installation); ready.Status.Phase != InstallationReady || ready.Status.Disk != fleetv1.DiskInstalled {
		t.Fatalf("status = %+v", ready.Status)
	}
}

// The specs and annotations Fleet made before SSH keys, taken by running the
// same setup on the tree that had none.
const (
	plainCreator     = `"creator":{"username":"system:serviceaccount:fleet-system:metal-provider","uid":"00000000-0000-4000-8000-000000000801"},"deviceRef":{"name":"server-example-001"},"authority":{"allocationRef":{"name":"alloc-05ba1a7dca360370"}}`
	plainImage       = `"name":"example-linux-1-2","digest":"sha256:4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f","firmwareModes":["UEFI"]`
	plainHTTPSSpec   = `{"httpsInstall":{"bootMACAddress":"02:00:00:00:00:01"},` + plainCreator + `,"image":{` + plainImage + `,"downloads":[{"name":"os","reference":"https://images.example/os.raw@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}]},"hostname":"plain","bootInterface":"primary","targetDisks":["serial:SIM-00-D7B322AC3C34"],"delivery":{"method":"NetworkBoot"}}`
	plainNetworkSpec = `{` + plainCreator + `,"image":{` + plainImage + `},"hostname":"plain","bootInterface":"primary","targetDisks":["disk-0"],"delivery":{"method":"NetworkBoot"}}`
	// The image label is recorded for the Installation's status, not as an
	// operation input.
	plainAnnotations = `{"fleet.datumapis.com/image-build-date":"2026-12-15","fleet.datumapis.com/image-display-name":"Example Linux 1.2","fleet.datumapis.com/installation-name":"install-1","fleet.datumapis.com/predecessor":"None"}`
)

func requirePlainOperation(t *testing.T, i *installer, spec string) {
	t.Helper()
	made := i.operations()
	if len(made) != 1 {
		t.Fatalf("operations = %d, want 1", len(made))
	}
	gotSpec, err := json.Marshal(made[0].Spec)
	if err != nil {
		t.Fatal(err)
	}
	gotAnnotations, err := json.Marshal(made[0].Annotations)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotSpec) != spec || string(gotAnnotations) != plainAnnotations {
		t.Fatalf("operation changed:\nspec %s\nwant %s\nannotations %s\nwant %s", gotSpec, spec, gotAnnotations, plainAnnotations)
	}
}

// TestAnInstallationWithoutKeysIsAsItWas installs where the image takes no
// bootstrap data, the site reports nothing about SSH and asking would fail.
func TestAnInstallationWithoutKeysIsAsItWas(t *testing.T) {
	asked := errors.New("asked about SSH")
	for name, keys := range map[string][]string{"no keys": nil, "an empty list": {}} {
		t.Run("HTTPS, "+name, func(t *testing.T) {
			s, i, _, worker := sshStack(t)
			worker.carries.Store(false)
			s.runner.InternetSSH = false
			s.allocator.Sites = &siteAnswers{Sites: s.allocator.Sites, unread: asked, untested: asked}
			i.publishHTTPSImage(imageName)
			installation := i.ask(i.bound("plain"), imageName, "")
			installation.Spec.SSHAuthorizedKeys = keys
			if err := i.public.Update(i.ctx, installation); err != nil {
				t.Fatal(err)
			}
			i.reconcile(installation)
			requirePlainOperation(t, i, plainHTTPSSpec)
			ready := i.run(installation)
			if ready.Status.Phase != InstallationReady || ready.Status.Login != nil || ready.Status.Disk != fleetv1.DiskInstalled {
				t.Fatalf("status = %+v", ready.Status)
			}
		})
	}
	t.Run("network boot", func(t *testing.T) {
		s := startStack(t)
		s.server(1)
		i := s.installer()
		s.allocator.Sites = &siteAnswers{Sites: s.allocator.Sites, unread: asked, untested: asked}
		i.publishImage(imageName, fleetv1.ImageAvailable)
		installation := i.ask(i.bound("plain"), imageName, "")
		i.reconcile(installation)
		requirePlainOperation(t, i, plainNetworkSpec)
		ready := i.run(installation)
		if ready.Status.Phase != InstallationReady || ready.Status.Login != nil || ready.Status.Disk != fleetv1.DiskInstalled {
			t.Fatalf("status = %+v", ready.Status)
		}
	})
}

// TestARetryReportsTheExistingOperationWhateverHasChanged turns every input
// of the refusals to no once the operation exists.
func TestARetryReportsTheExistingOperationWhateverHasChanged(t *testing.T) {
	s, i, device, worker := sshStack(t)
	i.publishSSHImage(imageName, nil)
	machine := i.bound("retried")
	_, pasted := sshKey(t)
	installation := i.askWithKeys(machine, imageName, pasted)
	i.reconcile(installation)
	if err := s.loop.Settle(s.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	s.until("the operation succeeds", func() bool { return i.operations()[0].Status.Phase == ops.PhaseSucceeded })

	worker.carries.Store(false)
	s.runner.InternetSSH = false
	for namespace, c := range map[string]client.Client{providerNamespace: i.admin, "default": i.public} {
		if err := c.Delete(i.ctx, &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: imageName}}); err != nil {
			t.Fatal(err)
		}
	}
	// As if the manager stopped after it created the operation and before it
	// wrote the status.
	lost := i.current(installation)
	lost.Status = fleetv1.InstallationStatus{MachineUID: lost.Status.MachineUID, PredecessorUID: lost.Status.PredecessorUID, LastRunUID: lost.Status.LastRunUID}
	if err := i.public.Status().Update(i.ctx, lost); err != nil {
		t.Fatal(err)
	}
	i.reconcile(installation)
	ready := i.current(installation)
	assertInstallation(t, ready, InstallationReady, "InstallationAdmitted", "FirstBootVerified", metav1.ConditionTrue)
	if ready.Status.Login == nil || *ready.Status.Login != (fleetv1.InstallationLogin{User: "debian"}) || ready.Status.Disk != fleetv1.DiskInstalled {
		t.Fatalf("status = %+v", ready.Status)
	}
	if len(i.operations()) != 1 {
		t.Fatalf("operations = %d, want 1", len(i.operations()))
	}
}
