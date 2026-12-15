package allocation

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// MaxRecordedInstallations bounds the Installations one allocation records
// for its Machine. A Machine with more cannot bind adopted capacity.
const MaxRecordedInstallations = 256

// ListInstallations returns the names of the Installations in the Machine's
// namespace that name the Machine, sorted. The result is never nil, so an
// empty list is a record that none existed. The reader must read the
// consumer project past any cache: an Installation the cache has not seen
// yet would otherwise count as created after the bind.
func ListInstallations(ctx context.Context, reader client.Reader, namespace, machine string) (*[]string, error) {
	var list fleetv1.InstallationList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	names := []string{}
	for index := range list.Items {
		if list.Items[index].Spec.MachineRef.Name == machine {
			names = append(names, list.Items[index].Name)
		}
	}
	slices.Sort(names)
	if len(names) > MaxRecordedInstallations {
		return nil, fmt.Errorf("allocation: Machine %s/%s has %d Installations, more than the %d an adopted allocation records", namespace, machine, len(names), MaxRecordedInstallations)
	}
	return &names, nil
}

// checkCreatedAfterBind refuses an Installation that existed before the
// Machine was bound to an adopted server. The customer asked for it without
// knowing the server would be one that runs a workload, and Fleet runs
// nothing on that server that its owner did not ask for after the bind.
//
// The Installation is in the consumer project and the allocation is in the
// provider project, which can be another API server, so creation times are
// never compared. The allocation records the names of the Installations that
// existed when it was made, in its immutable spec, and the Installation is
// refused when its name is among them. Binding adopted capacity needs that
// record, and an allocation without it serves no Installation.
//
// An adopted allocation made before the record existed has no machineGeneration
// either. The first Installation read for it lists the Machine's
// Installations, writes them to the allocation's status with the resource
// version the decision was made on, and then judges against that list. A read
// or write that fails returns its error and installs nothing; a reader that
// is missing refuses. Fleet never installs on a missing record. That list can hold the very Installation being read,
// which is then refused, and its owner creates a new one.
func (a *Allocator) checkCreatedAfterBind(ctx context.Context, allocation *fleetv1.MachineAllocation, request Installation) error {
	name := request.Installation.Name
	recorded := allocation.Spec.InstallationsAtBind
	if allocation.Spec.MachineGeneration == 0 {
		recorded = allocation.Status.FirstSeenInstallations
		if recorded == nil {
			if request.Consumer == nil {
				return fmt.Errorf("%w: Fleet could not read the Machine's Installations", ErrCreatedBeforeAdoption)
			}
			names, err := ListInstallations(ctx, request.Consumer, request.Installation.Namespace, request.Installation.Spec.MachineRef.Name)
			if err != nil {
				return err
			}
			record := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
			record.Status.FirstSeenInstallations = names
			if err := a.Provider.Status().Patch(ctx, record, client.MergeFromWithOptions(allocation, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
			recorded = names
		}
	}
	if recorded == nil {
		return fmt.Errorf("%w: the allocation records no Installations from the bind", ErrCreatedBeforeAdoption)
	}
	if slices.Contains(*recorded, name) {
		return ErrCreatedBeforeAdoption
	}
	return nil
}

// IsCreatedBeforeAdoption reports whether err refuses an Installation made
// before the bind.
func IsCreatedBeforeAdoption(err error) bool { return errors.Is(err, ErrCreatedBeforeAdoption) }
