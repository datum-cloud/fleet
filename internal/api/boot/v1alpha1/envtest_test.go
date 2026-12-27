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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/envteststart"
)

const (
	// windowNamespace holds the windows. The endpoint's ServiceAccount lives
	// in another one, which its username names.
	windowNamespace  = "fleet-boot-windows"
	endpointUsername = "system:serviceaccount:fleet-boot-https:fleet-boot-https"
)

var componentRoot = filepath.Join("..", "..", "..", "..", "config", "components", "boot-windows")

func hex(char string, n int) string { return strings.Repeat(char, n) }

func at(minutes int) metav1.Time {
	return metav1.NewTime(time.Date(2026, 1, 2, 3, minutes, 0, 0, time.UTC))
}

// installWindow is a valid install window. Every value is synthetic.
func installWindow(name string) *BootWindow {
	return &BootWindow{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: windowNamespace}, Spec: BootWindowSpec{
		Purpose:           PurposeInstall,
		DeviceRef:         DeviceReference{APIGroup: DeviceAPIGroup, Kind: DeviceKind, Namespace: "provider-example", Name: "server-example-001"},
		Operation:         "deviceinstallation.install-example.3",
		Fence:             3,
		MACs:              []string{"02:00:00:00:00:01", "02:00:00:00:00:02"},
		LoaderDigest:      "sha256:" + hex("c", 64),
		ImageDigest:       "sha256:" + hex("a", 64),
		BootRootSHA256:    hex("f", 64),
		BootAddress:       "192.0.2.200",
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
		SecretWritten: true,
		Source:        "192.0.2.10",
		Served:        Served{Loader: true, LoaderDigest: "sha256:" + hex("c", 64), Script: true, Vmlinuz: true, Initrd: true, Config: true},
		ConfigTaken:   true,
		Installer:     &InstallerStatus{State: InstallerWritten, Bootstrap: "sha256:" + hex("f", 64)},
		ReportPhase:   ReportPhaseDiskBootObserved,
		Report: &AcceptedReport{SystemUUID: "00000000-0000-4000-8000-000000000001", RootDiskSerial: "SERIAL-EXAMPLE-1", ImageDigest: "sha256:" + hex("1", 64),
			BootMode: "UEFI", BootID: "00000000-0000-4000-8000-000000000002", ReceivedAt: at(20), From: "192.0.2.10"},
		Duplicates: 1,
		Rejected:   MaxRejectedReports,
		Closed:     true,
		ClosedAt:   stamp(21),
	}
}

