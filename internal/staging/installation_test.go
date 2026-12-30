package staging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/sshkeys"
	"go.datum.net/fleet/internal/tenancy"
)

const (
	imageName   = "example-linux-1-2"
	imageDigest = "sha256:4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f4f"
	// The label every test image is published with.
	imageDisplayName = "Example Linux 1.2"
	imageBuildDate   = "2026-12-15"
)

// installer is one consumer project that asks for installations: its API
// holds Installations, published images and Machines, and the handler
// resolves images through the provider project's publication records.
type installer struct {
	*stack
	project controller.ProjectIdentity
	public  client.Client
	handler InstallationHandler
	n       int
}

// installer is the default consumer project.
func (s *stack) installer() *installer {
	s.t.Helper()
	return s.installerFor(consumerProject)
}

func (s *stack) installerFor(project controller.ProjectIdentity) *installer {
	s.t.Helper()
	var uids int
	public := fake.NewClientBuilder().WithScheme(stackScheme(s.t)).
		WithStatusSubresource(&fleetv1.Machine{}, &fleetv1.MachineClass{}, &fleetv1.MachineProfile{}, &fleetv1.MachineImage{}, &fleetv1.Installation{}).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("namespace-" + project.UID)}}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
			if object.GetGeneration() == 0 {
				object.SetGeneration(1)
			}
			if _, ok := object.(*fleetv1.Installation); ok && object.GetCreationTimestamp().Time.IsZero() {
				object.SetCreationTimestamp(metav1.Now())
			}
			if object.GetUID() == "" {
				uids++
				object.SetUID(types.UID(uid(2000 + uids)))
			}
			return c.Create(ctx, object, opts...)
		}}).Build()
	s.publish(public, project)
	images := &catalog.Catalog{Provider: s.admin, Publisher: tenancy.Project(providerProject.RouteName), Namespace: providerNamespace,
		Authorize: func(context.Context, *fleetv1.Installation, *fleetv1.MachineImage, *fleetv1.MachineImage) error {
			return nil
		}}
	return &installer{stack: s, project: project, public: public, handler: InstallationHandler{Handler: s.handlerFor(public, project), Images: images}}
}

// publishImage defines a provider image and publishes it to the consumer.
func (i *installer) publishImage(name, availability string) {
	i.t.Helper()
	source := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace}, Spec: fleetv1.MachineImageSpec{
		Availability: availability,
		Definition:   &fleetv1.ImageDefinition{DisplayName: imageDisplayName, BuildDate: imageBuildDate, Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest},
	}}
	i.create(source)
	i.receiveImage(name)
}

// receiveImage publishes a provider image that already exists to this
// installer's project.
func (i *installer) receiveImage(name string) {
	i.t.Helper()
	if err := i.handler.Images.Publish(i.ctx, i.admin, manager.ProjectConsumer(i.project, i.public), "default", name); err != nil {
		i.t.Fatal(err)
	}
}

// ask creates an Installation for a Machine, with no predecessor unless one
// is named.
func (i *installer) ask(machine *fleetv1.Machine, image, predecessor string) *fleetv1.Installation {
	i.t.Helper()
	i.n++
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("install-%d", i.n)}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: machine.Name}, ImageRef: fleetv1.LocalReference{Name: image}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
	if predecessor != "" {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: predecessor}
	}
	if err := i.public.Create(i.ctx, installation); err != nil {
		i.t.Fatal(err)
	}
	return installation
}

