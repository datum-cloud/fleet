package creatorwebhook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// TestStandaloneCreatorPolicyAgainstAPIServer applies the packaged standalone
// creator policy, which enforces the webhook's rule on a plain cluster.
func TestStandaloneCreatorPolicyAgainstAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	root := filepath.Join("..", "..", "..")
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(root, "config", "components", "device-operations", "crds")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, admissionregistrationv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "config", "standalone", "site.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	applied := 0
	for _, document := range bytes.Split(data, []byte("\n---\n")) {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(document, &meta); err != nil {
			t.Fatal(err)
		}
		var object client.Object
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			object = &admissionregistrationv1.ValidatingAdmissionPolicy{}
		case "ValidatingAdmissionPolicyBinding":
			object = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		default:
			continue
		}
		if err := yaml.UnmarshalStrict(document, object); err != nil {
			t.Fatal(err)
		}
		if err := admin.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
		applied++
	}
	if applied != 2 {
		t.Fatalf("the standalone site must package the creator policy and its binding, found %d objects", applied)
	}
	actor := func(name, uid string) client.Client {
		cfg := rest.CopyConfig(config)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: name, UID: uid, Groups: []string{"system:masters"}}
		api, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	power := func(creator ops.Creator) *ops.DevicePowerOperation {
		return &ops.DevicePowerOperation{ObjectMeta: metav1.ObjectMeta{GenerateName: "power-", Namespace: "default"}, Spec: ops.DevicePowerOperationSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: creator, DeviceRef: ops.DeviceReference{Name: "server-example-001"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "service"}}},
			Action:            ops.PowerOn, ExpectedSystemUUID: "00000000-0000-4000-8000-000000000001",
		}}
	}
	staff := actor("staff-example", "staff-example-uid")
	// Some credentials, such as client certificates, carry no UID.
	service := actor("service-example", "")
	ctx := context.Background()
	// The policy may take a moment to engage.
	deadline := time.Now().Add(15 * time.Second)
	for !apierrors.IsInvalid(staff.Create(ctx, power(ops.Creator{Username: "probe", UID: "probe"}), client.DryRunAll)) {
		if time.Now().After(deadline) {
			t.Fatal("creator policy did not engage")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cases := map[string]struct {
		caller  client.Client
		creator ops.Creator
		allowed bool
	}{
		"a caller with a UID naming itself":     {staff, ops.Creator{Username: "staff-example", UID: "staff-example-uid"}, true},
		"a caller with a UID forging it":        {staff, ops.Creator{Username: "staff-example", UID: "forged"}, false},
		"a caller with a UID omitting it":       {staff, ops.Creator{Username: "staff-example"}, false},
		"a caller without a UID naming itself":  {service, ops.Creator{Username: "service-example"}, true},
		"a caller without a UID adding one":     {service, ops.Creator{Username: "service-example", UID: "forged"}, false},
		"a caller without a UID naming another": {service, ops.Creator{Username: "staff-example"}, false},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			err := test.caller.Create(ctx, power(test.creator), client.DryRunAll)
			if test.allowed && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !test.allowed && !apierrors.IsInvalid(err) {
				t.Fatalf("not refused by the policy: %v", err)
			}
		})
	}

	// Only a session's creator, matched by username, may change its spec,
	// which the CRD lets change only by a stop request.
	sessionCreator := ops.Creator{Username: "staff-example", UID: "staff-example-uid"}
	created := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: "alloc-example-session-1", Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
		OperationEnvelope: ops.OperationEnvelope{Creator: sessionCreator, DeviceRef: ops.DeviceReference{Name: "server-example-001"}, Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-example"}}},
		Sequence:          1, Profile: ops.ProfilePower, ClientPublicKey: "ed25519:" + strings.Repeat("A", 43) + "=", TTL: metav1.Duration{Duration: time.Hour},
	}}
	if err := staff.Create(ctx, created); err != nil {
		t.Fatal(err)
	}
	stopBy := func(caller client.Client) error {
		stopping := created.DeepCopyObject().(*ops.DeviceManagementSession)
		stopping.Spec.StopRequested = true
		return caller.Update(ctx, stopping, client.DryRunAll)
	}
	if err := stopBy(service); !apierrors.IsInvalid(err) {
		t.Fatalf("another caller's stop request was not refused by the policy: %v", err)
	}
	if err := stopBy(actor("staff-example", "a-new-token-uid")); err != nil {
		t.Fatalf("the creator's stop request under another UID was refused: %v", err)
	}
	labelled := created.DeepCopyObject().(*ops.DeviceManagementSession)
	labelled.Labels = map[string]string{"example.test/touched": "true"}
	if err := service.Update(ctx, labelled, client.DryRunAll); err != nil {
		t.Fatalf("another caller's update that keeps the spec was refused: %v", err)
	}

	// An installation that names a bootstrap Secret needs get on every
	// Secret in its namespace, as the webhook's review asks.
	grant := func(name string, rule rbacv1.PolicyRule, subjects ...rbacv1.Subject) {
		if err := admin.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Rules: []rbacv1.PolicyRule{rule}}); err != nil {
			t.Fatal(err)
		}
		if err := admin.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}, Subjects: subjects}); err != nil {
			t.Fatal(err)
		}
	}
	group := func(name string) rbacv1.Subject {
		return rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "Group", Name: name}
	}
	grant("installation-operator", rbacv1.PolicyRule{APIGroups: []string{ops.GroupVersion.Group}, Resources: []string{"deviceinstallations"}, Verbs: []string{"create"}}, group("installers"))
	grant("secret-reader", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}}, group("fleet-install-operators"))
	grant("one-secret-reader", rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{"edge-worker-cloud-init"}, Verbs: []string{"get"}}, rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: "User", Name: "single"})
	installer := func(name string, groups ...string) client.Client {
		cfg := rest.CopyConfig(config)
		cfg.Impersonate = rest.ImpersonationConfig{UserName: name, UID: name + "-uid", Groups: append([]string{"installers"}, groups...)}
		api, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	install := func(name string, ref *ops.BootstrapSecretReference) *ops.DeviceInstallation {
		return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: "server-example-install-", Namespace: "default"}, Spec: ops.DeviceInstallationSpec{
			OperationEnvelope:  ops.OperationEnvelope{Creator: ops.Creator{Username: name, UID: name + "-uid"}, DeviceRef: ops.DeviceReference{Name: "server-example-001"}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "service"}}},
			Image:              ops.ImageInput{Name: "example-os", Digest: "sha256:" + strings.Repeat("a", 64), FirmwareModes: []string{"UEFI"}},
			BootstrapSecretRef: ref, BootInterface: "eno1", TargetDisks: []string{"serial:S5XXNA0R123456"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
		}}
	}
	named := &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
	denied := `the creator needs get on every Secret in namespace "default" to name one on an installation; a grant on one Secret is not enough; ask for Secret read across the project`
	for name, test := range map[string]struct {
		caller  client.Client
		creator string
		ref     *ops.BootstrapSecretReference
		allowed bool
	}{
		"a reader of every Secret through a group": {installer("member", "fleet-install-operators"), "member", named, true},
		"a reader of that one Secret":              {installer("single"), "single", named, false},
		"a caller with no Secret read":             {installer("nobody"), "nobody", named, false},
		"a caller naming no Secret":                {installer("nobody"), "nobody", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := test.caller.Create(ctx, install(test.creator, test.ref), client.DryRunAll)
			if test.allowed && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !test.allowed && (!apierrors.IsForbidden(err) || !strings.Contains(err.Error(), denied)) {
				t.Fatalf("not refused by the policy: %v", err)
			}
		})
	}
}
