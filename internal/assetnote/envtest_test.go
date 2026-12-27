package assetnote

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
)

var root = filepath.Join("..", "..")

// start runs an API server with the device-operations CRDs and any extra
// API server flags.
func start(t *testing.T, flags ...[2]string) (*rest.Config, *runtime.Scheme, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(root, "config", "components", "device-operations", "crds")}, ErrorIfCRDPathMissing: true}
	for _, flag := range flags {
		environment.ControlPlane.GetAPIServer().Configure().Set(flag[0], flag[1])
	}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, admissionregistrationv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return config, scheme, admin
}

func impersonate(t *testing.T, config *rest.Config, scheme *runtime.Scheme, user rest.ImpersonationConfig) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(config)
	cfg.Impersonate = user
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func newNote(author ops.Creator, targetName, uid string) *ops.AssetNote {
	return &ops.AssetNote{ObjectMeta: metav1.ObjectMeta{GenerateName: "note-", Namespace: "default"}, Spec: ops.AssetNoteSpec{
		Author:    author,
		TargetRef: ops.AssetNoteTarget{APIGroup: "fleet.datumapis.com", Kind: "Device", Name: targetName, UID: uid},
		Type:      ops.AssetNoteTypeNote,
		Text:      "Swapped disk 2 under ticket OPS-1234",
		Links:     []ops.AssetNoteLink{{URL: "https://tickets.example.com/OPS-1234", Title: "OPS-1234"}},
	}}
}

