package v1alpha1

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

const (
	endpointNamespace = "fleet-boot-https"
	endpointUsername  = "system:serviceaccount:fleet-boot-https:fleet-boot-https"
)

var componentRoot = filepath.Join("..", "..", "..", "..", "config", "components", "boot-windows")

func hex(char string, n int) string { return strings.Repeat(char, n) }

func at(minutes int) metav1.Time {
	return metav1.NewTime(time.Date(2026, 1, 2, 3, minutes, 0, 0, time.UTC))
}

// installWindow is a valid install window. Every value is synthetic.
func installWindow(name string) *BootWindow {
	return &BootWindow{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: endpointNamespace}, Spec: BootWindowSpec{
		Purpose:           PurposeInstall,
		DeviceRef:         DeviceReference{APIGroup: DeviceAPIGroup, Kind: DeviceKind, Namespace: "provider-example", Name: "server-example-001"},
		Operation:         "deviceinstallation.install-example.3",
		Fence:             3,
		MACs:              []string{"02:00:00:00:00:01", "02:00:00:00:00:02"},
		ImageDigest:       "sha256:" + hex("a", 64),
		OpenedAt:          at(0),
		FetchExpires:      at(10),
		ReportExpires:     at(40),
		RequireDiskBoot:   true,
		RequestDigest:     "sha256:" + hex("b", 64),
		BootSecretSHA256:  hex("c", 64),
		CapabilitySHA256:  hex("d", 64),
		ReportTokenSHA256: hex("e", 64),
	}}
}

// fullStatus sets every status field of an install window that reported.
func fullStatus() BootWindowStatus {
	stamp := func(minutes int) *metav1.Time { t := at(minutes); return &t }
	return BootWindowStatus{
		Source:      "192.0.2.10",
		Served:      Served{Loader: true, Script: true, Vmlinuz: true, Initrd: true, Config: true},
		ConfigTaken: true,
		Installer:   &InstallerStatus{State: InstallerWritten, Bootstrap: "sha256:" + hex("f", 64), LastStatusAt: stamp(5)},
		ReportPhase: ReportPhaseDiskBootObserved,
		Report: &AcceptedReport{SystemUUID: "00000000-0000-4000-8000-000000000001", RootDiskSerial: "SERIAL-EXAMPLE-1", ImageDigest: "sha256:" + hex("1", 64),
			BootMode: "UEFI", BootID: "00000000-0000-4000-8000-000000000002", ReceivedAt: at(20), From: "192.0.2.10"},
		Duplicates: 1,
		Rejected:   MaxRejectedReports,
		Closed:     true,
		ClosedAt:   stamp(21),
	}
}

