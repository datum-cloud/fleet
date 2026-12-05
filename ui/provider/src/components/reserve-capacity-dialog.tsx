import { readFailure, writeFailure } from '../lib/failure';
import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { ControlledFormSelect } from './form-select';
import { keepOpen, RevalidateAfterSubmit } from './offering-dialog';
import { CapacityStateBadge } from './state-popover';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, useMachineOfferings, useOfferingAssignments } from '../lib/api';
import { offeringHref } from '../lib/links';
import { projectHasOfferingFor } from '../lib/offerings';
import { customerProjects, fetchCapacity, useProjectLabelState, useReserveCapacity } from '../lib/reservation';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { TriangleAlert } from 'lucide-react';
import { useState } from 'react';
import { Link, useParams } from 'react-router';
import { z } from 'zod';

const CHOOSE = 'Choose a project.';
const chooseSchema = z.object({ project: z.string({ error: CHOOSE }).optional() }).refine((values) => !!values.project, { path: ['project'], message: CHOOSE });
const releaseSchema = z.object({ project: z.string().optional() });

/** What the dialog shows after a write the API refused because someone else changed the capacity first. */
export const CHANGED = 'Changed by someone else. Reloaded.';

// What a reservation does, true to Fleet's allocator: only the chosen project
// can be given the server, and it is given it when that project creates a
// Machine from an offering that sells the server's pool. The sentence holds
// whether or not the project has such an offering; when it has none, an
// amber line says so, with the Offerings tab one click away.
function Effect({ mode, capacity, label }: { mode: ReservationMode; capacity: CapacityTableRow; label: (name: string) => string }) {
  const project = Form.useWatch<string>('project');
  const { slug } = useParams();
  const offerings = useMachineOfferings();
  const assignments = useOfferingAssignments();
  if (mode === 'release') {
    return <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">Any project with an offering for this pool can use the server again.</Text>;
  }
  const who = project ? `Only ${label(project)}` : 'Only this project';
  const covered = project ? projectHasOfferingFor(capacity, project, offerings.data, assignments.data) : undefined;
  // The one offering that sells the pool, when there is one, opens directly.
  const selling = offerings.data?.filter((o) => o.capacityNamespace === capacity.namespace && o.capacityPool === capacity.pool);
  return (
    <>
      <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">
        {who} can use the server. It takes the server when it creates a Machine from an offering for this pool.
      </Text>
      {covered === false && (
        <p className="fleet-reserve-warning" data-testid="fleet-plugin-reserve-no-offering">
          <TriangleAlert size={14} aria-hidden="true" />
          No active offering for {capacity.pool ?? 'this server'} is assigned to this project.{' '}
          <Link className="fleet-link" to={offeringHref(`/plugins/${slug}`, selling?.length === 1 ? selling[0].name : undefined)}>Offerings</Link>
        </p>
      )}
    </>
  );
}

const TITLE: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Change reservation of', release: 'Release reservation of' };
const SUBMIT: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Save', release: 'Release' };

/** What the page says once the write is done. */
export function reservationResult(mode: ReservationMode, server: string, project: string | undefined): string {
  if (mode === 'release') return `Released the reservation of ${server}.`;
  return mode === 'change' ? `${server} is now reserved for ${project}.` : `Reserved ${server} for ${project}.`;
}

/**
 * Reserves one server for a project, moves its reservation, or releases it.
 * The capacity is read again when the dialog opens, and the write is guarded
 * by the version that read returned: when someone else changed the server
 * first, the API refuses it, the dialog says so and shows the server as it
 * is now. Projects are listed once their labels have answered and are
 * written by resource name.
 */