// TestAuthorAgainstAPIServer serves both handlers behind the packaged webhook
// configurations. The API server passes the original caller to the webhooks,
// as Milo's root API server does, so the stored author is the caller's
// whatever the client sent.
// serveWebhooks serves both handlers behind the packaged webhook
// configurations and waits until they engage.
func serveWebhooks(t *testing.T, admin client.Client) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(MutatePath, &admission.Webhook{Handler: Mutator{Projects: []string{provider}}})
	mux.Handle(ValidatePath, &admission.Webhook{Handler: Validator{Projects: []string{provider}}})
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	data, err := os.ReadFile(filepath.Join(root, "config", "components", "device-operations", "asset-note-webhook.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	readdress := func(config *admissionregistrationv1.WebhookClientConfig, path string) {
		if config.URL == nil || *config.URL != "https://fleet-registration.fleet-system.svc:9443"+path {
			t.Fatalf("the packaged webhook must call fleet-registration at %s", path)
		}
		url := server.URL + path
		*config = admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caBundle}
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var configured []string
	for {
		var raw runtime.RawExtension
		if err := decoder.Decode(&raw); err != nil {
			break
		}
		kind := struct{ Kind string }{}
		if err := yaml.Unmarshal(raw.Raw, &kind); err != nil {
			t.Fatal(err)
		}
		switch kind.Kind {
		case "MutatingWebhookConfiguration":
			webhooks := &admissionregistrationv1.MutatingWebhookConfiguration{}
			if err := yaml.UnmarshalStrict(raw.Raw, webhooks); err != nil {
				t.Fatal(err)
			}
			for index := range webhooks.Webhooks {
				readdress(&webhooks.Webhooks[index].ClientConfig, MutatePath)
			}
			if err := admin.Create(context.Background(), webhooks); err != nil {
				t.Fatal(err)
			}
		case "ValidatingWebhookConfiguration":
			webhooks := &admissionregistrationv1.ValidatingWebhookConfiguration{}
			if err := yaml.UnmarshalStrict(raw.Raw, webhooks); err != nil {
				t.Fatal(err)
			}
			for index := range webhooks.Webhooks {
				readdress(&webhooks.Webhooks[index].ClientConfig, ValidatePath)
			}
			if err := admin.Create(context.Background(), webhooks); err != nil {
				t.Fatal(err)
			}
		}
		configured = append(configured, kind.Kind)
	}
	if !slices.Equal(configured, []string{"MutatingWebhookConfiguration", "ValidatingWebhookConfiguration"}) {
		t.Fatalf("packaged webhooks = %v", configured)
	}
	// The webhooks may take a moment to engage.
	deadline := time.Now().Add(15 * time.Second)
	for !apierrors.IsForbidden(admin.Create(context.Background(), newNote(ops.Creator{Username: "probe"}, "server-example-001", "uid-1"), client.DryRunAll)) {
		if time.Now().After(deadline) {
			t.Fatal("note author webhooks did not engage")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func actorIn(t *testing.T, config *rest.Config, scheme *runtime.Scheme, name, project string) client.Client {
	return impersonate(t, config, scheme, rest.ImpersonationConfig{UserName: name, UID: name + "-uid", Groups: []string{"system:masters"},
		Extra: map[string][]string{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {project}}})
}

func TestAuthorAgainstAPIServer(t *testing.T) {
	config, scheme, admin := start(t)
	serveWebhooks(t, admin)
	actor := func(name, project string) client.Client { return actorIn(t, config, scheme, name, project) }
	staff := actor("staff-example", provider)
	self := ops.Creator{Username: "staff-example", UID: "staff-example-uid"}
	ctx := context.Background()

	t.Run("the stored author is the original caller", func(t *testing.T) {
		for name, sent := range map[string]ops.Creator{"none": {}, "someone else": {Username: "other-example", UID: "other-example-uid"}, "the caller": self} {
			t.Run(name, func(t *testing.T) {
				created := newNote(sent, "server-example-001", "uid-1")
				if err := staff.Create(ctx, created); err != nil {
					t.Fatal(err)
				}
				stored := &ops.AssetNote{}
				if err := admin.Get(ctx, client.ObjectKeyFromObject(created), stored); err != nil {
					t.Fatal(err)
				}
				if stored.Spec.Author != self {
					t.Fatalf("author = %+v", stored.Spec.Author)
				}
			})
		}
	})
	t.Run("the spec is immutable", func(t *testing.T) {
		created := newNote(self, "server-example-001", "uid-1")
		if err := staff.Create(ctx, created); err != nil {
			t.Fatal(err)
		}
		for name, change := range map[string]func(*ops.AssetNote){
			"text": func(n *ops.AssetNote) { n.Spec.Text = "edited" },
			"author": func(n *ops.AssetNote) {
				n.Spec.Author = ops.Creator{Username: "other-example", UID: "other-example-uid"}
			},
			"target": func(n *ops.AssetNote) { n.Spec.TargetRef.Name = "server-example-002" },
			"links":  func(n *ops.AssetNote) { n.Spec.Links = nil },
		} {
			stored := &ops.AssetNote{}
			if err := admin.Get(ctx, client.ObjectKeyFromObject(created), stored); err != nil {
				t.Fatal(err)
			}
			change(stored)
			if err := staff.Update(ctx, stored); !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
				t.Fatalf("%s changed: %v", name, err)
			}
		}
		// Metadata stays writable by whoever IAM lets write it.
		stored := &ops.AssetNote{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(created), stored); err != nil {
			t.Fatal(err)
		}
		stored.Labels = map[string]string{"example": "label"}
		if err := staff.Update(ctx, stored); err != nil {
			t.Fatalf("metadata update: %v", err)
		}
	})
	t.Run("a caller outside the provider projects is refused", func(t *testing.T) {
		if err := actor("customer-example", "consumer-example").Create(ctx, newNote(self, "server-example-001", "uid-1")); !apierrors.IsForbidden(err) {
			t.Fatalf("consumer project: %v", err)
		}
		// The API server's own identity carries no project.
		if err := admin.Create(ctx, newNote(self, "server-example-001", "uid-1")); !apierrors.IsForbidden(err) {
			t.Fatalf("root identity: %v", err)
		}
	})
}

// TestSchemaAndListing checks the CRD's rules and that a record's notes list
// by field selector, as the History tab and `kubectl get assetnotes
// --field-selector spec.targetRef.uid=<uid>` do.
func TestSchemaAndListing(t *testing.T) {
	_, _, admin := start(t)
	ctx := context.Background()
	author := ops.Creator{Username: "staff-example"}
	for _, target := range []struct{ name, uid string }{{"server-example-001", "uid-1"}, {"server-example-001", "uid-1"}, {"server-example-002", "uid-2"}} {
		if err := admin.Create(ctx, newNote(author, target.name, target.uid)); err != nil {
			t.Fatal(err)
		}
	}
	rack := newNote(author, "rack-example-01", "uid-3")
	rack.Spec.TargetRef.Kind, rack.Spec.Type = "Rack", ops.AssetNoteTypeTicket
	if err := admin.Create(ctx, rack); err != nil {
		t.Fatal(err)
	}
	capacity := newNote(author, "device-uid-1", "uid-4")
	capacity.Spec.TargetRef.APIGroup, capacity.Spec.TargetRef.Kind, capacity.Spec.Type = "metal.datumapis.com", "MachineCapacity", ops.AssetNoteTypeWipeRecord
	capacity.Spec.Links = nil
	if err := admin.Create(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	count := func(selector string) int {
		t.Helper()
		var list ops.AssetNoteList
		if err := admin.List(ctx, &list, client.InNamespace("default"), client.MatchingFieldsSelector{Selector: fields.ParseSelectorOrDie(selector)}); err != nil {
			t.Fatalf("list %s: %v", selector, err)
		}
		return len(list.Items)
	}
	for selector, want := range map[string]int{
		"spec.targetRef.uid=uid-1": 2,
		"spec.targetRef.kind=Device,spec.targetRef.name=server-example-002": 1,
		"spec.targetRef.kind=Rack":                    1,
		"spec.targetRef.apiGroup=metal.datumapis.com": 1,
		"spec.type=WipeRecord":                        1,
		"spec.type=Note":                              3,
	} {
		if got := count(selector); got != want {
			t.Errorf("%s listed %d notes, want %d", selector, got, want)
		}
	}

	for name, change := range map[string]func(*ops.AssetNote){
		"a kind that is not a record":      func(n *ops.AssetNote) { n.Spec.TargetRef.Kind = "DeviceWipe" },
		"a group that is not Fleet's":      func(n *ops.AssetNote) { n.Spec.TargetRef.APIGroup = "example.com" },
		"MachineCapacity in Fleet's group": func(n *ops.AssetNote) { n.Spec.TargetRef.Kind = "MachineCapacity" },
		"no target UID":                    func(n *ops.AssetNote) { n.Spec.TargetRef.UID = "" },
		"an unknown type":                  func(n *ops.AssetNote) { n.Spec.Type = "Comment" },
		"blank text":                       func(n *ops.AssetNote) { n.Spec.Text = " \n " },
		"text too long":                    func(n *ops.AssetNote) { n.Spec.Text = strings.Repeat("x", 8193) },
		"a link that is not HTTPS":         func(n *ops.AssetNote) { n.Spec.Links = []ops.AssetNoteLink{{URL: "http://tickets.example.com/1"}} },
		"a link with a space":              func(n *ops.AssetNote) { n.Spec.Links = []ops.AssetNoteLink{{URL: "https://example.com/a b"}} },
		"too many links": func(n *ops.AssetNote) {
			n.Spec.Links = slices.Repeat([]ops.AssetNoteLink{{URL: "https://example.com/"}}, 17)
		},
		"no author": func(n *ops.AssetNote) { n.Spec.Author = ops.Creator{} },
	} {
		object := newNote(author, "server-example-001", "uid-1")
		change(object)
		if err := admin.Create(ctx, object); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestDeleteAuditNamesTheRecord deletes a note behind the packaged webhooks
// with the API server writing an audit log. The API server answers the
// delete with a Status that names only the note, so the note ActivityPolicy
// reads the record from the audit annotations the validating webhook adds.
// They are recorded at the Metadata level, without bodies.
func TestDeleteAuditNamesTheRecord(t *testing.T) {
	directory := t.TempDir()
	policy, log := filepath.Join(directory, "policy.yaml"), filepath.Join(directory, "audit.log")
	if err := os.WriteFile(policy, []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nomitStages: [RequestReceived]\nrules:\n- level: Metadata\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, scheme, admin := start(t, [2]string{"audit-policy-file", policy}, [2]string{"audit-log-path", log})
	serveWebhooks(t, admin)
	ctx := context.Background()
	created := newNote(ops.Creator{}, "server-example-001", "uid-1")
	created.Spec.Type = ops.AssetNoteTypeWipeRecord
	if err := actorIn(t, config, scheme, "staff-example", provider).Create(ctx, created); err != nil {
		t.Fatal(err)
	}
	if err := actorIn(t, config, scheme, "admin-example", provider).Delete(ctx, created); err != nil {
		t.Fatal(err)
	}
	prefix := "deletes.assetnotes.fleet.datumapis.com/"
	want := map[string]string{prefix + "note-type": "WipeRecord", prefix + "target-api-group": "fleet.datumapis.com", prefix + "target-kind": "Device",
		prefix + "target-name": "server-example-001", prefix + "target-uid": "uid-1"}
	deadline := time.Now().Add(15 * time.Second)
	for {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			var event struct {
				Verb  string `json:"verb"`
				Stage string `json:"stage"`
				// envtest's client impersonates the caller, so the caller is
				// the impersonated user. In Milo the caller is the user.
				User           struct{ Username string }       `json:"impersonatedUser"`
				ObjectRef      struct{ Resource, Name string } `json:"objectRef"`
				ResponseStatus struct{ Code int }              `json:"responseStatus"`
				Annotations    map[string]string               `json:"annotations"`
			}
			if json.Unmarshal(line, &event) != nil || event.Verb != "delete" || event.ObjectRef.Resource != "assetnotes" || event.ObjectRef.Name != created.Name || event.Stage != "ResponseComplete" {
				continue
			}
			got := map[string]string{}
			for key, value := range event.Annotations {
				if strings.HasPrefix(key, prefix) {
					got[key] = value
				}
			}
			if event.ResponseStatus.Code != 200 || event.User.Username != "admin-example" || !maps.Equal(got, want) {
				t.Fatalf("delete audit event: %d %s %v", event.ResponseStatus.Code, event.User.Username, got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no audit event for the delete")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestStandalonePolicy applies standalone's author policy. A plain cluster
// has no mutating webhook, so a create whose author is not the caller is
// refused rather than corrected.
func TestStandalonePolicy(t *testing.T) {
	config, scheme, admin := start(t)
	data, err := os.ReadFile(filepath.Join(root, "config", "standalone", "asset-note-author.yaml"))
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
			t.Fatalf("unexpected %s", meta.Kind)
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
		t.Fatalf("applied %d objects, want the policy and its binding", applied)
	}
	staff := impersonate(t, config, scheme, rest.ImpersonationConfig{UserName: "staff-example", UID: "staff-example-uid", Groups: []string{"system:masters"}})
	// Some credentials, such as client certificates, carry no UID.
	service := impersonate(t, config, scheme, rest.ImpersonationConfig{UserName: "service-example", Groups: []string{"system:masters"}})
	ctx := context.Background()
	deadline := time.Now().Add(15 * time.Second)
	for !apierrors.IsInvalid(staff.Create(ctx, newNote(ops.Creator{Username: "probe"}, "server-example-001", "uid-1"), client.DryRunAll)) {
		if time.Now().After(deadline) {
			t.Fatal("author policy did not engage")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for name, c := range map[string]struct {
		caller  client.Client
		author  ops.Creator
		allowed bool
	}{
		"the caller":                       {staff, ops.Creator{Username: "staff-example", UID: "staff-example-uid"}, true},
		"the caller without its UID":       {staff, ops.Creator{Username: "staff-example"}, false},
		"someone else":                     {staff, ops.Creator{Username: "other-example", UID: "staff-example-uid"}, false},
		"a caller without a UID":           {service, ops.Creator{Username: "service-example"}, true},
		"a caller without a UID, with one": {service, ops.Creator{Username: "service-example", UID: "made-up"}, false},
	} {
		err := c.caller.Create(ctx, newNote(c.author, "server-example-001", "uid-1"))
		if c.allowed && err != nil || !c.allowed && !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