func applyPolicy(t *testing.T, admin client.Client) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(componentRoot, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range bytes.Split(data, []byte("\n---\n")) {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(document, &meta); err != nil {
			t.Fatal(err)
		}
		var object client.Object = &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if meta.Kind == "ValidatingAdmissionPolicyBinding" {
			object = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		}
		if err := yaml.UnmarshalStrict(document, object); err != nil {
			t.Fatal(err)
		}
		if err := admin.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBootWindowAgainstAPIServer installs the packaged CRD and checks what
// the API server accepts, then applies the packaged policy and checks who
// may write.
func TestBootWindowAgainstAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	// The component's kustomization is not a CRD; envtest skips it.
	environment := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{Paths: []string{filepath.Join(componentRoot, "crd.yaml")}, ErrorIfPathMissing: true}}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, admissionregistrationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: endpointNamespace}}); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: endpointNamespace, Name: "0123456789abcdef"}

	t.Run("a valid window is accepted and read back as written", func(t *testing.T) {
		window := installWindow(key.Name)
		if err := admin.Create(ctx, window); err != nil {
			t.Fatal(err)
		}
		var stored BootWindow
		if err := admin.Get(ctx, key, &stored); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(stored.Spec, installWindow(key.Name).Spec) {
			t.Fatalf("stored spec %+v", stored.Spec)
		}
		if !equality.Semantic.DeepEqual(stored.Status, BootWindowStatus{}) {
			t.Fatalf("a new window has no status, got %+v", stored.Status)
		}
	})

	t.Run("a create cannot set status", func(t *testing.T) {
		window := installWindow("00000000000000a0")
		window.Status = fullStatus()
		if err := admin.Create(ctx, window); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(window.Status, BootWindowStatus{}) {
			t.Fatalf("status was stored at create: %+v", window.Status)
		}
	})

	t.Run("a burn-in window is accepted", func(t *testing.T) {
		window := installWindow("00000000000000b0")
		window.Spec.Purpose, window.Spec.RequireDiskBoot = PurposeBurnIn, false
		if err := admin.Create(ctx, window); err != nil {
			t.Fatal(err)
		}
		heartbeat := at(6)
		window.Status = BootWindowStatus{Source: "192.0.2.11", BurnIn: &BurnInStatus{State: BurnInRunning, RunStartedAt: &heartbeat, LastStatusAt: &heartbeat, ReportReceivedAt: &heartbeat, From: "192.0.2.11",
			Report: &BurnInVerdict{Result: BurnInResultPassed, SystemUUID: "00000000-0000-4000-8000-000000000001", CPUs: 8, TestedBytes: 1 << 30, Passes: 2}}}
		want := window.DeepCopy().Status
		if err := admin.Status().Update(ctx, window); err != nil {
			t.Fatal(err)
		}
		var stored BootWindow
		if err := admin.Get(ctx, client.ObjectKeyFromObject(window), &stored); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(stored.Status, want) {
			t.Fatalf("stored status %+v, want %+v", stored.Status, want)
		}
	})

	t.Run("spec is immutable", func(t *testing.T) {
		changes := map[string]func(*BootWindowSpec){
			"purpose":           func(s *BootWindowSpec) { s.Purpose, s.RequireDiskBoot = PurposeBurnIn, false },
			"device":            func(s *BootWindowSpec) { s.DeviceRef.Name = "server-example-002" },
			"operation":         func(s *BootWindowSpec) { s.Operation = "deviceinstallation.other-example.3" },
			"fence":             func(s *BootWindowSpec) { s.Fence++ },
			"macs":              func(s *BootWindowSpec) { s.MACs = s.MACs[:1] },
			"imageDigest":       func(s *BootWindowSpec) { s.ImageDigest = "sha256:" + hex("9", 64) },
			"openedAt":          func(s *BootWindowSpec) { s.OpenedAt = at(1) },
			"fetchExpires":      func(s *BootWindowSpec) { s.FetchExpires = at(11) },
			"reportExpires":     func(s *BootWindowSpec) { s.ReportExpires = at(59) },
			"requireDiskBoot":   func(s *BootWindowSpec) { s.RequireDiskBoot = false },
			"requestDigest":     func(s *BootWindowSpec) { s.RequestDigest = "sha256:" + hex("9", 64) },
			"bootSecretSHA256":  func(s *BootWindowSpec) { s.BootSecretSHA256 = hex("9", 64) },
			"capabilitySHA256":  func(s *BootWindowSpec) { s.CapabilitySHA256 = hex("9", 64) },
			"reportTokenSHA256": func(s *BootWindowSpec) { s.ReportTokenSHA256 = hex("9", 64) },
		}
		if fields := reflect.TypeFor[BootWindowSpec]().NumField(); fields != len(changes) {
			t.Fatalf("the spec has %d fields and %d are checked", fields, len(changes))
		}
		for field, change := range changes {
			var window BootWindow
			if err := admin.Get(ctx, key, &window); err != nil {
				t.Fatal(err)
			}
			change(&window.Spec)
			if err := admin.Update(ctx, &window); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "a window's spec never changes") {
				t.Fatalf("a changed %s was not refused as immutable: %v", field, err)
			}
		}
	})

	t.Run("a status update stores status and does not change spec", func(t *testing.T) {
		var window BootWindow
		if err := admin.Get(ctx, key, &window); err != nil {
			t.Fatal(err)
		}
		window.Status = fullStatus()
		// The status subresource ignores a spec sent with it.
		window.Spec.Fence = 99
		if err := admin.Status().Update(ctx, &window); err != nil {
			t.Fatal(err)
		}
		var stored BootWindow
		if err := admin.Get(ctx, key, &stored); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(stored.Spec, installWindow(key.Name).Spec) {
			t.Fatalf("a status update changed spec: %+v", stored.Spec)
		}
		if !equality.Semantic.DeepEqual(stored.Status, fullStatus()) {
			t.Fatalf("stored status %+v, want %+v", stored.Status, fullStatus())
		}
		if stored.Generation != 1 {
			t.Fatalf("a status update raised the generation to %d", stored.Generation)
		}
	})

	t.Run("an update of the window does not change status", func(t *testing.T) {
		var window BootWindow
		if err := admin.Get(ctx, key, &window); err != nil {
			t.Fatal(err)
		}
		window.Status = BootWindowStatus{}
		window.Labels = map[string]string{"example": "label"}
		if err := admin.Update(ctx, &window); err != nil {
			t.Fatal(err)
		}
		if err := admin.Get(ctx, key, &window); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(window.Status, fullStatus()) {
			t.Fatalf("an update of the window changed status: %+v", window.Status)
		}
	})

	t.Run("status keeps what is settled", func(t *testing.T) {
		for name, change := range map[string]func(*BootWindowStatus){
			"another source":      func(s *BootWindowStatus) { s.Source = "192.0.2.99" },
			"no source":           func(s *BootWindowStatus) { s.Source = "" },
			"reopened":            func(s *BootWindowStatus) { s.Closed, s.ClosedAt = false, nil },
			"another report":      func(s *BootWindowStatus) { s.Report.RootDiskSerial = "SERIAL-EXAMPLE-2" },
			"no report":           func(s *BootWindowStatus) { s.Report = nil },
			"too many duplicates": func(s *BootWindowStatus) { s.Duplicates = MaxDuplicateReports + 1 },
			"too many rejected":   func(s *BootWindowStatus) { s.Rejected = MaxRejectedReports + 1 },
			"a negative counter":  func(s *BootWindowStatus) { s.Rejected = -1 },
			"an unknown phase":    func(s *BootWindowStatus) { s.ReportPhase = "disk-boot-observed" },
			"an unknown state":    func(s *BootWindowStatus) { s.Installer.State = "written" },
			"a bad status code":   func(s *BootWindowStatus) { s.Installer.Code = "Not A Code" },
			"a bad bootstrap":     func(s *BootWindowStatus) { s.Installer.Bootstrap = hex("f", 64) },
			"a bad system UUID":   func(s *BootWindowStatus) { s.Report.SystemUUID = "not-a-uuid" },
			"a bad boot mode":     func(s *BootWindowStatus) { s.Report.BootMode = "Legacy" },
			"a bad disk serial":   func(s *BootWindowStatus) { s.Report.RootDiskSerial = "serial with spaces" },
			"a bad report digest": func(s *BootWindowStatus) { s.Report.ImageDigest = hex("1", 64) },
		} {
			var window BootWindow
			if err := admin.Get(ctx, key, &window); err != nil {
				t.Fatal(err)
			}
			change(&window.Status)
			if err := admin.Status().Update(ctx, &window); !apierrors.IsInvalid(err) {
				t.Fatalf("%s was not refused: %v", name, err)
			}
		}
		open := installWindow("00000000000000c0")
		if err := admin.Create(ctx, open); err != nil {
			t.Fatal(err)
		}
		closedAt := at(21)
		open.Status.ClosedAt = &closedAt
		if err := admin.Status().Update(ctx, open); !apierrors.IsInvalid(err) {
			t.Fatalf("a closing time on an open window was not refused: %v", err)
		}
	})

	t.Run("required fields and formats are enforced", func(t *testing.T) {
		cases := map[string]func(*BootWindow){
			"a name that is not a window key":      func(w *BootWindow) { w.Name = "install-example" },
			"a name longer than a window key":      func(w *BootWindow) { w.Name = "0123456789abcdef0" },
			"an uppercase window key":              func(w *BootWindow) { w.GenerateName, w.Name = "", "0123456789ABCDEF" },
			"no purpose":                           func(w *BootWindow) { w.Spec.Purpose = "" },
			"a purpose outside the enum":           func(w *BootWindow) { w.Spec.Purpose = "install" },
			"a burn-in that requires a disk boot":  func(w *BootWindow) { w.Spec.Purpose = PurposeBurnIn },
			"no device API group":                  func(w *BootWindow) { w.Spec.DeviceRef.APIGroup = "" },
			"another device API group":             func(w *BootWindow) { w.Spec.DeviceRef.APIGroup = "metal.datumapis.com" },
			"another device kind":                  func(w *BootWindow) { w.Spec.DeviceRef.Kind = "Machine" },
			"no device namespace":                  func(w *BootWindow) { w.Spec.DeviceRef.Namespace = "" },
			"no device name":                       func(w *BootWindow) { w.Spec.DeviceRef.Name = "" },
			"a device name that is not a DNS name": func(w *BootWindow) { w.Spec.DeviceRef.Name = "Server_Example" },
			"no operation":                         func(w *BootWindow) { w.Spec.Operation = "" },
			"a fence of zero":                      func(w *BootWindow) { w.Spec.Fence = 0 },
			"no MACs":                              func(w *BootWindow) { w.Spec.MACs = nil },
			"an empty MAC list":                    func(w *BootWindow) { w.Spec.MACs = []string{} },
			"an uppercase MAC":                     func(w *BootWindow) { w.Spec.MACs = []string{"02:00:00:00:00:AA"} },
			"a hyphenated MAC":                     func(w *BootWindow) { w.Spec.MACs = []string{"02-00-00-00-00-01"} },
			"a repeated MAC":                       func(w *BootWindow) { w.Spec.MACs = []string{"02:00:00:00:00:01", "02:00:00:00:00:01"} },
			"too many MACs": func(w *BootWindow) {
				w.Spec.MACs = nil
				for i := range 9 {
					w.Spec.MACs = append(w.Spec.MACs, "02:00:00:00:00:0"+string(rune('0'+i)))
				}
			},
			"an image digest without its algorithm":  func(w *BootWindow) { w.Spec.ImageDigest = hex("a", 64) },
			"a short image digest":                   func(w *BootWindow) { w.Spec.ImageDigest = "sha256:" + hex("a", 63) },
			"an uppercase image digest":              func(w *BootWindow) { w.Spec.ImageDigest = "sha256:" + hex("A", 64) },
			"no request digest":                      func(w *BootWindow) { w.Spec.RequestDigest = "" },
			"a request digest without its algorithm": func(w *BootWindow) { w.Spec.RequestDigest = hex("b", 64) },
			"no boot secret hash":                    func(w *BootWindow) { w.Spec.BootSecretSHA256 = "" },
			"a prefixed boot secret hash":            func(w *BootWindow) { w.Spec.BootSecretSHA256 = "sha256:" + hex("c", 64) },
			"a short capability hash":                func(w *BootWindow) { w.Spec.CapabilitySHA256 = hex("d", 63) },
			"an uppercase report token hash":         func(w *BootWindow) { w.Spec.ReportTokenSHA256 = hex("E", 64) },
			"a fetch that ends before the open":      func(w *BootWindow) { w.Spec.OpenedAt = at(10) },
			"a report that ends before the fetch":    func(w *BootWindow) { w.Spec.ReportExpires = at(9) },
		}
		for name, change := range cases {
			window := installWindow("00000000000000d0")
			change(window)
			if err := admin.Create(ctx, window, client.DryRunAll); !apierrors.IsInvalid(err) {
				t.Fatalf("%s was not refused: %v", name, err)
			}
		}
		// The times are required too; the typed client cannot leave one out.
		for _, field := range []string{"openedAt", "fetchExpires", "reportExpires", "macs", "fence", "deviceRef"} {
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(installWindow("00000000000000d0"))
			if err != nil {
				t.Fatal(err)
			}
			delete(raw["spec"].(map[string]any), field)
			object := &unstructured.Unstructured{Object: raw}
			object.SetGroupVersionKind(GroupVersion.WithKind("BootWindow"))
			if err := admin.Create(ctx, object, client.DryRunAll); !apierrors.IsInvalid(err) {
				t.Fatalf("a window without %s was not refused: %v", field, err)
			}
		}
		if err := admin.Create(ctx, installWindow("00000000000000d0"), client.DryRunAll); err != nil {
			t.Fatalf("the unchanged window is refused, so the cases above prove nothing: %v", err)
		}
	})

	t.Run("only the endpoint writes a window", func(t *testing.T) {
		applyPolicy(t, admin)
		actor := func(username string) client.Client {
			cfg := rest.CopyConfig(config)
			cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
			api, err := client.New(cfg, client.Options{Scheme: scheme})
			if err != nil {
				t.Fatal(err)
			}
			return api
		}
		endpoint, staff := actor(endpointUsername), actor("staff-example")
		// The same ServiceAccount name in another namespace is another username.
		neighbour := actor("system:serviceaccount:other-example:fleet-boot-https")
		// The policy may take a moment to engage.
		deadline := time.Now().Add(15 * time.Second)
		for !apierrors.IsForbidden(staff.Create(ctx, installWindow("00000000000000e0"), client.DryRunAll)) {
			if time.Now().After(deadline) {
				t.Fatal("the writer policy did not engage")
			}
			time.Sleep(50 * time.Millisecond)
		}
		window := installWindow("00000000000000e1")
		for name, other := range map[string]client.Client{"a staff user": staff, "the cluster admin": admin, "a neighbouring ServiceAccount": neighbour} {
			if err := other.Create(ctx, window.DeepCopy()); !apierrors.IsForbidden(err) {
				t.Fatalf("%s created a window: %v", name, err)
			}
		}
		if err := endpoint.Create(ctx, window); err != nil {
			t.Fatalf("the endpoint could not create a window: %v", err)
		}
		for name, other := range map[string]client.Client{"a staff user": staff, "the cluster admin": admin, "a neighbouring ServiceAccount": neighbour} {
			changed := window.DeepCopy()
			changed.Status.Source = "192.0.2.10"
			if err := other.Status().Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("%s wrote a window's status: %v", name, err)
			}
			changed = window.DeepCopy()
			changed.Labels = map[string]string{"example": "label"}
			if err := other.Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("%s updated a window: %v", name, err)
			}
		}
		window.Status.Source = "192.0.2.10"
		if err := endpoint.Status().Update(ctx, window); err != nil {
			t.Fatalf("the endpoint could not write its window's status: %v", err)
		}
		// Deletion is left to RBAC, so cleanup paths are not blocked.
		if err := admin.Delete(ctx, window); err != nil {
			t.Fatalf("the policy blocked a delete: %v", err)
		}
	})
}