func (i *installer) reconcile(installation *fleetv1.Installation) {
	i.t.Helper()
	request := manager.ProjectRequest{AuthorityID: i.project.AuthorityID, ProjectUID: i.project.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
	if out := i.handler.ReconcileEvent(i.ctx, request); out.RetryError != nil {
		i.t.Fatal(out.RetryError)
	}
}

func (i *installer) current(installation *fleetv1.Installation) *fleetv1.Installation {
	i.t.Helper()
	var current fleetv1.Installation
	if err := i.public.Get(i.ctx, client.ObjectKeyFromObject(installation), &current); err != nil {
		i.t.Fatal(err)
	}
	return &current
}

func (i *installer) operations() []ops.DeviceInstallation {
	i.t.Helper()
	var list ops.DeviceInstallationList
	if err := i.admin.List(i.ctx, &list, client.InNamespace(providerNamespace)); err != nil {
		i.t.Fatal(err)
	}
	return list.Items
}

// bound allocates a Machine to the stack's one server.
func (i *installer) bound(name string) *fleetv1.Machine {
	i.t.Helper()
	machine := i.claimIn(i.public, name, profileName)
	drive(i.t, i.ctx, i.handlerFor(i.public, i.project), i.project, machine, 2)
	return i.getIn(i.public, machine)
}

func assertInstallation(t *testing.T, installation *fleetv1.Installation, phase, accepted, ready string, acceptedStatus metav1.ConditionStatus) {
	t.Helper()
	if installation.Status.Phase != phase {
		t.Fatalf("phase = %q, want %q: %+v", installation.Status.Phase, phase, installation.Status.Conditions)
	}
	if phase == InstallationFailed {
		// A failed one says its customer cause, in the cause's own words.
		accepted, ready = customerCause(accepted), customerCause(ready)
		if got := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); got != nil && got.Message != custody.CustomerWords(ops.CauseReason(ready)) {
			t.Fatalf("Ready message = %q, want the words for %s", got.Message, ready)
		}
	}
	if got := apiMeta.FindStatusCondition(installation.Status.Conditions, "Accepted"); got == nil || got.Status != acceptedStatus || got.Reason != accepted {
		t.Fatalf("Accepted = %#v, want %s %q", got, acceptedStatus, accepted)
	}
	if got := apiMeta.FindStatusCondition(installation.Status.Conditions, "Ready"); got == nil || got.Reason != ready {
		t.Fatalf("Ready = %#v, want reason %q", got, ready)
	}
}

// customerCause is the customer cause an Installation refused or ended for
// reason shows: reason itself when it is a cause, else the cause custody
// places it in.
func customerCause(reason string) string {
	if _, ok := custody.CauseRuleFor(ops.CauseReason(reason)); ok {
		return reason
	}
	return string(custody.CauseForReason(custody.OutcomeInstall, reason))
}

func TestInstallationWaitsForAMachineThatHoldsNoServer(t *testing.T) {
	s := startStack(t)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	// No server exists, so the Machine cannot bind.
	machine := i.claimIn(i.public, "unbound", profileName)
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("a waiting Installation created %d operations", len(created))
	}
}

func TestInstallationCreatesOneOperationAndReportsItsResult(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("installed")
	installation := i.ask(machine, imageName, "")

	i.reconcile(installation)
	i.reconcile(installation)
	created := i.operations()
	if len(created) != 1 {
		t.Fatalf("operations after two reconciles = %d, want 1", len(created))
	}
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, machine))
	if err != nil || held == nil {
		t.Fatalf("allocation = %v, %v", held, err)
	}
	if want := custody.InstallationName(held.Name, string(installation.UID)); created[0].Name != want || created[0].Spec.Image.Name != imageName {
		t.Fatalf("operation = %s %+v, want %s", created[0].Name, created[0].Spec.Image, want)
	}
	if got := i.current(installation); got.Status.Phase != InstallationInstalling && got.Status.Phase != InstallationReady {
		t.Fatalf("installation status = %+v", got.Status)
	}

	s.until("the Installation is Ready", func() bool {
		i.reconcile(installation)
		return i.current(installation).Status.Phase == InstallationReady
	})
	ready := i.current(installation)
	assertInstallation(t, ready, InstallationReady, "OperationAdmitted", "FirstBootVerified", metav1.ConditionTrue)
	if ready.Status.CompletedAt == nil || ready.Status.ResolvedImage == nil || ready.Status.ResolvedImage.Name != imageName {
		t.Fatalf("ready status = %+v", ready.Status)
	}
	if ref := i.getIn(i.public, machine).Status.CurrentInstallationRef; ref == nil || ref.Name != installation.Name {
		t.Fatalf("currentInstallationRef = %v, want %s", ref, installation.Name)
	}
	if len(i.operations()) != 1 {
		t.Fatalf("operations = %d, want 1", len(i.operations()))
	}

	// The CRD schemas of a real consumer API server accept what the handler
	// wrote: the Installation's status, and a status patch of the Machine
	// that carries the resource version.
	remote := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: ready.Name}, Spec: ready.Spec}
	s.create(remote)
	remote.Status = ready.Status
	if err := s.admin.Status().Update(s.ctx, remote); err != nil {
		t.Fatalf("installation status rejected by the schema: %v", err)
	}
	var kept fleetv1.Installation
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(remote), &kept); err != nil {
		t.Fatal(err)
	}
	if got, want := kept.Status.ResolvedImage, ready.Status.ResolvedImage; got == nil || *got != *want {
		t.Fatalf("the API server kept resolvedImage %+v of %+v", got, want)
	}
	if got, want := kept.Status, ready.Status; want.MachineUID == "" || got.MachineUID != want.MachineUID || want.PredecessorUID == "" || got.PredecessorUID != want.PredecessorUID || want.LastRunUID == "" || got.LastRunUID != want.LastRunUID {
		t.Fatalf("the API server kept %+v of %+v", got, want)
	}
	stored := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: machine.Name}, Spec: machine.Spec}
	s.create(stored)
	patched := stored.DeepCopyObject().(*fleetv1.Machine)
	patched.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: installation.Name}
	if err := s.admin.Status().Patch(s.ctx, patched, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		t.Fatalf("machine status patch rejected: %v", err)
	}

	// A result is final: nothing more is written or created.
	before := ready.ResourceVersion
	i.reconcile(installation)
	if after := i.current(installation); after.ResourceVersion != before || len(i.operations()) != 1 {
		t.Fatalf("a Ready Installation was handled again: resourceVersion %s -> %s, operations %d", before, after.ResourceVersion, len(i.operations()))
	}
}