// refused fails the test unless err is the API server refusing the request
// as invalid for the reason named.
func refused(t *testing.T, what string, err error, reason string) {
	t.Helper()
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("%s was not refused with %q: %v", what, reason, err)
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
	config, err := envteststart.Start(environment)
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
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: windowNamespace, Labels: map[string]string{"boot.fleet.datumapis.com/window-store": "true"}}}); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: windowNamespace, Name: "0123456789abcdef"}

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

	t.Run("an OS image is accepted on an install window only", func(t *testing.T) {
		window := installWindow("0000000000000a10")
		window.Spec.OSImage = "gs://fleet-images/talos/metal-amd64.raw"
		if err := admin.Create(ctx, window); err != nil {
			t.Fatal(err)
		}
		burnIn := installWindow("0000000000000a11")
		burnIn.Spec.Purpose, burnIn.Spec.RequireDiskBoot, burnIn.Spec.OSImage = PurposeBurnIn, false, "gs://fleet-images/os.raw"
		if err := admin.Create(ctx, burnIn); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "a burn-in window serves no OS image") {
			t.Fatalf("a burn-in window with an OS image: %v", err)
		}
		public := installWindow("0000000000000a12")
		public.Spec.OSImage = "https://images.example/os.raw"
		if err := admin.Create(ctx, public); !apierrors.IsInvalid(err) {
			t.Fatalf("an https OS image: %v", err)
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
			"site":              func(s *BootWindowSpec) { s.Site = "site-b" },
			"macs":              func(s *BootWindowSpec) { s.MACs = s.MACs[:1] },
			"loaderDigest":      func(s *BootWindowSpec) { s.LoaderDigest = "sha256:" + hex("9", 64) },
			"imageDigest":       func(s *BootWindowSpec) { s.ImageDigest = "sha256:" + hex("9", 64) },
			"osImage":           func(s *BootWindowSpec) { s.OSImage = "gs://fleet-images/os.raw" },
			"bootRootSHA256":    func(s *BootWindowSpec) { s.BootRootSHA256 = hex("9", 64) },
			"bootAddress":       func(s *BootWindowSpec) { s.BootAddress = "192.0.2.153" },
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
		type refusal struct {
			change func(*BootWindowStatus)
			reason string
		}
		// The stored status is fullStatus: pinned, served, reported and closed.
		for name, c := range map[string]refusal{
			"an open taken back":        {func(s *BootWindowStatus) { s.SecretWritten = false }, "a finished open stays finished"},
			"another source":            {func(s *BootWindowStatus) { s.Source = "192.0.2.99" }, "a window stays pinned to its first source"},
			"no source":                 {func(s *BootWindowStatus) { s.Source = "" }, "a window stays pinned to its first source"},
			"an unserved loader":        {func(s *BootWindowStatus) { s.Served.Loader = false }, "a served file stays served"},
			"an unserved script":        {func(s *BootWindowStatus) { s.Served.Script = false }, "a served file stays served"},
			"an unserved kernel":        {func(s *BootWindowStatus) { s.Served.Vmlinuz = false }, "a served file stays served"},
			"an unserved initrd":        {func(s *BootWindowStatus) { s.Served.Initrd = false }, "a served file stays served"},
			"an unserved config":        {func(s *BootWindowStatus) { s.Served.Config = false }, "a served file stays served"},
			"nothing served":            {func(s *BootWindowStatus) { s.Served = Served{} }, "a served file stays served"},
			"a served loader unnamed":   {func(s *BootWindowStatus) { s.Served.LoaderDigest = "" }, "a served loader keeps a digest"},
			"a bad served loader":       {func(s *BootWindowStatus) { s.Served.LoaderDigest = hex("c", 64) }, "status.served.loaderDigest"},
			"a config handed back":      {func(s *BootWindowStatus) { s.ConfigTaken = false }, "a config that was taken stays taken"},
			"no installer":              {func(s *BootWindowStatus) { s.Installer = nil }, "an installer status is never removed"},
			"a written install started": {func(s *BootWindowStatus) { s.Installer = &InstallerStatus{State: InstallerStarted} }, "a written or failed installer status is final"},
			"a written install failed": {func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerFailed, Code: "write-failed"}
			}, "a written or failed installer status is final"},
			"another bootstrap":        {func(s *BootWindowStatus) { s.Installer.Bootstrap = "sha256:" + hex("9", 64) }, "a written or failed installer status is final"},
			"a code after the write":   {func(s *BootWindowStatus) { s.Installer.Code = "late-code" }, "a written or failed installer status is final"},
			"a phase taken back":       {func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseAwaitingDiskBoot }, "a report phase never goes backwards"},
			"no phase":                 {func(s *BootWindowStatus) { s.ReportPhase = "" }, "a report phase never goes backwards"},
			"another report":           {func(s *BootWindowStatus) { s.Report.RootDiskSerial = "SERIAL-EXAMPLE-2" }, "an accepted report never changes"},
			"another report time":      {func(s *BootWindowStatus) { s.Report.ReceivedAt = at(22) }, "an accepted report never changes"},
			"another report source":    {func(s *BootWindowStatus) { s.Report.From = "192.0.2.99" }, "an accepted report never changes"},
			"no report":                {func(s *BootWindowStatus) { s.Report = nil }, "an accepted report never changes"},
			"fewer duplicates":         {func(s *BootWindowStatus) { s.Duplicates = 0 }, "the duplicate report counter never decreases"},
			"fewer rejected":           {func(s *BootWindowStatus) { s.Rejected-- }, "the rejected report counter never decreases"},
			"no rejected":              {func(s *BootWindowStatus) { s.Rejected = 0 }, "the rejected report counter never decreases"},
			"reopened":                 {func(s *BootWindowStatus) { s.Closed, s.ClosedAt = false, nil }, "a closed window stays closed"},
			"another closing time":     {func(s *BootWindowStatus) { later := at(22); s.ClosedAt = &later }, "a closing time never changes"},
			"no closing time":          {func(s *BootWindowStatus) { s.ClosedAt = nil }, "a closing time never changes"},
			"an empty status":          {func(s *BootWindowStatus) { *s = BootWindowStatus{} }, "a window's status is never removed"},
			"too many rejected":        {func(s *BootWindowStatus) { s.Rejected = MaxRejectedReports + 1 }, "status.rejected"},
			"a negative duplicate":     {func(s *BootWindowStatus) { s.Duplicates = -1 }, "status.duplicates"},
			"an unknown phase":         {func(s *BootWindowStatus) { s.ReportPhase = "disk-boot-observed" }, "status.reportPhase"},
			"an unknown state":         {func(s *BootWindowStatus) { s.Installer.State = "written" }, "status.installer.state"},
			"an installer state unset": {func(s *BootWindowStatus) { s.Installer = &InstallerStatus{} }, "status.installer.state"},
			"a bad status code":        {func(s *BootWindowStatus) { s.Installer.Code = "Not A Code" }, "status.installer.code"},
			"a bad bootstrap":          {func(s *BootWindowStatus) { s.Installer.Bootstrap = hex("f", 64) }, "status.installer.bootstrap"},
		} {
			var window BootWindow
			if err := admin.Get(ctx, key, &window); err != nil {
				t.Fatal(err)
			}
			c.change(&window.Status)
			refused(t, name, admin.Status().Update(ctx, &window), c.reason)
		}
		// A status sent as null is a removed status too.
		var stored BootWindow
		if err := admin.Get(ctx, key, &stored); err != nil {
			t.Fatal(err)
		}
		raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&stored)
		if err != nil {
			t.Fatal(err)
		}
		raw["status"] = nil
		object := &unstructured.Unstructured{Object: raw}
		object.SetGroupVersionKind(GroupVersion.WithKind("BootWindow"))
		refused(t, "a null status", admin.Status().Update(ctx, object), "a window's status is never removed")
		if err := admin.Get(ctx, key, &stored); err != nil {
			t.Fatal(err)
		}
		if !equality.Semantic.DeepEqual(stored.Status, fullStatus()) {
			t.Fatalf("a refused update changed status: %+v", stored.Status)
		}
		// The burn-in window stored above holds an accepted verdict.
		burnInKey := client.ObjectKey{Namespace: windowNamespace, Name: "00000000000000b0"}
		for name, c := range map[string]refusal{
			"another verdict":           {func(s *BootWindowStatus) { s.BurnIn.Report.Passes++ }, "an accepted burn-in report never changes"},
			"no verdict":                {func(s *BootWindowStatus) { s.BurnIn.Report = nil }, "an accepted burn-in report never changes"},
			"another verdict time":      {func(s *BootWindowStatus) { later := at(7); s.BurnIn.ReportReceivedAt = &later }, "a burn-in report's arrival time never changes"},
			"no verdict time":           {func(s *BootWindowStatus) { s.BurnIn.ReportReceivedAt = nil }, "a burn-in report's arrival time never changes"},
			"another verdict source":    {func(s *BootWindowStatus) { s.BurnIn.From = "192.0.2.99" }, "a burn-in report's source never changes"},
			"no verdict source":         {func(s *BootWindowStatus) { s.BurnIn.From = "" }, "a burn-in report's source never changes"},
			"no burn-in":                {func(s *BootWindowStatus) { s.BurnIn = nil }, "a burn-in status is never removed"},
			"a running burn-in started": {func(s *BootWindowStatus) { s.BurnIn.State = BurnInStarted }, "a burn-in state never goes backwards"},
			"no burn-in state":          {func(s *BootWindowStatus) { s.BurnIn.State = "" }, "a burn-in state never goes backwards"},
			"another run start":         {func(s *BootWindowStatus) { later := at(7); s.BurnIn.RunStartedAt = &later }, "a burn-in run starts once"},
			"no run start":              {func(s *BootWindowStatus) { s.BurnIn.RunStartedAt = nil }, "a burn-in run starts once"},
			"a phase without a disk":    {func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseAwaitingDiskBoot }, "only a window that requires a disk boot has a report phase"},
			"a bad burn-in UUID":        {func(s *BootWindowStatus) { s.BurnIn.Report.SystemUUID = "not-a-uuid" }, "status.burnIn.report.systemUUID"},
			"an unknown burn-in state":  {func(s *BootWindowStatus) { s.BurnIn.State = "running" }, "status.burnIn.state"},
		} {
			var window BootWindow
			if err := admin.Get(ctx, burnInKey, &window); err != nil {
				t.Fatal(err)
			}
			c.change(&window.Status)
			refused(t, name, admin.Status().Update(ctx, &window), c.reason)
		}
		// An open window: no closing time without the close, no close
		// without its time, and a report in the shape the endpoint accepts.
		open := installWindow("00000000000000c0")
		if err := admin.Create(ctx, open); err != nil {
			t.Fatal(err)
		}
		closedAt := at(21)
		for name, c := range map[string]refusal{
			"a closing time on an open window": {func(s *BootWindowStatus) { s.ClosedAt = &closedAt }, "only a closed window has a closing time"},
			"a close without its time":         {func(s *BootWindowStatus) { s.Closed = true }, "a closed window has a closing time"},
			"a loader digest with no loader":   {func(s *BootWindowStatus) { s.Served.LoaderDigest = "sha256:" + hex("c", 64) }, "only a served loader has a digest"},
			"a bad system UUID":                {func(s *BootWindowStatus) { s.Report = fullStatus().Report; s.Report.SystemUUID = "not-a-uuid" }, "status.report.systemUUID"},
			"a bad boot mode":                  {func(s *BootWindowStatus) { s.Report = fullStatus().Report; s.Report.BootMode = "Legacy" }, "status.report.bootMode"},
			"a bad disk serial": {func(s *BootWindowStatus) {
				s.Report = fullStatus().Report
				s.Report.RootDiskSerial = "serial with spaces"
			}, "status.report.rootDiskSerial"},
			"a bad report digest": {func(s *BootWindowStatus) { s.Report = fullStatus().Report; s.Report.ImageDigest = hex("1", 64) }, "status.report.imageDigest"},
		} {
			window := open.DeepCopy()
			c.change(&window.Status)
			refused(t, name, admin.Status().Update(ctx, window), c.reason)
		}
		// A phase that was written is not taken back to empty either.
		open.Status.ReportPhase = ReportPhaseAwaitingDiskBoot
		if err := admin.Status().Update(ctx, open); err != nil {
			t.Fatal(err)
		}
		open.Status.ReportPhase = ""
		open.Status.Source = "192.0.2.10"
		refused(t, "an awaited disk boot forgotten", admin.Status().Update(ctx, open), "a report phase never goes backwards")
	})

	// Every transition the endpoint makes today is accepted, and so is
	// writing the same status again.
	t.Run("the endpoint's transitions are accepted", func(t *testing.T) {
		stamp := func(minutes int) *metav1.Time { t := at(minutes); return &t }
		type step struct {
			name   string
			change func(*BootWindowStatus)
		}
		run := func(window *BootWindow, steps []step) {
			t.Helper()
			if err := admin.Create(ctx, window); err != nil {
				t.Fatal(err)
			}
			want := BootWindowStatus{}
			for _, s := range steps {
				s.change(&want)
				// Twice: a repeated write of the same status is accepted.
				for range 2 {
					var stored BootWindow
					if err := admin.Get(ctx, client.ObjectKeyFromObject(window), &stored); err != nil {
						t.Fatal(err)
					}
					stored.Status = (&BootWindow{Status: want}).DeepCopy().Status
					if err := admin.Status().Update(ctx, &stored); err != nil {
						t.Fatalf("%s: %s was refused: %v", window.Name, s.name, err)
					}
				}
				var stored BootWindow
				if err := admin.Get(ctx, client.ObjectKeyFromObject(window), &stored); err != nil {
					t.Fatal(err)
				}
				if !equality.Semantic.DeepEqual(stored.Status, want) {
					t.Fatalf("%s: after %s the status is %+v, want %+v", window.Name, s.name, stored.Status, want)
				}
			}
		}
		report := fullStatus().Report
		run(installWindow("00000000000000f0"), []step{
			{"awaiting the disk boot", func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseAwaitingDiskBoot }},
			{"the pin and the loader", func(s *BootWindowStatus) {
				s.Source, s.Served.Loader, s.Served.LoaderDigest = "192.0.2.10", true, "sha256:"+hex("c", 64)
			}},
			// Firmware that fetches again may be served by a process with
			// another loader of the same root and address.
			{"another loader served", func(s *BootWindowStatus) { s.Served.LoaderDigest = "sha256:" + hex("8", 64) }},
			{"the script", func(s *BootWindowStatus) { s.Served.Script = true }},
			{"the kernel", func(s *BootWindowStatus) { s.Served.Vmlinuz = true }},
			{"the initrd", func(s *BootWindowStatus) { s.Served.Initrd = true }},
			{"the config taken", func(s *BootWindowStatus) { s.ConfigTaken = true }},
			{"the config served", func(s *BootWindowStatus) { s.Served.Config = true }},
			{"started", func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerStarted}
			}},
			{"written", func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerWritten, Bootstrap: "sha256:" + hex("f", 64)}
			}},
			{"a report refused while awaiting", func(s *BootWindowStatus) { s.Rejected++ }},
			{"the disk boot observed", func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseDiskBootObserved }},
			{"the report", func(s *BootWindowStatus) { s.Report = report }},
			{"a duplicate", func(s *BootWindowStatus) { s.Duplicates++ }},
			{"more duplicates than rejections are counted", func(s *BootWindowStatus) { s.Duplicates = 4 * MaxRejectedReports }},
			{"rejections up to the limit", func(s *BootWindowStatus) { s.Rejected = MaxRejectedReports }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(21) }},
		})
		// The endpoint stopped between the create and the first status
		// write: the phase is empty and the next write is the observed boot.
		run(installWindow("00000000000000f1"), []step{
			{"the pin without a phase", func(s *BootWindowStatus) { s.Source, s.Served.Loader = "192.0.2.10", true }},
			{"written", func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerWritten}
			}},
			{"the disk boot observed", func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseDiskBootObserved }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(21) }},
		})
		// Closed before any request reached it, with and without a disk boot.
		run(installWindow("00000000000000f2"), []step{
			{"awaiting the disk boot", func(s *BootWindowStatus) { s.ReportPhase = ReportPhaseAwaitingDiskBoot }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(1) }},
		})
		direct := installWindow("00000000000000f3")
		direct.Spec.RequireDiskBoot = false
		run(direct, []step{
			{"the close as the first status", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(1) }},
		})
		// An install that fails, and one that reports without a disk boot.
		failed := installWindow("00000000000000f4")
		failed.Spec.RequireDiskBoot = false
		run(failed, []step{
			{"the pin", func(s *BootWindowStatus) { s.Source, s.Served.Loader = "192.0.2.10", true }},
			{"started", func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerStarted}
			}},
			{"failed", func(s *BootWindowStatus) {
				s.Installer = &InstallerStatus{State: InstallerFailed, Code: "write-failed"}
			}},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(5) }},
		})
		plain := installWindow("00000000000000f5")
		plain.Spec.RequireDiskBoot = false
		run(plain, []step{
			{"the pin", func(s *BootWindowStatus) { s.Source, s.Served.Loader = "192.0.2.10", true }},
			{"the report", func(s *BootWindowStatus) { s.Report = report }},
			{"a duplicate", func(s *BootWindowStatus) { s.Duplicates++ }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(21) }},
		})
		// A burn-in: started, running with heartbeats, the verdict, a
		// duplicate, the close.
		burnIn := installWindow("00000000000000f6")
		burnIn.Spec.Purpose, burnIn.Spec.RequireDiskBoot = PurposeBurnIn, false
		run(burnIn, []step{
			{"the open", func(s *BootWindowStatus) { s.BurnIn = &BurnInStatus{} }},
			{"the pin", func(s *BootWindowStatus) { s.Source, s.Served.Loader = "192.0.2.11", true }},
			{"started", func(s *BootWindowStatus) { s.BurnIn.State, s.BurnIn.LastStatusAt = BurnInStarted, stamp(2) }},
			{"running", func(s *BootWindowStatus) {
				s.BurnIn.State, s.BurnIn.RunStartedAt, s.BurnIn.LastStatusAt = BurnInRunning, stamp(3), stamp(3)
			}},
			{"a heartbeat", func(s *BootWindowStatus) { s.BurnIn.LastStatusAt = stamp(4) }},
			{"another heartbeat", func(s *BootWindowStatus) { s.BurnIn.LastStatusAt = stamp(5) }},
			{"the verdict", func(s *BootWindowStatus) {
				s.BurnIn.Report = &BurnInVerdict{Result: BurnInResultPassed, SystemUUID: "00000000-0000-4000-8000-000000000001", CPUs: 8, TestedBytes: 1 << 30, Passes: 2}
				s.BurnIn.ReportReceivedAt, s.BurnIn.From = stamp(30), "192.0.2.11"
			}},
			{"a duplicate", func(s *BootWindowStatus) { s.Duplicates++ }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(31) }},
		})
		// A burn-in that fails: a report after it is counted as a duplicate.
		failedBurnIn := installWindow("00000000000000f7")
		failedBurnIn.Spec.Purpose, failedBurnIn.Spec.RequireDiskBoot = PurposeBurnIn, false
		run(failedBurnIn, []step{
			{"the open", func(s *BootWindowStatus) { s.BurnIn = &BurnInStatus{} }},
			{"the pin", func(s *BootWindowStatus) { s.Source, s.Served.Loader = "192.0.2.11", true }},
			{"failed", func(s *BootWindowStatus) {
				s.BurnIn.State, s.BurnIn.Code, s.BurnIn.LastStatusAt = BurnInFailed, "memory-failed", stamp(2)
			}},
			{"a report after the failure", func(s *BootWindowStatus) { s.Duplicates++ }},
			{"the close", func(s *BootWindowStatus) { s.Closed, s.ClosedAt = true, stamp(3) }},
		})
	})

	// The transitions above left a failed install and a failed burn-in.
	t.Run("a failed installer and a failed burn-in are final", func(t *testing.T) {
		type refusal struct {
			window string
			change func(*BootWindowStatus)
			reason string
		}
		for name, c := range map[string]refusal{
			"a failed install written":      {"00000000000000f4", func(s *BootWindowStatus) { s.Installer = &InstallerStatus{State: InstallerWritten} }, "a written or failed installer status is final"},
			"a failed install started":      {"00000000000000f4", func(s *BootWindowStatus) { s.Installer = &InstallerStatus{State: InstallerStarted} }, "a written or failed installer status is final"},
			"a failed install's other code": {"00000000000000f4", func(s *BootWindowStatus) { s.Installer.Code = "other-code" }, "a written or failed installer status is final"},
			"a failed burn-in running":      {"00000000000000f7", func(s *BootWindowStatus) { s.BurnIn.State = BurnInRunning }, "a burn-in state never goes backwards"},
			"a failed burn-in started":      {"00000000000000f7", func(s *BootWindowStatus) { s.BurnIn.State = BurnInStarted }, "a burn-in state never goes backwards"},
			"a failed burn-in's other code": {"00000000000000f7", func(s *BootWindowStatus) { s.BurnIn.Code = "other-code" }, "a failed burn-in keeps its code"},
			"a failed burn-in without code": {"00000000000000f7", func(s *BootWindowStatus) { s.BurnIn.Code = "" }, "a failed burn-in keeps its code"},
		} {
			var window BootWindow
			if err := admin.Get(ctx, client.ObjectKey{Namespace: windowNamespace, Name: c.window}, &window); err != nil {
				t.Fatal(err)
			}
			c.change(&window.Status)
			refused(t, name, admin.Status().Update(ctx, &window), c.reason)
		}
	})

	t.Run("required fields and formats are enforced", func(t *testing.T) {
		type refusal struct {
			change func(*BootWindow)
			reason string
		}
		cases := map[string]refusal{
			"a name that is not a window key":      {func(w *BootWindow) { w.Name = "install-example" }, "a window is named by its window key"},
			"a name longer than a window key":      {func(w *BootWindow) { w.Name = "0123456789abcdef0" }, "a window is named by its window key"},
			"an uppercase window key":              {func(w *BootWindow) { w.GenerateName, w.Name = "", "0123456789ABCDEF" }, "metadata.name"},
			"no purpose":                           {func(w *BootWindow) { w.Spec.Purpose = "" }, "spec.purpose"},
			"a purpose outside the enum":           {func(w *BootWindow) { w.Spec.Purpose = "install" }, "spec.purpose"},
			"a burn-in that requires a disk boot":  {func(w *BootWindow) { w.Spec.Purpose = PurposeBurnIn }, "a burn-in window does not boot the installed disk"},
			"no device API group":                  {func(w *BootWindow) { w.Spec.DeviceRef.APIGroup = "" }, "spec.deviceRef.apiGroup"},
			"another device API group":             {func(w *BootWindow) { w.Spec.DeviceRef.APIGroup = "metal.datumapis.com" }, "spec.deviceRef.apiGroup"},
			"another device kind":                  {func(w *BootWindow) { w.Spec.DeviceRef.Kind = "Machine" }, "spec.deviceRef.kind"},
			"no device namespace":                  {func(w *BootWindow) { w.Spec.DeviceRef.Namespace = "" }, "spec.deviceRef.namespace"},
			"no device name":                       {func(w *BootWindow) { w.Spec.DeviceRef.Name = "" }, "spec.deviceRef.name"},
			"a device name that is not a DNS name": {func(w *BootWindow) { w.Spec.DeviceRef.Name = "Server_Example" }, "spec.deviceRef.name"},
			"no operation":                         {func(w *BootWindow) { w.Spec.Operation = "" }, "spec.operation"},
			"a fence of zero":                      {func(w *BootWindow) { w.Spec.Fence = 0 }, "spec.fence"},
			"no MACs":                              {func(w *BootWindow) { w.Spec.MACs = nil }, "spec.macs"},
			"an empty MAC list":                    {func(w *BootWindow) { w.Spec.MACs = []string{} }, "spec.macs"},
			"an uppercase MAC":                     {func(w *BootWindow) { w.Spec.MACs = []string{"02:00:00:00:00:AA"} }, "spec.macs[0]"},
			"a hyphenated MAC":                     {func(w *BootWindow) { w.Spec.MACs = []string{"02-00-00-00-00-01"} }, "spec.macs[0]"},
			"a repeated MAC":                       {func(w *BootWindow) { w.Spec.MACs = []string{"02:00:00:00:00:01", "02:00:00:00:00:01"} }, "spec.macs[1]"},
			"too many MACs": {func(w *BootWindow) {
				w.Spec.MACs = nil
				for i := range 9 {
					w.Spec.MACs = append(w.Spec.MACs, "02:00:00:00:00:0"+string(rune('0'+i)))
				}
			}, "spec.macs"},
			"an image digest without its algorithm":  {func(w *BootWindow) { w.Spec.ImageDigest = hex("a", 64) }, "spec.imageDigest"},
			"a short image digest":                   {func(w *BootWindow) { w.Spec.ImageDigest = "sha256:" + hex("a", 63) }, "spec.imageDigest"},
			"an uppercase image digest":              {func(w *BootWindow) { w.Spec.ImageDigest = "sha256:" + hex("A", 64) }, "spec.imageDigest"},
			"no loader digest":                       {func(w *BootWindow) { w.Spec.LoaderDigest = "" }, "spec.loaderDigest"},
			"a loader digest without its algorithm":  {func(w *BootWindow) { w.Spec.LoaderDigest = hex("c", 64) }, "spec.loaderDigest"},
			"no boot root":                           {func(w *BootWindow) { w.Spec.BootRootSHA256 = "" }, "spec.bootRootSHA256"},
			"a prefixed boot root":                   {func(w *BootWindow) { w.Spec.BootRootSHA256 = "sha256:" + hex("f", 64) }, "spec.bootRootSHA256"},
			"no boot address":                        {func(w *BootWindow) { w.Spec.BootAddress = "" }, "spec.bootAddress"},
			"a boot address that is a name":          {func(w *BootWindow) { w.Spec.BootAddress = "boot.example" }, "spec.bootAddress"},
			"no request digest":                      {func(w *BootWindow) { w.Spec.RequestDigest = "" }, "spec.requestDigest"},
			"a request digest without its algorithm": {func(w *BootWindow) { w.Spec.RequestDigest = hex("b", 64) }, "spec.requestDigest"},
			"no boot secret hash":                    {func(w *BootWindow) { w.Spec.BootSecretSHA256 = "" }, "spec.bootSecretSHA256"},
			"a prefixed boot secret hash":            {func(w *BootWindow) { w.Spec.BootSecretSHA256 = "sha256:" + hex("c", 64) }, "spec.bootSecretSHA256"},
			"a short capability hash":                {func(w *BootWindow) { w.Spec.CapabilitySHA256 = hex("d", 63) }, "spec.capabilitySHA256"},
			"an uppercase report token hash":         {func(w *BootWindow) { w.Spec.ReportTokenSHA256 = hex("E", 64) }, "spec.reportTokenSHA256"},
			"a fetch that ends before the open":      {func(w *BootWindow) { w.Spec.OpenedAt = at(11) }, "a window's fetch ends no earlier than it opens and no later than its report"},
			"a report that ends before the fetch":    {func(w *BootWindow) { w.Spec.ReportExpires = at(9) }, "a window's fetch ends no earlier than it opens and no later than its report"},
		}
		for name, c := range cases {
			window := installWindow("00000000000000d0")
			c.change(window)
			refused(t, name, admin.Create(ctx, window, client.DryRunAll), c.reason)
		}
		// The times hold whole seconds, and the endpoint accepts a fetch
		// that ends less than a second after the open.
		brief := installWindow("00000000000000d0")
		brief.Spec.FetchExpires = brief.Spec.OpenedAt
		if err := admin.Create(ctx, brief, client.DryRunAll); err != nil {
			t.Fatalf("a fetch that ends in the second the window opened was refused: %v", err)
		}
		// The times are required too; the typed client cannot leave one out.
		// Nor can it leave out the scope a window was opened under: it sends
		// an empty boot root or boot address, which the cases above cover,
		// and a writer that sends neither field is refused as well.
		for _, field := range []string{"openedAt", "fetchExpires", "reportExpires", "macs", "fence", "deviceRef", "bootRootSHA256", "bootAddress"} {
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(installWindow("00000000000000d0"))
			if err != nil {
				t.Fatal(err)
			}
			delete(raw["spec"].(map[string]any), field)
			object := &unstructured.Unstructured{Object: raw}
			object.SetGroupVersionKind(GroupVersion.WithKind("BootWindow"))
			refused(t, "a window without "+field, admin.Create(ctx, object, client.DryRunAll), "spec."+field)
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
		// After its create a window changes only through its status, for the
		// endpoint too: the store reads the order two windows were created in
		// from their resourceVersions, so a window without a status must
		// still have the one its create returned.
		for name, change := range map[string]func(*BootWindow){
			"a label":       func(w *BootWindow) { w.Labels = map[string]string{"example": "label"} },
			"an annotation": func(w *BootWindow) { w.Annotations = map[string]string{"example": "annotation"} },
			"a finalizer":   func(w *BootWindow) { w.Finalizers = []string{"example.com/hold"} },
		} {
			changed := window.DeepCopy()
			change(changed)
			if err := endpoint.Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("the endpoint updated a window with %s: %v", name, err)
			}
		}
		if err := endpoint.Patch(ctx, window.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"example":"label"}}}`))); !apierrors.IsForbidden(err) {
			t.Fatalf("the endpoint patched a window's labels: %v", err)
		}
		var unchanged BootWindow
		if err := admin.Get(ctx, client.ObjectKeyFromObject(window), &unchanged); err != nil || unchanged.ResourceVersion != window.ResourceVersion {
			t.Fatalf("a refused update moved the window from resourceVersion %s to %s: %v", window.ResourceVersion, unchanged.ResourceVersion, err)
		}
		window.Status.Source = "192.0.2.10"
		if err := endpoint.Status().Update(ctx, window); err != nil {
			t.Fatalf("the endpoint could not write its window's status: %v", err)
		}
		// Deletion is left to RBAC, so cleanup paths are not blocked. A
		// foreground delete leaves the window with a finalizer that the
		// garbage collector removes with an update.
		if err := admin.Delete(ctx, window, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
			t.Fatalf("the policy blocked a delete: %v", err)
		}
		key := client.ObjectKeyFromObject(window)
		var deleting BootWindow
		if err := admin.Get(ctx, key, &deleting); err != nil {
			t.Fatal(err)
		}
		if deleting.DeletionTimestamp == nil || len(deleting.Finalizers) == 0 {
			t.Fatalf("a foreground delete left no finalizer to remove: %v %v", deleting.DeletionTimestamp, deleting.Finalizers)
		}
		// Being deleted opens no other write to anyone else.
		for name, other := range map[string]client.Client{"a staff user": staff, "the cluster admin": admin} {
			changed := deleting.DeepCopy()
			changed.Labels = map[string]string{"example": "label"}
			if err := other.Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("%s updated a window being deleted: %v", name, err)
			}
			changed = deleting.DeepCopy()
			changed.Status.Closed = true
			closedAt := at(5)
			changed.Status.ClosedAt = &closedAt
			if err := other.Status().Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("%s wrote the status of a window being deleted: %v", name, err)
			}
		}
		collector := actor("system:serviceaccount:kube-system:generic-garbage-collector")
		if err := collector.Patch(ctx, &deleting, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
			t.Fatalf("the garbage collector could not end a foreground delete: %v", err)
		}
		if err := admin.Get(ctx, key, &deleting); !apierrors.IsNotFound(err) {
			t.Fatalf("the window outlived its delete: %v", err)
		}
	})

	// The endpoint's Role reaches every Secret of the window namespace, so
	// the packaged policy admits none there but a window's, from the endpoint.
	t.Run("the window namespace holds only window Secrets", func(t *testing.T) {
		actor := func(username string) client.Client {
			cfg := rest.CopyConfig(config)
			cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:masters"}}
			api, err := client.New(cfg, client.Options{Scheme: scheme})
			if err != nil {
				t.Fatal(err)
			}
			return api
		}
		endpoint := actor(endpointUsername)
		others := map[string]client.Client{"a staff user": actor("staff-example"), "the cluster admin": admin, "a neighbouring ServiceAccount": actor("system:serviceaccount:other-example:fleet-boot-https")}
		everyone := map[string]client.Client{"the endpoint": endpoint}
		for name, other := range others {
			everyone[name] = other
		}
		foreign := func() *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: windowNamespace, Name: "example"}, Data: map[string][]byte{"example": []byte("synthetic")}}
		}
		// The policy may take a moment to engage.
		deadline := time.Now().Add(15 * time.Second)
		for !apierrors.IsForbidden(admin.Create(ctx, foreign(), client.DryRunAll)) {
			if time.Now().After(deadline) {
				t.Fatal("the Secret policy did not engage")
			}
			time.Sleep(50 * time.Millisecond)
		}
		window := installWindow("00000000000000e2")
		if err := endpoint.Create(ctx, window); err != nil {
			t.Fatal(err)
		}
		// The Secret the store writes for a window.
		windowSecret := func() *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:       windowNamespace,
					Name:            "boot-window-" + window.Name,
					Annotations:     map[string]string{"boot.fleet.datumapis.com/boot-secret-sha256": window.Spec.BootSecretSHA256},
					OwnerReferences: []metav1.OwnerReference{{APIVersion: GroupVersion.String(), Kind: "BootWindow", Name: window.Name, UID: window.UID}},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{"boot": []byte("synthetic"), "capability": []byte("synthetic")},
			}
		}
		for name, caller := range everyone {
			if err := caller.Create(ctx, foreign()); !apierrors.IsForbidden(err) {
				t.Fatalf("%s created a Secret that is no window's: %v", name, err)
			}
		}
		for name, other := range others {
			if err := other.Create(ctx, windowSecret()); !apierrors.IsForbidden(err) {
				t.Fatalf("%s created a window's Secret: %v", name, err)
			}
		}
		shapes := map[string]func(*corev1.Secret){
			"under a name that holds no window key": func(s *corev1.Secret) { s.Name = "boot-window-example" },
			"of another type": func(s *corev1.Secret) {
				s.Type = corev1.SecretTypeBasicAuth
				s.Data = map[string][]byte{"username": []byte("synthetic")}
			},
			"without the boot secret's digest": func(s *corev1.Secret) { s.Annotations = nil },
			"with a digest that is none":       func(s *corev1.Secret) { s.Annotations["boot.fleet.datumapis.com/boot-secret-sha256"] = "example" },
			"without an owner":                 func(s *corev1.Secret) { s.OwnerReferences = nil },
			"owned by another window":          func(s *corev1.Secret) { s.OwnerReferences[0].Name = "00000000000000e3" },
			"owned by another kind":            func(s *corev1.Secret) { s.OwnerReferences[0].APIVersion, s.OwnerReferences[0].Kind = "v1", "ConfigMap" },
			"with a second owner": func(s *corev1.Secret) {
				s.OwnerReferences = append(s.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "example", UID: "00000000-0000-4000-8000-000000000000"})
			},
		}
		for name, change := range shapes {
			changed := windowSecret()
			change(changed)
			if err := endpoint.Create(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("the endpoint created a Secret %s: %v", name, err)
			}
		}
		secret := windowSecret()
		if err := endpoint.Create(ctx, secret); err != nil {
			t.Fatalf("the endpoint could not create its window's Secret: %v", err)
		}
		for name, other := range others {
			changed := secret.DeepCopy()
			delete(changed.Data, "boot")
			if err := other.Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("%s updated a window's Secret: %v", name, err)
			}
		}
		// An update leaves the Secret a window's too. The name and the type
		// of a Secret never change.
		for name, change := range shapes {
			if name == "under a name that holds no window key" || name == "of another type" {
				continue
			}
			changed := secret.DeepCopy()
			change(changed)
			if err := endpoint.Update(ctx, changed); !apierrors.IsForbidden(err) {
				t.Fatalf("the endpoint left its window's Secret %s: %v", name, err)
			}
		}
		// The endpoint drops a value with an update.
		delete(secret.Data, "boot")
		if err := endpoint.Update(ctx, secret); err != nil {
			t.Fatalf("the endpoint could not drop a value of its window's Secret: %v", err)
		}
		// Deletion is left to RBAC. A foreground delete leaves the Secret
		// with a finalizer that the garbage collector removes with an update.
		if err := admin.Delete(ctx, secret, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
			t.Fatalf("the policy blocked a delete: %v", err)
		}
		key := client.ObjectKeyFromObject(secret)
		var deleting corev1.Secret
		if err := admin.Get(ctx, key, &deleting); err != nil {
			t.Fatal(err)
		}
		if deleting.DeletionTimestamp == nil || len(deleting.Finalizers) == 0 {
			t.Fatalf("a foreground delete left no finalizer to remove: %v %v", deleting.DeletionTimestamp, deleting.Finalizers)
		}
		// Being deleted opens no other write to anyone else.
		for name, other := range others {
			for what, change := range map[string]func(*corev1.Secret){
				"the data":  func(s *corev1.Secret) { s.Data["capability"] = []byte("other") },
				"a label":   func(s *corev1.Secret) { s.Labels = map[string]string{"example": "label"} },
				"the owner": func(s *corev1.Secret) { s.OwnerReferences = nil },
			} {
				changed := deleting.DeepCopy()
				change(changed)
				if err := other.Update(ctx, changed); !apierrors.IsForbidden(err) {
					t.Fatalf("%s changed %s of a Secret being deleted: %v", name, what, err)
				}
			}
		}
		collector := actor("system:serviceaccount:kube-system:generic-garbage-collector")
		if err := collector.Patch(ctx, &deleting, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
			t.Fatalf("the garbage collector could not end a foreground delete: %v", err)
		}
		if err := admin.Get(ctx, key, &deleting); !apierrors.IsNotFound(err) {
			t.Fatalf("the Secret outlived its delete: %v", err)
		}
		// The endpoint deletes a Secret with its window.
		secret = windowSecret()
		if err := endpoint.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
		if err := endpoint.Delete(ctx, secret); err != nil {
			t.Fatalf("the endpoint could not delete its window's Secret: %v", err)
		}
		// The policy selects the window namespace by its label and reaches
		// no other namespace.
		elsewhere := foreign()
		elsewhere.Namespace = "default"
		if err := admin.Create(ctx, elsewhere); err != nil {
			t.Fatalf("the policy refused a Secret outside the window namespace: %v", err)
		}
	})
}
