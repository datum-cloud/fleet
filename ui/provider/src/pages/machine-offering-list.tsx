import { AddAssignmentDialog, AssignmentProfilesDialog, AssignmentStateDialog } from '../components/assignment-dialogs';
import { AssignmentTable, assignmentRows, type AssignmentRow } from '../components/assignment-table';
import { DeleteDialog } from '../components/delete-dialog';
import { FleetPage } from '../components/fleet-page';
import { CreateOfferingDialog, EditOfferingDialog } from '../components/offering-dialog';
import { OfferingTable, shownOfferings, type ShownOffering } from '../components/offering-table';
import { ResultNote, useResult } from '../components/result-note';
import { ErrorOrRestrictedState, LoadingState } from '../components/states';
import {
  PROVIDER_PROJECT,
  useDeleteMachineOffering,
  useDeleteOfferingAssignment,
  useMachineCapacities,
  useMachineOfferings,
  useMachineProfiles,
  useOfferingAssignments,
} from '../lib/api';
import { sortAssignments } from '../lib/offerings';
import { readFailure } from '../lib/failure';
import { useMachineAllocations } from '../lib/machines';
import { useProjectLabels, withBinding } from '../lib/reservation';
import { Button } from '@datum-cloud/datum-ui/button';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { useSearchParams } from 'react-router';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useCallback, useMemo, useState } from 'react';