// TestInstallationKeepsTheImageLabelAfterTheImageIsGone proves that the
// label and build date come from the definition admitted, are recorded on the
// operation when it is created, and are reported from there after the image
// is withdrawn and deleted. An operation created before Fleet recorded them
// reports the image without them.
func TestInstallationKeepsTheImageLabelAfterTheImageIsGone(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	copied := &fleetv1.MachineImage{}
	if err := i.public.Get(i.ctx, client.ObjectKey{Namespace: "default", Name: imageName}, copied); err != nil {
		t.Fatal(err)
	}
	if copied.Status.Resolved == nil || copied.Status.Resolved.DisplayName != imageDisplayName || copied.Status.Resolved.BuildDate != imageBuildDate {
		t.Fatalf("the consumer copy resolved %+v", copied.Status.Resolved)
	}
	machine := i.bound("labelled")
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	created := i.operations()
	if len(created) != 1 {
		t.Fatalf("operations = %d, want 1", len(created))
	}
	if got := created[0].Annotations; got[ops.AnnotationImageDisplayName] != imageDisplayName || got[ops.AnnotationImageBuildDate] != imageBuildDate {
		t.Fatalf("operation annotations = %v", got)
	}
	want := fleetv1.ResolvedImage{Name: imageName, Digest: imageDigest, DisplayName: imageDisplayName, BuildDate: imageBuildDate}
	if got := i.current(installation).Status.ResolvedImage; got == nil || *got != want {
		t.Fatalf("resolvedImage at admission = %+v, want %+v", got, want)
	}

	source := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: providerNamespace, Name: imageName}}
	if err := i.admin.Get(i.ctx, client.ObjectKeyFromObject(source), source); err != nil {
		t.Fatal(err)
	}
	source.Spec.Availability = fleetv1.ImageWithdrawn
	if err := i.admin.Update(i.ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := i.admin.Delete(i.ctx, source); err != nil {
		t.Fatal(err)
	}
	if err := i.public.Delete(i.ctx, &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: imageName}}); err != nil {
		t.Fatal(err)
	}
	s.until("the Installation is Ready", func() bool {
		i.reconcile(installation)
		return i.current(installation).Status.Phase == InstallationReady
	})
	if got := i.current(installation).Status.ResolvedImage; got == nil || *got != want {
		t.Fatalf("resolvedImage after the image is gone = %+v, want %+v", got, want)
	}

	// A recorded value the Installation's schema would refuse is left out,
	// so it cannot block the Installation's status writes.
	edited := created[0]
	edited.Annotations = map[string]string{ops.AnnotationImageDisplayName: strings.Repeat("a", 64), ops.AnnotationImageBuildDate: "2026-02-30"}
	if got := allocation.ResolvedImage(&edited); *got != (fleetv1.ResolvedImage{Name: imageName, Digest: imageDigest}) {
		t.Fatalf("an operation with invalid label annotations resolved %+v", got)
	}

	// An operation made before the label was recorded has neither.
	older := created[0]
	older.Annotations = map[string]string{ops.AnnotationInstallationName: installation.Name}
	if got := allocation.ResolvedImage(&older); *got != (fleetv1.ResolvedImage{Name: imageName, Digest: imageDigest}) {
		t.Fatalf("an older operation resolved %+v", got)
	}
}

