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

// RecordInstallationsAfterBind lists the Installations that name an adopted
// allocation's Machine and writes them, once, to its
// status.installationsSeenAfterBind, with the resource version the
// allocation was read at. The caller calls it only once the allocation
// exists, so an Installation created while the Machine was being bound,
// after its caller listed the Installations for the spec, is in this list.
// The reader must read the consumer project past any cache. A record already
// written is kept, a stale read of the allocation fails on its resource
// version, and on success the allocation holds the record.
func (a *Allocator) RecordInstallationsAfterBind(ctx context.Context, allocation *fleetv1.MachineAllocation, reader client.Reader) error {
	if !allocation.Spec.Adopted() || allocation.Status.InstallationsSeenAfterBind != nil {
		return nil
	}
	if reader == nil {
		return fmt.Errorf("%w: Fleet could not read the Machine's Installations", ErrCreatedBeforeAdoption)
	}
	names, err := ListInstallations(ctx, reader, allocation.Spec.MachineRef.Namespace, allocation.Spec.MachineRef.Name)
	if err != nil {
		return err
	}
	record := allocation.DeepCopyObject().(*fleetv1.MachineAllocation)
	record.Status.InstallationsSeenAfterBind = names
	if err := a.Provider.Status().Patch(ctx, record, client.MergeFromWithOptions(allocation, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	*allocation = *record
	return nil
}

// checkCreatedAfterBind refuses an Installation that existed before the
// Machine was bound to an adopted server. The customer asked for it without
// knowing the server would be one that runs a workload, and Fleet runs
// nothing on that server that its owner did not ask for after the bind.
//
// The Installation is in the consumer project and the allocation is in the
// provider project, which can be another API server, so creation times are
// never compared. Two records name the Installations to refuse. The
// allocation's immutable spec.installationsAtBind lists those that existed
// just before it was made. status.installationsSeenAfterBind lists those
// that existed once it was made, which also covers one created between that
// first list and the allocation's create. An Installation named in either is
// refused. One created after the bind but before the second list is refused
// too; its owner creates a new one.
//
// The Machine's handler takes the second list as soon as the allocation
// exists. Until it is written, the first Installation read takes it here,
// and judges against it: a failed read or write returns its error and
// installs nothing, and a missing reader refuses. An adopted allocation made
// before the spec record existed has no machineGeneration either; it is
// judged by the second list alone. Fleet never installs on a missing record.
func (a *Allocator) checkCreatedAfterBind(ctx context.Context, allocation *fleetv1.MachineAllocation, request Installation) error {
	if allocation.Spec.MachineGeneration != 0 && allocation.Spec.InstallationsAtBind == nil {
		return fmt.Errorf("%w: the allocation records no Installations from the bind", ErrCreatedBeforeAdoption)
	}
	if err := a.RecordInstallationsAfterBind(ctx, allocation, request.Consumer); err != nil {
		return err
	}
	if allocation.Status.InstallationsSeenAfterBind == nil {
		return errors.New("allocation: the Installations seen after the bind are not recorded yet")
	}
	name := request.Installation.Name
	for _, recorded := range []*[]string{allocation.Spec.InstallationsAtBind, allocation.Status.InstallationsSeenAfterBind} {
		if recorded != nil && slices.Contains(*recorded, name) {
			return ErrCreatedBeforeAdoption
		}
	}
	return nil
}

// IsCreatedBeforeAdoption reports whether err refuses an Installation made
// before the bind.
func IsCreatedBeforeAdoption(err error) bool { return errors.Is(err, ErrCreatedBeforeAdoption) }