export function ReserveCapacityDialog({
  capacity,
  mode = 'reserve',
  onClose,
  onDone,
}: {
  capacity: CapacityTableRow | undefined;
  mode?: ReservationMode;
  onClose: () => void;
  /** Called with what the write did, once it is done. */
  onDone?: (result: string) => void;
}) {
  const choosing = mode !== 'release';
  const live = useQuery({
    queryKey: [PLUGIN_ID, 'machinecapacity', capacity?.namespace, capacity?.name],
    queryFn: () => fetchCapacity(capacity!),
    enabled: !!capacity,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  });
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!capacity && choosing, retry: false });
  const reservedFor = live.data ? live.data.reservedFor : capacity?.reservedFor;
  const names = (projects.data ?? []).filter((name) => mode !== 'change' || name !== reservedFor);
  const labels = useProjectLabelState([...names, reservedFor]);
  const reservation = useReserveCapacity();
  const [changed, setChanged] = useState(false);
  const close = () => {
    reservation.reset();
    setChanged(false);
    onClose();
  };
  // Form.Dialog closes once this settles and stays open when it throws, so a
  // refused write keeps the dialog open with its reason.
  const save = async (project?: string) => {
    if (!capacity || !live.data) return;
    setChanged(false);
    try {
      await reservation.mutateAsync({ capacity: { ...capacity, resourceVersion: live.data.resourceVersion }, project });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409) {
        setChanged(true);
        void live.refetch();
      }
      throw error;
    }
    onDone?.(reservationResult(mode, capacity.label, project && labels.label(project)));
  };
  const failure = reservation.error && !changed ? writeFailure(reservation.error).reason : undefined;
  const readError = live.error ?? (choosing ? projects.error : null);
  const loading = live.isPending || (choosing && (projects.isPending || labels.pending));
  return (
    <ConformAdapter>
      <Form.Dialog
        // Cancel and Escape close it; the header X has no accessible name and would take first focus.
        showHeaderClose={false}
        key={`${capacity?.namespace}/${capacity?.name}/${mode}`}
        open={!!capacity}
        onOpenChange={(open) => !open && close()}
        title={`${TITLE[mode]} ${capacity?.label ?? ''}`}
        schema={choosing ? chooseSchema : releaseSchema}
        defaultValues={{ project: '' }}
        onSubmit={(values) => save(choosing ? values.project : undefined)}
        onError={keepOpen}
        loading={reservation.isPending || live.isPending}
        submitType={mode === 'release' ? 'danger' : 'primary'}
        submitText={SUBMIT[mode]}
        submitTextLoading={live.isPending ? 'Reading…' : 'Saving...'}
        className="w-full focus:ring-0 focus:outline-none sm:max-w-lg">
        <div className="space-y-4 px-5" data-testid="fleet-plugin-reserve-capacity-form">
          {choosing && <RevalidateAfterSubmit />}
          {changed && (
            <Alert variant="warning" data-testid="fleet-plugin-reserve-changed">
              <AlertDescription>{CHANGED}</AlertDescription>
            </Alert>
          )}
          {(failure || readError) && (
            <Alert variant="destructive">
              <AlertDescription>{failure ?? readFailure(readError).reason}</AlertDescription>
            </Alert>
          )}
          {choosing && (
            <Form.Field name="project" label="Project" required>
              <ControlledFormSelect placeholder={loading ? 'Loading…' : 'Choose a project'} disabled={loading || !names.length}>
                {!loading &&
                  [...names].sort((a, b) => labels.label(a).localeCompare(labels.label(b))).map((name) => (
                    <Form.SelectItem key={name} value={name}>
                      {labels.label(name)}
                    </Form.SelectItem>
                  ))}
              </ControlledFormSelect>
            </Form.Field>
          )}
          {/* After the choice, so the dialog opens on it rather than on this badge. */}
          {capacity && (
            <div className="flex flex-wrap items-center gap-2">
              <CapacityStateBadge state={capacity.state} />
              {reservedFor && <Text textColor="muted" data-testid="fleet-plugin-reserve-current">Reserved for {labels.label(reservedFor)}</Text>}
            </div>
          )}
          {capacity && <Effect mode={mode} capacity={capacity} label={labels.label} />}
        </div>
      </Form.Dialog>
    </ConformAdapter>
  );
}