func TestInstallationReportsAnEndedOperationsReason(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("failing")
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	if got := i.current(installation); got.Status.Phase != InstallationPending && got.Status.Phase != InstallationInstalling {
		t.Fatalf("phase = %q", got.Status.Phase)
	}

	// The operation ends before the coordinator runs. The customer reads the
	// sentence for its reason, and the operation keeps its own for staff.
	operation := i.operations()[0]
	finished := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	const internal = "the first-boot report names disk EXAMPLE-DISK-1: " + `Get "https://192.0.2.77:8443": connection refused`
	operation.Status = endedStatus(ops.PhaseFailed, custody.ReasonInvalidEvidence, true)
	operation.Status.Message, operation.Status.FinishedAt = internal, &finished
	if err := s.admin.Status().Update(s.ctx, &operation); err != nil {
		t.Fatal(err)
	}
	i.reconcile(installation)
	failed := i.current(installation)
	assertInstallation(t, failed, InstallationFailed, "InvalidEvidence", "InvalidEvidence", metav1.ConditionTrue)
	if ready := apiMeta.FindStatusCondition(failed.Status.Conditions, "Ready"); ready.Status != metav1.ConditionFalse || strings.Contains(ready.Message, "192.0.2.77") || !failed.Status.CompletedAt.Equal(&finished) || diskOf(failed) != diskMayHaveChanged {
		t.Fatalf("failed status = %+v", failed.Status)
	}
	if kept := i.operations()[0].Status.Message; kept != internal {
		t.Fatalf("the operation no longer says why: %q", kept)
	}
	if got := i.getIn(i.public, machine).Status.CurrentInstallationRef; got != nil {
		t.Fatalf("a failed installation became the Machine's current one: %v", got)
	}
}

func TestInstallationRefusalsAreFinalAndCreateNoOperation(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	i.publishImage("withdrawn-image", fleetv1.ImageWithdrawn)
	machine := i.bound("refused")

	for _, tt := range []struct {
		name, image, predecessor, reason string
	}{
		{"image withdrawn", "withdrawn-image", "", catalog.ReasonImageWithdrawn},
		{"predecessor is not the current installation", imageName, "someone-elses", "PredecessorMismatch"},
	} {
		installation := i.ask(machine, tt.image, tt.predecessor)
		i.reconcile(installation)
		failed := i.current(installation)
		assertInstallation(t, failed, InstallationFailed, tt.reason, tt.reason, metav1.ConditionFalse)
		if failed.Status.ResolvedImage != nil {
			t.Fatalf("%s: a refusal resolved an image: %+v", tt.name, failed.Status.ResolvedImage)
		}
		// The refusal is final: it is not retried or rewritten.
		i.reconcile(installation)
		if again := i.current(installation); again.ResourceVersion != failed.ResourceVersion {
			t.Fatalf("%s: a Failed Installation was rewritten", tt.name)
		}
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("refusals created %d operations", len(created))
	}
}

// A bad SSH key, or keys and the fixed name without each other, is refused
// before a Machine is bound, or even exists. An API server that does not know
// the key field leaves the name alone.
func TestBadSSHKeysAreRefusedBeforeAMachineIsBound(t *testing.T) {
	s := startStack(t)
	i := s.installer()
	_, pasted := sshKey(t)
	fixed := &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}
	for name, test := range map[string]struct {
		named *fleetv1.LocalReference
		keys  []string
	}{
		"bad-key":    {fixed, []string{"not-a-key"}},
		"keys-alone": {nil, []string{pasted}},
		"name-alone": {fixed, nil},
	} {
		installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: fleetv1.InstallationSpec{
			MachineRef: fleetv1.MachineReference{Name: "absent"}, ImageRef: fleetv1.LocalReference{Name: imageName}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"},
			BootstrapConfigRef: test.named, SSHAuthorizedKeys: test.keys}}
		if err := i.public.Create(i.ctx, installation); err != nil {
			t.Fatal(err)
		}
		i.reconcile(installation)
		failed := i.current(installation)
		assertInstallation(t, failed, InstallationFailed, sshkeys.ReasonInvalid, sshkeys.ReasonInvalid, metav1.ConditionFalse)
		if !untouched(failed) || failed.Status.Login != nil {
			t.Fatalf("%s: status = %+v", name, failed.Status)
		}
	}
}

