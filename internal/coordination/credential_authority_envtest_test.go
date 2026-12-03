package coordination

import (
	"os"
	"testing"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestCellAuthorityAtomicCreate(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires local envtest binaries")
	}
	environment := envtest.Environment{}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	admin, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	objects := admin.CoreV1().ConfigMaps("default")
	const name = "fleet-credential-authority"
	start, results := make(chan struct{}), make(chan error, 2)
	for _, mode := range []string{"legacy-v1", "single-host-v1"} {
		go func() {
			<-start
			_, err := objects.Create(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Immutable: ptr.To(true), Data: map[string]string{"mode": mode}}, metav1.CreateOptions{})
			results <- err
		}()
	}
	close(start)
	var created, conflicted int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			created++
		case apierrors.IsAlreadyExists(err):
			conflicted++
		default:
			t.Fatal(err)
		}
	}
	if created != 1 || conflicted != 1 {
		t.Fatalf("created %d, conflicted %d", created, conflicted)
	}
	winner, err := objects.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	winner.Data["project"] = "replacement"
	if _, err := objects.Update(ctx, winner, metav1.UpdateOptions{}); !apierrors.IsInvalid(err) {
		t.Fatalf("immutable update: %v", err)
	}
	provider, err := environment.AddUser(envtest.User{Name: "provider-owner", Groups: []string{"fleet.datumapis.com:running-host-owner:other:west"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	unprivileged, err := kubernetes.NewForConfig(provider.Config())
	if err != nil {
		t.Fatal(err)
	}
	if err := unprivileged.CoreV1().ConfigMaps("default").Delete(ctx, name, metav1.DeleteOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("provider delete: %v", err)
	}
}
