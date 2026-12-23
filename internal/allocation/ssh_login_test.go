package allocation

import (
	"context"
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sshkeys"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// exampleKey is a synthetic key: its 32 bytes are all "A".
const exampleKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"

// loginSites answers for its site whether it carries SSH keys and whether SSH
// to it was tested.
type loginSites struct {
	custody.Sites
	carries, tested  bool
	unknown          bool
	unread, untested error
}

func (s loginSites) DeliveryMethods(ctx context.Context, site string, device *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	if s.unknown {
		return nil, false, nil
	}
	return s.Sites.DeliveryMethods(ctx, site, device)
}
func (s loginSites) PublicUserData(context.Context, string, *inventory.Device) (bool, error) {
	return s.carries, s.unread
}
func (s loginSites) InternetSSH(context.Context, string, *inventory.Device) (bool, error) {
	return s.tested, s.untested
}

// TestSSHKeysAreCheckedBeforeAnythingIsCreated refuses, or waits, with no
// DeviceInstallation left behind, then installs the keys, and finds that
// operation again whatever the site reports by then.
func TestSSHKeysAreCheckedBeforeAnythingIsCreated(t *testing.T) {
	env, _, allocation := unverified(t)
	sites := env.allocator.Sites
	ready := loginSites{Sites: sites, carries: true, tested: true}
	takesKeys := image()
	takesKeys.Definition.HTTPSInstall = &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	takesKeys.Definition.BootstrapFormats = []string{fleetv1.BootstrapNoCloud}
	takesKeys.Definition.LoginUser = "debian"
	noFormat, noUser := takesKeys, takesKeys
	noFormat.Definition.BootstrapFormats, noUser.Definition.LoginUser = nil, ""
	unreachable := errors.New("unreachable")

	for name, test := range map[string]struct {
		sites  loginSites
		image  catalog.Image
		key    string
		reason string
		waits  error
	}{
		"a bad key":                       {ready, takesKeys, "ssh-dss AAAA", sshkeys.ReasonInvalid, nil},
		"an image that reads no data":     {ready, noFormat, exampleKey, catalog.ReasonImageIncompatible, nil},
		"an image with no login user":     {ready, noUser, exampleKey, catalog.ReasonImageIncompatible, nil},
		"a site that drops the keys":      {loginSites{Sites: sites, tested: true}, takesKeys, exampleKey, custody.ReasonBootstrapUnsupported, nil},
		"a site nobody tested":            {loginSites{Sites: sites, carries: true}, takesKeys, exampleKey, ReasonSSHLoginUnavailable, nil},
		"a site that has not reported":    {loginSites{Sites: sites, unknown: true}, takesKeys, exampleKey, "", ErrDeliveryUnknown},
		"a site not asked about the data": {loginSites{Sites: sites, unread: unreachable}, takesKeys, exampleKey, "", ErrSiteUnreachable},
		"a site not asked about SSH":      {loginSites{Sites: sites, carries: true, untested: unreachable}, takesKeys, exampleKey, "", ErrSiteUnreachable},
	} {
		env.allocator.Sites = test.sites
		installation := env.installation(1, "with-keys", "")
		installation.Spec.BootstrapConfigRef, installation.Spec.SSHAuthorizedKeys = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}, []string{test.key}
		_, err := env.allocator.Install(env.ctx, allocation, Installation{Installation: installation, Image: test.image})
		refusal := (*catalog.Refusal)(nil)
		if test.waits != nil {
			if !errors.Is(err, test.waits) || errors.As(err, &refusal) {
				t.Errorf("%s: %v", name, err)
			}
		} else if !errors.As(err, &refusal) || refusal.Wait || refusal.Reason != test.reason || !strings.Contains(refusal.Message, "Nothing was installed.") {
			t.Errorf("%s: %v", name, err)
		}
		var list ops.DeviceInstallationList
		if err := env.admin.List(env.ctx, &list, client.InNamespace(namespace)); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) != 0 || len(allocation.Status.BootClaims) != 0 {
			t.Fatalf("%s: left %d operations and %d boot claims", name, len(list.Items), len(allocation.Status.BootClaims))
		}
	}

	env.allocator.Sites = ready
	for name, spec := range map[string]fleetv1.InstallationSpec{
		"keys alone":     {SSHAuthorizedKeys: []string{exampleKey}},
		"the name alone": {BootstrapConfigRef: &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}},
	} {
		half := env.installation(1, "with-keys", "")
		half.Spec.BootstrapConfigRef, half.Spec.SSHAuthorizedKeys = spec.BootstrapConfigRef, spec.SSHAuthorizedKeys
		refusal := (*catalog.Refusal)(nil)
		if _, err := env.allocator.Install(env.ctx, allocation, Installation{Installation: half, Image: takesKeys}); !errors.As(err, &refusal) || refusal.Reason != sshkeys.ReasonInvalid {
			t.Fatalf("%s: %v", name, err)
		}
	}
	installation := env.installation(1, "with-keys", "")
	installation.Spec.BootstrapConfigRef, installation.Spec.SSHAuthorizedKeys = &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}, []string{exampleKey + " alice@example.com"}
	request := Installation{Installation: installation, Image: takesKeys}
	operation, err := env.allocator.Install(env.ctx, allocation, request)
	if err != nil {
		t.Fatal(err)
	}
	if want := "#cloud-config\nssh_authorized_keys:\n    - " + exampleKey + "\n"; operation.Spec.PublicUserData != want || operation.Annotations[ops.AnnotationLoginUser] != "debian" {
		t.Fatalf("operation = %q, %v", operation.Spec.PublicUserData, operation.Annotations)
	}
	env.allocator.Sites = loginSites{Sites: sites}
	if again, err := env.allocator.Install(env.ctx, allocation, request); err != nil || again.UID != operation.UID {
		t.Fatalf("a retry after the site's report changed: %v", err)
	}
}

// TestAnInstallationWithoutSSHKeysNeedsNoReport installs where no site reports
// anything about SSH, and records nothing about a login.
func TestAnInstallationWithoutSSHKeysNeedsNoReport(t *testing.T) {
	env, _, allocation := unverified(t)
	env.allocator.Sites = loginSites{Sites: env.allocator.Sites, unread: errors.New("asked"), untested: errors.New("asked")}
	plain := image()
	plain.Definition.HTTPSInstall = &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
	operation, err := env.allocator.Install(env.ctx, allocation, Installation{Installation: env.installation(1, "no-keys", ""), Image: plain})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := operation.Annotations[ops.AnnotationLoginUser]; ok || operation.Spec.PublicUserData != "" {
		t.Fatalf("operation = %+v", operation)
	}
}
