package staging

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/manager"
)

// The first and last address of each refused range is refused, and its
// neighbours outside every range are not.
func TestOnlyAPublicAddressIsShown(t *testing.T) {
	for _, prefix := range notPublic {
		first := prefix.Masked().Addr()
		if first != prefix.Addr() {
			t.Errorf("%s is not written as its first address", prefix)
		}
		last := lastAddress(prefix)
		for _, address := range []netip.Addr{first, last} {
			if publicAddress(address) {
				t.Errorf("%s of %s counts as public", address, prefix)
			}
		}
		for _, address := range []netip.Addr{first.Prev(), last.Next()} {
			inside := !address.IsValid()
			for _, other := range notPublic {
				inside = inside || other.Contains(address)
			}
			if !inside && !publicAddress(address) {
				t.Errorf("%s, beside %s, does not count as public", address, prefix)
			}
		}
	}
	for _, text := range []string{"::", "::1", "fe80::1", "fe80::1%eth0", "fc00::1", "fd00::1", "ff02::1", "100::1", "64:ff9b::808:808", "5f00::1", "::ffff:192.0.2.1", "::ffff:10.0.0.1"} {
		if publicAddress(netip.MustParseAddr(text)) {
			t.Errorf("%s counts as public", text)
		}
	}
	// The address after a documentation range, as an IPv4-mapped one.
	mapped := netip.AddrFrom16(lastAddress(netip.MustParsePrefix("203.0.113.0/24")).Next().As16())
	if publicAddress(netip.Addr{}) || !publicAddress(netip.MustParseAddr(loginAddress)) || !publicAddress(mapped) {
		t.Error("no address, or a public one, is taken for the other")
	}
}

func lastAddress(prefix netip.Prefix) netip.Addr {
	bytes := prefix.Masked().Addr().AsSlice()
	for bit := prefix.Bits(); bit < len(bytes)*8; bit++ {
		bytes[bit/8] |= 0x80 >> (bit % 8)
	}
	last, _ := netip.AddrFromSlice(bytes)
	return last
}

