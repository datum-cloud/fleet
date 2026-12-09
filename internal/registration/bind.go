package registration

import (
	"context"
	"errors"
	"slices"

	"go.datum.net/fleet/internal/allocation"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/milo"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	authentication "k8s.io/api/authentication/v1"
	authorization "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ReviewMachineBind checks a freshly authenticated actor against the creator
// on the live Machine. The caller must not synthesize groups or routing extras.
func ReviewMachineBind(ctx context.Context, project Project, actor authentication.UserInfo, machine *metal.Machine, entitlementUID types.UID) error {
	route, err := projectName(actor)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != route || project.Client == nil || entitlementUID == "" || machine == nil || machine.UID == "" || machine.DeletionTimestamp != nil || !slices.Contains(machine.Finalizers, allocation.MachineFinalizer) || actor.UID == "" || machine.Spec.Creator == nil || *machine.Spec.Creator != (metal.MachineCreator{Username: actor.Username, UID: actor.UID}) {
		return errors.New("physical bind requires the authenticated Machine creator in its current project")
	}
	if machine.Name == "" || machine.Namespace == "" || machine.Spec.MachineClassRef.Name == "" || machine.Spec.MachineProfileRef.Name == "" || machine.Spec.LocationRef.Name == "" || len(machine.Spec.NetworkInterfaces) != 0 || machine.Spec.InitialInstallationRef != nil || machine.Spec.PowerState != "" && machine.Spec.PowerState != "Off" {
		return errors.New("unsupported physical Machine request")
	}
	for _, check := range []authorization.ResourceAttributes{{Verb: "create", Resource: "machines", Namespace: machine.Namespace}, {Verb: "use", Resource: "machineclasses", Name: machine.Spec.MachineClassRef.Name}, {Verb: "use", Resource: "machineprofiles", Name: machine.Spec.MachineProfileRef.Name}} {
		check.Group, check.Version = metal.GroupVersion.Group, metal.GroupVersion.Version
		if err := Authorize(ctx, project, actor, check); err != nil {
			return err
		}
	}
	var entitlement services.ServiceEntitlement
	if err := project.Client.Get(ctx, client.ObjectKey{Name: milo.EntitlementName}, &entitlement); err != nil {
		return err
	}
	if entitlement.UID != entitlementUID || !activeMetalEntitlement(&entitlement) {
		return errors.New("Metal entitlement lifetime is no longer active")
	}
	return nil
}