export default function MachineOfferingList() {
  const { data: offerings, isLoading, error, refetch } = useMachineOfferings();
  const assignments = useOfferingAssignments();
  const capacity = useMachineCapacities();
  // Counted with the Machine each allocation names, as the Capacity tab counts them.
  const allocations = useMachineAllocations(!!capacity.data?.length);
  const profileList = useMachineProfiles();
  const capacities = useMemo(
    () => (capacity.error ? ('unknown' as const) : capacity.data?.map((c) => withBinding(c, allocations.data))),
    [capacity.error, capacity.data, allocations.data]
  );
  const profiles = useMemo(() => profileList.data && new Map(profileList.data.map((p) => [p.name, p.spec])), [profileList.data]);

  // ?offering= narrows the page to one offering and its assignments, ?pool= to
  // the offerings that sell one capacity pool: links from other tabs open them.
  const [params, setParams] = useSearchParams();
  const only = params.get('offering') ?? '';
  const pool = params.get('pool') ?? '';
  const showAll = () => setParams((previous) => { const next = new URLSearchParams(previous); next.delete('offering'); next.delete('pool'); return next; }, { replace: true });
  const all = useMemo(() => shownOfferings(offerings ?? []), [offerings]);
  const shown = useMemo(() => all.filter((o) => (!only || o.name === only) && (!pool || o.capacityPool === pool)), [all, only, pool]);
  const shownNames = useMemo(() => new Set(shown.map((o) => o.name)), [shown]);
  const { result, show, clear } = useResult();
  const byName = useMemo(() => new Map(all.map((o) => [o.name, o])), [all]);
  const projectLabel = useProjectLabels((assignments.data ?? []).map((a) => (a.audience.kind === 'project' ? a.audience.project : undefined)));
  const rows = useMemo(() => {
    const offeringLabel = (name: string) => byName.get(name)?.shown ?? name;
    const listed = (assignments.data ?? []).filter((a) => (!only || a.offering === only) && (!pool || shownNames.has(a.offering)));
    return assignmentRows(sortAssignments(listed, offeringLabel, projectLabel), offeringLabel, projectLabel);
  }, [assignments.data, byName, projectLabel, only, pool, shownNames]);

  const [editing, setEditing] = useState<ShownOffering>();
  const [assigning, setAssigning] = useState<ShownOffering>();
  const [deletingOffering, setDeletingOffering] = useState<ShownOffering>();
  const [changingProfiles, setChangingProfiles] = useState<AssignmentRow>();
  const [changingState, setChangingState] = useState<AssignmentRow>();
  const [deletingAssignment, setDeletingAssignment] = useState<AssignmentRow>();
  const offeringDeletion = useDeleteMachineOffering();
  const assignmentDeletion = useDeleteOfferingAssignment();
  const startDeleteOffering = useCallback(
    (offering: ShownOffering) => {
      offeringDeletion.reset();
      setDeletingOffering(offering);
    },
    [offeringDeletion.reset]
  );
  const startDeleteAssignment = useCallback(
    (row: AssignmentRow) => {
      assignmentDeletion.reset();
      setDeletingAssignment(row);
    },
    [assignmentDeletion.reset]
  );

  const isEmpty = !isLoading && !error && all.length === 0;
  const missing = !isLoading && !error && all.length > 0 && shown.length === 0;
  const loaded = !isLoading && !error && shown.length > 0;
  // Assignments stay listed when their offering is gone, or when offerings
  // can't be read, so they can still be seen and deleted.
  const showAssignments = !isLoading && (loaded || !!assignments.error || rows.length > 0);
  const deletingCount = deletingOffering ? (assignments.data ?? []).filter((a) => a.offering === deletingOffering.name).length : 0;

  return (
    <FleetPage title="Offerings" testId="fleet-plugin-offering-list" actions={<CreateOfferingDialog capacities={capacities} onDone={show} />}>
      {isLoading && <LoadingState />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage={`You don't have permission to view MachineOfferings in ${PROVIDER_PROJECT}.`}
          onRetry={() => void refetch()}
        />
      )}

      <ResultNote result={result} onDismiss={clear} />

      {(only || pool) && !isLoading && !error && (
        <p className="fleet-filter-note" data-testid="fleet-plugin-offering-filter">
          <Text as="span" textColor="muted">
            {only ? (missing ? `No offering is named ${only}.` : `Showing ${byName.get(only)?.shown ?? only} only.`) : missing ? `No offering sells ${pool}.` : `Offerings for ${pool}`}
          </Text>{' '}
          <Button type="secondary" theme="link" size="link" htmlType="button" className="fleet-link" onClick={showAll}>Show all</Button>
        </p>
      )}

      {isEmpty && (
        <div data-testid="fleet-plugin-offering-empty">
          <EmptyContent title="No offerings yet" className="w-full" />
        </div>
      )}

      {loaded && (
        <OfferingTable offerings={shown} capacities={allocations.isPending && capacity.data?.length ? undefined : capacities} profiles={profiles} bindingError={allocations.error ? readFailure(allocations.error).reason : undefined} onAssign={setAssigning} onEdit={setEditing} onDelete={startDeleteOffering} />
      )}

      {showAssignments && (
        <section aria-labelledby="fleet-plugin-assignments-heading" className="flex flex-col gap-3" data-testid="fleet-plugin-assignments">
          <Text as="h2" id="fleet-plugin-assignments-heading" weight="semibold">
            Assignments
          </Text>
          {assignments.isLoading && <LoadingState />}
          {!assignments.isLoading && assignments.error && (
            <ErrorOrRestrictedState
              error={assignments.error}
              restrictedMessage={`You don't have permission to view MachineOfferingAssignments in ${PROVIDER_PROJECT}.`}
              onRetry={() => void assignments.refetch()}
            />
          )}
          {!assignments.isLoading && !assignments.error && rows.length === 0 && (
            <Text as="p" textColor="muted" data-testid="fleet-plugin-assignment-empty">
              None
            </Text>
          )}
          {rows.length > 0 && (
            <AssignmentTable rows={rows} onProfiles={setChangingProfiles} onState={setChangingState} onDelete={startDeleteAssignment} />
          )}
        </section>
      )}

      <EditOfferingDialog offering={editing} capacities={capacities} onClose={() => setEditing(undefined)} onDone={show} />
      <AddAssignmentDialog offering={assigning} assignments={assignments.data ?? []} onClose={() => setAssigning(undefined)} onDone={show} />
      <AssignmentProfilesDialog
        assignment={changingProfiles}
        supported={(changingProfiles && byName.get(changingProfiles.offering)?.allowedProfiles) ?? []}
        onClose={() => setChangingProfiles(undefined)}
        onDone={show}
      />
      <AssignmentStateDialog assignment={changingState} onClose={() => setChangingState(undefined)} onDone={show} />

      <DeleteDialog
        name={deletingOffering?.name}
        label={deletingOffering?.shown}
        resource="offering"
        warning={assignments.data ? `With ${deletingCount} assignment${deletingCount === 1 ? '' : 's'}` : undefined}
        pending={offeringDeletion.isPending}
        error={offeringDeletion.error}
        onConfirm={async () => {
          if (!deletingOffering) return;
          await offeringDeletion.mutateAsync(deletingOffering.name);
          show(`Deleted ${deletingOffering.shown}.`);
        }}
        onOpenChange={(open) => !open && setDeletingOffering(undefined)}
      />
      <DeleteDialog
        name={deletingAssignment?.name}
        resource="assignment"
        pending={assignmentDeletion.isPending}
        error={assignmentDeletion.error}
        onConfirm={async () => {
          if (!deletingAssignment) return;
          await assignmentDeletion.mutateAsync(deletingAssignment.name);
          show(`Deleted the assignment ${deletingAssignment.shown}.`);
        }}
        onOpenChange={(open) => !open && setDeletingAssignment(undefined)}
      />
    </FleetPage>
  );
}
