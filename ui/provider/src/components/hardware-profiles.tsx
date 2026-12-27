import { DeleteDialog } from './delete-dialog';
import { ProfileTable } from './profile-table';
import { ErrorOrRestrictedState, LoadingState } from './states';
import { PROVIDER_PROJECT, useDeleteMachineProfile, useMachineOfferings, useMachineProfiles } from '../lib/api';
import type { MachineProfile } from '../types';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { useCallback, useState } from 'react';

/** The Offerings page's Hardware profiles tab: the hardware an offering can include. */
export function HardwareProfiles({ show }: { show: (result: string) => void }) {
  const { data: profiles, isLoading, error, refetch } = useMachineProfiles();
  const isEmpty = !isLoading && !error && (profiles?.length ?? 0) === 0;
  const { data: offerings } = useMachineOfferings();
  const [deleting, setDeleting] = useState<MachineProfile>();
  const deletion = useDeleteMachineProfile();
  const startDelete = useCallback(
    (profile: MachineProfile) => {
      deletion.reset();
      setDeleting(profile);
    },
    [deletion.reset]
  );
  // Fleet doesn't stop a profile being deleted while offerings include it.
  const allowedBy = (offerings ?? [])
    .filter((o) => deleting && o.allowedProfiles.includes(deleting.name))
    .map((o) => o.label);

  return (
    <div className="flex min-w-0 flex-col gap-6" data-testid="fleet-plugin-profile-list">
      {isLoading && <LoadingState />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage={`You don't have permission to view MachineProfiles in ${PROVIDER_PROJECT}.`}
          onRetry={() => void refetch()}
        />
      )}

      {isEmpty && (
        <div data-testid="fleet-plugin-profile-empty">
          <EmptyContent
            title="No hardware profiles yet"
            subtitle="Hardware profiles describe the hardware an offering can include."
            className="w-full"
          />
        </div>
      )}

      {!isLoading && !error && profiles && profiles.length > 0 && (
        <ProfileTable profiles={profiles} onDelete={startDelete} />
      )}

      <DeleteDialog
        name={deleting?.name}
        resource="hardware profile"
        warning={
          allowedBy.length > 0
            ? `Offered by ${allowedBy.join(', ')}. Those offerings keep listing it, but consumers can't deploy it.`
            : 'No offering includes this hardware profile.'
        }
        onlyAsSeen
        pending={deletion.isPending}
        error={deletion.error}
        onConfirm={() =>
          deleting &&
          deletion.mutateAsync(deleting, { onSuccess: () => { show(`Deleted hardware profile ${deleting.name}.`); setDeleting(undefined); } })
        }
        onOpenChange={(open) => !open && setDeleting(undefined)}
      />
    </div>
  );
}