func TestInstallationInFinalPhaseIsNotHandledAgain(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("final")
	for _, phase := range []string{InstallationReady, InstallationFailed} {
		installation := i.ask(machine, imageName, "")
		installation.Status.Phase = phase
		if err := i.public.Status().Update(i.ctx, installation); err != nil {
			t.Fatal(err)
		}
		// One that ended before outcomes were recorded gets one, once.
		i.reconcile(installation)
		before := i.current(installation)
		// Its operation is gone: a Ready one installed, and a failed one may
		// have changed the disk.
		want := map[string]string{InstallationReady: fleetv1.InstallResultInstalled, InstallationFailed: fleetv1.InstallResultNotConfirmed}[phase]
		if before.Status.Phase != phase || before.Status.Outcome == nil || before.Status.Outcome.Result != want {
			t.Fatalf("%s Installation = %+v", phase, before.Status)
		}
		i.reconcile(installation)
		if after := i.current(installation); after.ResourceVersion != before.ResourceVersion {
			t.Fatalf("%s Installation was rewritten: %+v", phase, after.Status)
		}
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("final Installations created %d operations", len(created))
	}
}

// The Machine handler replaces Machine status wholesale, so every path must
// carry the installation handler's field forward.
func TestHandlerStatusWritesPreserveCurrentInstallationRef(t *testing.T) {
	s := startStack(t)
	s.server(1)
	handler := s.handler()
	for _, tt := range []struct {
		name, claim string
		phase       string
	}{
		{"allocated", "ref-allocated", "Ready"},
		{"pending for capacity", "ref-pending", "Pending"},
	} {
		claim := s.claim(tt.claim)
		current := s.get(claim)
		current.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: "install-current"}
		if err := s.public.Status().Update(s.ctx, current); err != nil {
			t.Fatal(err)
		}
		drive(t, s.ctx, handler, consumerProject, claim, 2)
		got := s.get(claim)
		assertPhase(t, got, tt.phase)
		if got.Status.CurrentInstallationRef == nil || got.Status.CurrentInstallationRef.Name != "install-current" {
			t.Fatalf("%s: currentInstallationRef = %v, want it preserved", tt.name, got.Status.CurrentInstallationRef)
		}
	}
}

func TestInstallationWaitsForAnImageThatIsNotThereYet(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	machine := i.bound("early")
	installation := i.ask(machine, imageName, "")

	i.reconcile(installation)
	assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("an Installation waiting for its image created %d operations", len(created))
	}

	i.publishImage(imageName, fleetv1.ImageAvailable)
	i.reconcile(installation)
	if got := i.current(installation); got.Status.Phase != InstallationInstalling && got.Status.Phase != InstallationReady {
		t.Fatalf("after the image arrived: %+v", got.Status)
	}
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations after the image arrived = %d, want 1", len(created))
	}
}

func TestInstallationDoesNotStartFromAnImageBeingDeleted(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	machine := i.bound("deleting")
	deleting := func(c client.Client, object client.Object) {
		t.Helper()
		key := client.ObjectKeyFromObject(object)
		if err := c.Get(i.ctx, key, object); err != nil {
			t.Fatal(err)
		}
		object.SetFinalizers([]string{"example.com/held"})
		if err := c.Update(i.ctx, object); err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(i.ctx, object); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(i.ctx, key, object); err != nil || object.GetDeletionTimestamp().IsZero() {
			t.Fatalf("%s is not being deleted: %v", key, err)
		}
	}
	image := func(namespace, name string) *fleetv1.MachineImage {
		return &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}
	for _, tt := range []struct {
		name   string
		delete func()
		phase  string
		reason string
		status metav1.ConditionStatus
	}{
		{"source", func() { deleting(i.admin, image(providerNamespace, "source")) }, InstallationFailed, catalog.ReasonImageWithdrawn, metav1.ConditionFalse},
		{"record", func() {
			var records fleetv1.MachineImagePublicationList
			if err := i.admin.List(i.ctx, &records, client.InNamespace(providerNamespace)); err != nil {
				t.Fatal(err)
			}
			for index := range records.Items {
				if records.Items[index].Spec.Source.Name == "record" {
					deleting(i.admin, &records.Items[index])
				}
			}
		}, InstallationFailed, catalog.ReasonImageNotEntitled, metav1.ConditionFalse},
		{"copy", func() { deleting(i.public, image("default", "copy")) }, InstallationPending, "Delayed", metav1.ConditionUnknown},
	} {
		i.publishImage(tt.name, fleetv1.ImageAvailable)
		tt.delete()
		installation := i.ask(machine, tt.name, "")
		i.reconcile(installation)
		assertInstallation(t, i.current(installation), tt.phase, tt.reason, tt.reason, tt.status)
		if created := i.operations(); len(created) != 0 {
			t.Fatalf("%s: an image being deleted created %d operations", tt.name, len(created))
		}
	}
}

