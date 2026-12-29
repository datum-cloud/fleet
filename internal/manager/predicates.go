package manager

import (
	"encoding/json"
	"reflect"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// PrimaryPredicate prevents the projector's public status writes from feeding
// the coordinator. Spec generations, labels, annotations, deletion, and
// protected-finalizer changes remain events. Provider observations belong on
// dependency resources (for example Machine status), where DependencyPredicate
// routes their semantic status changes.
func PrimaryPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return true
			}
			return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() || e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() || !reflect.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) || !reflect.DeepEqual(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) || !reflect.DeepEqual(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) || !reflect.DeepEqual(e.ObjectOld.GetDeletionTimestamp(), e.ObjectNew.GetDeletionTimestamp())
		},
	}
}

// InstallationResultPredicate admits the Installation changes a Machine's OS
// status reads: its Machine, phase, result, resolved image and deletion. A
// step report during the install changes none of them.
func InstallationResultPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, ok := e.ObjectOld.(*fleetv1.Installation)
			updated, same := e.ObjectNew.(*fleetv1.Installation)
			if !ok || !same {
				return true
			}
			return old.UID != updated.UID || old.Generation != updated.Generation || !reflect.DeepEqual(old.DeletionTimestamp, updated.DeletionTimestamp) ||
				old.Status.Phase != updated.Status.Phase || !reflect.DeepEqual(old.Status.CompletedAt, updated.Status.CompletedAt) ||
				!reflect.DeepEqual(old.Status.Outcome, updated.Status.Outcome) || !reflect.DeepEqual(old.Status.ResolvedImage, updated.Status.ResolvedImage) ||
				old.Status.MachineUID != updated.Status.MachineUID
		},
	}
}

// DependencyPredicate includes relevant spec, status, labels, UID, finalizers,
// and deletion changes while ignoring resourceVersion and managed-field noise.
func DependencyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return true },
		UpdateFunc:  func(e event.UpdateEvent) bool { return semanticDigest(e.ObjectOld) != semanticDigest(e.ObjectNew) },
	}
}

func semanticDigest(object client.Object) string {
	if object == nil {
		return ""
	}
	data, err := json.Marshal(object)
	if err != nil {
		return "invalid"
	}
	var value map[string]any
	if json.Unmarshal(data, &value) != nil {
		return "invalid"
	}
	if metadata, ok := value["metadata"].(map[string]any); ok {
		delete(metadata, "resourceVersion")
		delete(metadata, "managedFields")
	}
	normalized, _ := json.Marshal(value)
	return string(normalized)
}
