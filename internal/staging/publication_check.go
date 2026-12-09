package staging

import (
	providerapi "go.datum.net/fleet/internal/api/provider/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
	"reflect"
)

// CurrentPublishedPair checks the publisher's exact provider-backed pair. It
// does not grant access; reservation and caller authorization are separate.
func CurrentPublishedPair(provider controller.ProjectIdentity, class *metal.MachineClass, offered *providerapi.MachineOffering, local, source *metal.MachineProfile) bool {
	return provider.Valid() && class.UID != "" && offered.UID != "" && local.UID != "" && source.UID != "" && class.Name == offered.Name && class.Spec.Source.PublisherRef == tenancy.Project(provider.RouteName) && class.Spec.Source.MachineOfferingRef.Name == offered.Name && ownedCopy(class, provider, offered) && local.Name == source.Name && ownedCopy(local, provider, source) && reflect.DeepEqual(local.Spec, source.Spec) && profilePublished(local) && offered.AllowsProfile(source.Name) && publishedPair(class, offered, provider, source.Name, false)
}