func TestInstallationWaitsForAPublicationBeingWritten(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	machine := i.bound("publishing")
	s.create(&fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: imageName, Namespace: providerNamespace}, Spec: fleetv1.MachineImageSpec{
		Availability: fleetv1.ImageAvailable,
		Definition:   &fleetv1.ImageDefinition{DisplayName: imageDisplayName, BuildDate: imageBuildDate, Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest},
	}})
	copied := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: imageName}, Spec: fleetv1.MachineImageSpec{Source: &fleetv1.SourceReference{PublisherRef: i.handler.Images.Publisher, Name: imageName}}}
	if err := i.public.Create(i.ctx, copied); err != nil {
		t.Fatal(err)
	}
	installation := i.ask(machine, imageName, "")

	i.reconcile(installation)
	assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)

	if err := i.handler.Images.Publish(i.ctx, i.admin, manager.ProjectConsumer(consumerProject, i.public), "default", imageName); err != nil {
		t.Fatal(err)
	}
	i.reconcile(installation)
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations once the publication was recorded = %d, want 1", len(created))
	}
}

func TestInstallationWaitsWhileTheImageCheckCannotComplete(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("unchecked")
	answer := catalog.ErrAuthorizationUnavailable
	i.handler.Images.Authorize = func(context.Context, *fleetv1.Installation, *fleetv1.MachineImage, *fleetv1.MachineImage) error {
		return answer
	}
	installation := i.ask(machine, imageName, "")

	request := manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
	out := i.handler.ReconcileEvent(i.ctx, request)
	if inProgress := (manager.InProgressError{}); !errors.As(out.RetryError, &inProgress) {
		t.Fatalf("retry = %v, want the check retried", out.RetryError)
	}
	assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)

	answer = nil
	i.reconcile(installation)
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations once the check completed = %d, want 1", len(created))
	}
}

func TestInstallationWaitsForAPredecessorStillInstalling(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("reinstalled")
	first := i.ask(machine, imageName, "")
	i.reconcile(first)
	second := i.ask(machine, imageName, first.Name)

	i.reconcile(second)
	assertInstallation(t, i.current(second), InstallationPending, "PredecessorInstalling", "PredecessorInstalling", metav1.ConditionUnknown)
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations while the predecessor installs = %d, want 1", len(created))
	}

	s.until("the predecessor is Ready", func() bool {
		i.reconcile(first)
		return i.current(first).Status.Phase == InstallationReady
	})
	i.reconcile(second)
	if got := i.current(second); got.Status.Phase != InstallationInstalling && got.Status.Phase != InstallationReady {
		t.Fatalf("after the predecessor finished: %+v", got.Status)
	}
	if created := i.operations(); len(created) != 2 {
		t.Fatalf("operations after the predecessor finished = %d, want 2", len(created))
	}
}

func TestInstallationFailsForAPredecessorThatCanNoLongerMatch(t *testing.T) {
	s := startStack(t)
	s.server(1)
	i := s.installer()
	i.publishImage(imageName, fleetv1.ImageAvailable)
	machine := i.bound("mismatched")
	elsewhere := i.ask(&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "other-machine"}}, imageName, "")
	failed := i.ask(machine, imageName, "")
	failed.Status.Phase = InstallationFailed
	if err := i.public.Status().Update(i.ctx, failed); err != nil {
		t.Fatal(err)
	}
	for _, predecessor := range []string{"absent", elsewhere.Name, failed.Name} {
		installation := i.ask(machine, imageName, predecessor)
		i.reconcile(installation)
		assertInstallation(t, i.current(installation), InstallationFailed, "PredecessorMismatch", "PredecessorMismatch", metav1.ConditionFalse)
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("mismatched predecessors created %d operations", len(created))
	}
}
