package site

import (
	"context"
	"errors"
	"strconv"

	"go.datum.net/fleet/internal/custody"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

type journalAPI struct {
	dynamic.ResourceInterface
	object       *unstructured.Unstructured
	beforeUpdate func()
	onGet        func(context.Context)
	failUpdate   func(*unstructured.Unstructured) bool
}

type prepareJournalTest func(context.Context, Assignment) (any, *custody.Refusal)

func (prepare prepareJournalTest) Prepare(ctx context.Context, assignment Assignment) (any, *custody.Refusal) {
	return prepare(ctx, assignment)
}

func (api *journalAPI) Get(ctx context.Context, name string, _ metav1.GetOptions, _ ...string) (*unstructured.Unstructured, error) {
	if api.onGet != nil {
		api.onGet(ctx)
	}
	if api.object == nil || api.object.GetName() != name {
		return nil, apierrors.NewNotFound(JournalResource.GroupResource(), name)
	}
	return api.object.DeepCopy(), nil
}
func (api *journalAPI) Create(_ context.Context, obj *unstructured.Unstructured, _ metav1.CreateOptions, _ ...string) (*unstructured.Unstructured, error) {
	if api.object != nil {
		return nil, apierrors.NewAlreadyExists(JournalResource.GroupResource(), obj.GetName())
	}
	api.object = obj.DeepCopy()
	api.object.SetUID("original")
	api.object.SetResourceVersion("1")
	return api.object.DeepCopy(), nil
}
func (api *journalAPI) UpdateStatus(_ context.Context, obj *unstructured.Unstructured, _ metav1.UpdateOptions) (*unstructured.Unstructured, error) {
	if api.failUpdate != nil && api.failUpdate(obj) {
		return nil, errors.New("unconfirmed write")
	}
	if hook := api.beforeUpdate; hook != nil {
		api.beforeUpdate = nil
		hook()
	}
	if api.object.GetUID() != obj.GetUID() || api.object.GetResourceVersion() != obj.GetResourceVersion() {
		return nil, apierrors.NewConflict(JournalResource.GroupResource(), obj.GetName(), errors.New("stale"))
	}
	revision, _ := strconv.Atoi(obj.GetResourceVersion())
	api.object = obj.DeepCopy()
	api.object.SetResourceVersion(strconv.Itoa(revision + 1))
	return api.object.DeepCopy(), nil
}