func TestTheReportedLoginComesFromTheOperation(t *testing.T) {
	operation := func(user, data, from string) *ops.DeviceInstallation {
		return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{ops.AnnotationLoginUser: user}},
			Spec: ops.DeviceInstallationSpec{PublicUserData: data}, Status: ops.OperationStatus{Evidence: &runtime.RawExtension{Raw: []byte(`{"firstBoot":{"from":"` + from + `"}}`)}}}
	}
	ipv4 := lastAddress(netip.MustParsePrefix("203.0.113.0/24")).Next()
	noEvidence := operation("debian", "#cloud-config", "")
	noEvidence.Status.Evidence = nil
	for name, test := range map[string]struct {
		operation *ops.DeviceInstallation
		want      *fleetv1.InstallationLogin
	}{
		"public":      {operation("debian", "#cloud-config", loginAddress), &fleetv1.InstallationLogin{User: "debian", Address: loginAddress}},
		"mapped":      {operation("debian", "#cloud-config", netip.AddrFrom16(ipv4.As16()).String()), &fleetv1.InstallationLogin{User: "debian", Address: ipv4.String()}},
		"not public":  {operation("debian", "#cloud-config", "192.0.2.10"), &fleetv1.InstallationLogin{User: "debian"}},
		"not an IP":   {operation("debian", "#cloud-config", "server.example.com"), &fleetv1.InstallationLogin{User: "debian"}},
		"no evidence": {noEvidence, &fleetv1.InstallationLogin{User: "debian"}},
		"no keys":     {operation("debian", "", loginAddress), nil},
		"no user":     {operation("", "#cloud-config", loginAddress), nil},
		"not a user":  {operation("debian;reboot", "#cloud-config", loginAddress), nil},
	} {
		got := reportedLogin(test.operation)
		if (got == nil) != (test.want == nil) || (got != nil && *got != *test.want) {
			t.Errorf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

// loggedIn installs with keys and returns the Machine and its Ready
// Installation, which shows the login and the address.
func (i *installer) loggedIn(name string) (*fleetv1.Machine, *fleetv1.Installation) {
	i.t.Helper()
	i.publishSSHImage(imageName, nil)
	machine := i.bound(name)
	_, pasted := sshKey(i.t)
	ready := i.run(i.askWithKeys(machine, imageName, pasted))
	i.wantLogin(ready, &fleetv1.InstallationLogin{User: "debian", Address: loginAddress})
	return machine, ready
}

// wantLogin fails unless the Installation is Ready with this login and the
// message that goes with it.
func (i *installer) wantLogin(installation *fleetv1.Installation, want *fleetv1.InstallationLogin) {
	i.t.Helper()
	got := i.current(installation)
	if got.Status.Phase != InstallationReady || got.Status.Disk != fleetv1.DiskInstalled {
		i.t.Fatalf("status = %+v", got.Status)
	}
	if login := got.Status.Login; (login == nil) != (want == nil) || (login != nil && *login != *want) {
		i.t.Fatalf("login = %+v, want %+v", login, want)
	}
	if ready := apiMeta.FindStatusCondition(got.Status.Conditions, "Ready"); ready == nil || ready.Status != metav1.ConditionTrue || ready.Message != readyMessage(want) {
		i.t.Fatalf("Ready = %+v", ready)
	}
}

func TestAnAddressThatIsNotPublicIsNotShown(t *testing.T) {
	s, i, _, worker := sshStack(t)
	worker.from = "192.0.2.22"
	i.publishSSHImage(imageName, nil)
	_, pasted := sshKey(t)
	machine := i.bound("private")
	ready := i.run(i.askWithKeys(machine, imageName, pasted))
	i.wantLogin(ready, &fleetv1.InstallationLogin{User: "debian"})

	// The message told the customer to ask for the address. That goes too.
	i.markTaken(machine, allocation.ConditionReclaimed, fleetv1.AllocationReleasing)
	if out := s.handlerFor(i.public, i.project).ReconcileEvent(i.ctx, projectRequest(i.project, machine)); out.RetryError != nil {
		t.Fatal(out.RetryError)
	}
	i.wantLogin(ready, nil)
}

func installationRequest(installation *fleetv1.Installation) manager.ProjectRequest {
	return manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
}

// later moves the handler's clock past the interval between two questions to
// a site.
func (i *installer) later() {
	at := i.handler.now().Add(siteAskInterval)
	i.handler.Now = func() time.Time { return at }
}

// TestTheAddressGoesWhenTheSiteIsNoLongerTested also asks a site that has not
// reported and one that cannot be read, which decide nothing.
func TestTheAddressGoesWhenTheSiteIsNoLongerTested(t *testing.T) {
	s, i, _, _ := sshStack(t)
	_, ready := i.loggedIn("untested")
	shown := *ready.Status.Login

	sites := s.allocator.Sites
	for _, silent := range []*siteAnswers{{Sites: sites, unreported: true}, {Sites: sites, untested: errors.New("the site cannot be read")}} {
		s.allocator.Sites = silent
		i.later()
		for range 5 {
			i.reconcile(ready)
			i.wantLogin(ready, &shown)
		}
		if asked := silent.asked.Load(); asked != 1 {
			t.Fatalf("a silent site was asked %d times in one interval, want once", asked)
		}
	}
	s.allocator.Sites = sites
	i.reconcile(ready)

	// The site answered a moment ago, so it is not asked again yet.
	s.runner.InternetSSH = false
	i.reconcile(ready)
	i.wantLogin(ready, &shown)
	i.later()
	i.reconcile(ready)
	i.wantLogin(ready, &fleetv1.InstallationLogin{User: "debian"})

	// The address may be another server's by the time of a new test.
	s.runner.InternetSSH = true
	i.later()
	i.reconcile(ready)
	i.wantLogin(ready, &fleetv1.InstallationLogin{User: "debian"})
}

// TestAResultWaitsForTheSitesAnswer finishes an installation while the site
// is silent. A result without the address would never get it.
func TestAResultWaitsForTheSitesAnswer(t *testing.T) {
	s, i, device, _ := sshStack(t)
	i.publishSSHImage(imageName, nil)
	_, pasted := sshKey(t)
	installation := i.askWithKeys(i.bound("silent"), imageName, pasted)
	i.reconcile(installation)
	if err := s.loop.Settle(s.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	s.until("the operation succeeds", func() bool { return i.operations()[0].Status.Phase == ops.PhaseSucceeded })
	sites := s.allocator.Sites
	for _, silent := range []*siteAnswers{{Sites: sites, unreported: true}, {Sites: sites, untested: errors.New("the site cannot be read")}} {
		s.allocator.Sites = silent
		if out := i.handler.ReconcileEvent(i.ctx, installationRequest(installation)); out.RetryError == nil {
			t.Fatal("the result is not tried again")
		}
		if got := i.current(installation).Status; got.Phase != InstallationInstalling || got.Login != nil {
			t.Fatalf("status = %+v", got)
		}
	}
	s.allocator.Sites = sites
	i.reconcile(installation)
	i.wantLogin(installation, &fleetv1.InstallationLogin{User: "debian", Address: loginAddress})
}

// finishedAtASilentSite is an installation whose operation has succeeded and
// whose site does not answer. at handles it at a time after the operation
// finished, and restart does what a manager restart does to the
// handler: it forgets what it kept in memory.
func finishedAtASilentSite(t *testing.T) (s *stack, i *installer, installation *fleetv1.Installation, at func(time.Duration) manager.Outcome, restart func()) {
	t.Helper()
	s, i, device, _ := sshStack(t)
	i.publishSSHImage(imageName, nil)
	_, pasted := sshKey(t)
	installation = i.askWithKeys(i.bound("silent"), imageName, pasted)
	i.reconcile(installation)
	if err := s.loop.Settle(s.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	s.until("the operation succeeds", func() bool { return i.operations()[0].Status.Phase == ops.PhaseSucceeded })
	finished := i.operations()[0].Status.FinishedAt.Time
	s.allocator.Sites = &siteAnswers{Sites: s.allocator.Sites, unreported: true}
	at = func(after time.Duration) manager.Outcome {
		i.handler.Now = func() time.Time { return finished.Add(after) }
		return i.handler.ReconcileEvent(i.ctx, installationRequest(installation))
	}
	restart = func() {
		images := i.handler.Images
		i.handler = InstallationHandler{Handler: s.handlerFor(i.public, i.project), Images: images}
	}
	return s, i, installation, at, restart
}

// wantWait fails unless the result still waits and asks to be handled again
// when its time runs out.
func (i *installer) wantWait(installation *fleetv1.Installation, out manager.Outcome, left time.Duration) {
	i.t.Helper()
	if out.RetryError == nil || out.WakeAfter != left {
		i.t.Fatalf("outcome = %+v, want a retry and a wake after %s", out, left)
	}
	if got := i.current(installation).Status; got.Phase != InstallationInstalling || got.Login != nil {
		i.t.Fatalf("status = %+v", got)
	}
}

func TestAResultStopsWaitingForASilentSite(t *testing.T) {
	s, i, installation, at, restart := finishedAtASilentSite(t)
	i.wantWait(installation, at(0), siteAnswerWithin)
	i.wantWait(installation, at(4*time.Minute), siteAnswerWithin-4*time.Minute)

	// A restart does not start the time again.
	restart()
	i.wantWait(installation, at(6*time.Minute), siteAnswerWithin-6*time.Minute)
	i.wantWait(installation, at(siteAnswerWithin-time.Second), time.Second)
	if out := at(siteAnswerWithin); out != (manager.Outcome{}) {
		t.Fatalf("outcome = %+v", out)
	}
	user := &fleetv1.InstallationLogin{User: "debian"}
	i.wantLogin(installation, user)

	// The site answers after all. The address could be another server's by now.
	s.allocator.Sites = s.allocator.Sites.(*siteAnswers).Sites
	at(siteAnswerWithin + siteAskInterval)
	i.wantLogin(installation, user)
}

// TestAManagerStartedLateStillAsksTheSite starts the manager after the
// result's time ran out. It knows no site until its first pass over the
// servers.
func TestAManagerStartedLateStillAsksTheSite(t *testing.T) {
	s, i, installation, at, restart := finishedAtASilentSite(t)
	restart()
	i.wantWait(installation, at(time.Hour), siteAnswerGrace)
	i.wantWait(installation, at(time.Hour+siteAnswerGrace-time.Second), time.Second)
	s.allocator.Sites = s.allocator.Sites.(*siteAnswers).Sites
	at(time.Hour + siteAnswerGrace)
	i.wantLogin(installation, &fleetv1.InstallationLogin{User: "debian", Address: loginAddress})
}

// TestAReleaseDuringTheResultLeavesNoLogin starts the release after the
// handler found that the Machine holds its server and before it writes the
// login, so the release finds none to remove.
func TestAReleaseDuringTheResultLeavesNoLogin(t *testing.T) {
	s, i, device, _ := sshStack(t)
	i.publishSSHImage(imageName, nil)
	machine := i.bound("raced")
	_, pasted := sshKey(t)
	installation := i.askWithKeys(machine, imageName, pasted)
	i.reconcile(installation)
	if err := s.loop.Settle(s.ctx, device.Name); err != nil {
		t.Fatal(err)
	}
	s.until("the operation succeeds", func() bool { return i.operations()[0].Status.Phase == ops.PhaseSucceeded })
	raced := false
	i.handler.Public = interceptor.NewClient(i.public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if written, ok := object.(*fleetv1.Installation); ok && !raced && written.Status.Login != nil {
			raced = true
			if err := i.public.Delete(ctx, i.getIn(i.public, machine)); err != nil {
				t.Fatal(err)
			}
			s.handlerFor(i.public, i.project).ReconcileEvent(ctx, projectRequest(i.project, machine))
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
	i.reconcile(installation)
	if !raced {
		t.Fatal("no login was written, so this test proves nothing")
	}
	i.wantLogin(installation, nil)
}

var errWriteRefused = errors.New("the status write is refused")

// refusingInstallations is the project with every Installation status write
// refused.
func refusingInstallations(public client.Client) client.Client {
	return interceptor.NewClient(public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, name string, object client.Object, opts ...client.SubResourceUpdateOption) error {
		if _, ok := object.(*fleetv1.Installation); ok {
			return errWriteRefused
		}
		return c.SubResource(name).Update(ctx, object, opts...)
	}})
}

// TestAReleaseRemovesTheLoginFirst deletes the Machine. While the login
// cannot be removed, the allocation keeps the server.
func TestAReleaseRemovesTheLoginFirst(t *testing.T) {
	s, i, _, _ := sshStack(t)
	machine, ready := i.loggedIn("released")
	other := ready.DeepCopyObject().(*fleetv1.Installation)
	other.ObjectMeta = metav1.ObjectMeta{Namespace: ready.Namespace, Name: "of-another-machine"}
	status := other.Status
	if err := i.public.Create(i.ctx, other); err != nil {
		t.Fatal(err)
	}
	other.Status = status
	other.Status.MachineUID = "another-machine"
	if err := i.public.Status().Update(i.ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := i.public.Delete(i.ctx, i.getIn(i.public, machine)); err != nil {
		t.Fatal(err)
	}

	phase := func() string {
		held, err := i.allocator.Get(i.ctx, machineIdentity(i.project, machine))
		if err != nil || held == nil {
			t.Fatalf("allocation = %v, %v", held, err)
		}
		return held.Status.Phase
	}
	if out := s.handlerFor(refusingInstallations(i.public), i.project).ReconcileEvent(i.ctx, projectRequest(i.project, machine)); !errors.Is(out.RetryError, errWriteRefused) {
		t.Fatalf("release = %v", out.RetryError)
	}
	if got := phase(); got != fleetv1.AllocationActive {
		t.Fatalf("the allocation is %s with the login still shown", got)
	}
	i.wantLogin(ready, ready.Status.Login)

	s.handlerFor(i.public, i.project).ReconcileEvent(i.ctx, projectRequest(i.project, machine))
	i.wantLogin(ready, nil)
	if got := phase(); got == fleetv1.AllocationActive {
		t.Fatal("the release did not begin")
	}
	if got := i.current(other).Status.Login; got == nil {
		t.Fatal("another Machine's login was removed")
	}
}

// TestTheInstallationRemovesALoginItsMachineLeft handles only the Installation,
// as after an upgrade from a manager whose Machine handler removed none.
func TestTheInstallationRemovesALoginItsMachineLeft(t *testing.T) {
	_, i, _, _ := sshStack(t)
	machine, ready := i.loggedIn("left")
	i.markTaken(machine, allocation.ConditionReclaimed, fleetv1.AllocationReleasing)
	i.reconcile(ready)
	i.wantLogin(ready, nil)
}

func TestTheLoginGoesWhenTheServerIsTakenBack(t *testing.T) {
	for _, test := range []struct{ condition, phase string }{
		{allocation.ConditionReclaimed, fleetv1.AllocationReleasing},
		{allocation.ConditionRecovered, fleetv1.AllocationActive},
	} {
		t.Run(test.condition, func(t *testing.T) {
			s, i, _, _ := sshStack(t)
			machine, ready := i.loggedIn("taken-back")
			i.markTaken(machine, test.condition, test.phase)
			bound := func() string {
				return apiMeta.FindStatusCondition(i.getIn(i.public, machine).Status.Conditions, "Bound").Reason
			}

			// Only the Machine is handled. While the login cannot be removed,
			// the Machine does not say that its server was taken back.
			before := bound()
			if out := s.handlerFor(refusingInstallations(i.public), i.project).ReconcileEvent(i.ctx, projectRequest(i.project, machine)); !errors.Is(out.RetryError, errWriteRefused) {
				t.Fatalf("take-back = %v", out.RetryError)
			}
			i.wantLogin(ready, ready.Status.Login)
			if got := bound(); got != before {
				t.Fatalf("Bound = %s with the login still shown", got)
			}
			if out := s.handlerFor(i.public, i.project).ReconcileEvent(i.ctx, projectRequest(i.project, machine)); out.RetryError != nil {
				t.Fatal(out.RetryError)
			}
			i.wantLogin(ready, nil)
			if got := bound(); got == before {
				t.Fatalf("Bound = %s after the server was taken back", got)
			}
			i.reconcile(ready)
			i.wantLogin(ready, nil)
		})
	}
}

// TestAStaleCacheRemovesNoLogin hides the Machine from the consumer cache.
func TestAStaleCacheRemovesNoLogin(t *testing.T) {
	_, i, _, _ := sshStack(t)
	_, ready := i.loggedIn("cached")
	i.handler.Live = i.public
	i.handler.Public = interceptor.NewClient(i.public.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
		if _, ok := object.(*fleetv1.Machine); ok {
			key.Name = "absent"
		}
		return c.Get(ctx, key, object, opts...)
	}})
	i.reconcile(ready)
	i.wantLogin(ready, ready.Status.Login)
}

// TestAServerWithoutADeviceHasNoAddress reads the site's answer for a server
// whose Device is gone. An error would keep the Installation from Ready.
func TestAServerWithoutADeviceHasNoAddress(t *testing.T) {
	provider := fake.NewClientBuilder().WithScheme(stackScheme(t)).Build()
	held := &fleetv1.MachineAllocation{Spec: fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: "gone"}}}
	if tested, known, err := (&allocation.Allocator{Provider: provider, Namespace: providerNamespace}).InternetSSHTested(t.Context(), held); tested || !known || err != nil {
		t.Fatalf("tested %t, known %t, %v", tested, known, err)
	}
}
