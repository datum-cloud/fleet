import { CreateProfileDialog } from '../components/create-profile-dialog';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { ProfileTable } from '../components/profile-table';
import { ResultNote, useResult } from '../components/result-note';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import {
  PROVIDER_PROJECT,
  useDeleteMachineProfile,
  useMachineOfferings,
  useMachineProfiles,
} from '../lib/api';
import type { MachineProfile } from '../types';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { useCallback, useState } from 'react';

export default function MachineProfileList() {
  const { data: profiles, isLoading, error, refetch } = useMachineProfiles();
  const isEmpty = !isLoading && !error && (profiles?.length ?? 0) === 0;
  const { data: offerings } = useMachineOfferings();
  const [deleting, setDeleting] = useState<MachineProfile>();
  const { result, show, clear } = useResult();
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
    <FleetPage title="Profiles" testId="fleet-plugin-profile-list" actions={<CreateProfileDialog onDone={show} />}>
      {isLoading && <LoadingState />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage={`You don't have permission to view MachineProfiles in ${PROVIDER_PROJECT}.`}
          onRetry={() => void refetch()}
        />
      )}

      <ResultNote result={result} onDismiss={clear} />

      {isEmpty && (
        <div data-testid="fleet-plugin-profile-empty">
          <EmptyContent
            title="No profiles yet"
            subtitle="Profiles describe the hardware an offering can include."
            className="w-full"
          />
        </div>
      )}

      {!isLoading && !error && profiles && profiles.length > 0 && (
        <ProfileTable profiles={profiles} onDelete={startDelete} />
      )}

      <DeleteDialog
        name={deleting?.name}
        resource="profile"
        warning={
          allowedBy.length > 0
            ? `Offered by ${allowedBy.join(', ')}. Those offerings keep listing it, but consumers can't deploy it.`
            : 'No offering includes this profile.'
        }
        pending={deletion.isPending}
        error={deletion.error}
        onConfirm={() =>
          deleting &&
          deletion.mutate(deleting.name, { onSuccess: () => { show(`Deleted profile ${deleting.name}.`); setDeleting(undefined); } })
        }
        onOpenChange={(open) => !open && setDeleting(undefined)}
      />
    </FleetPage>
  );
}
