import { readFailure, writeFailure } from '../lib/failure';
import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { ControlledFormSelect } from './form-select';
import { keepOpen, RevalidateAfterSubmit } from './offering-dialog';
import { CapacityStateBadge } from './state-popover';
import { CAPACITY_TONE_BADGE, StatusBadge } from './status-badge';
import { ApiError, PLUGIN_ID, PROVIDER_PROJECT, useMachineOfferings, useOfferingAssignments } from '../lib/api';
import { projectRef, sameConsumer, type ConsumerRef } from '../lib/capacity-state';
import { offeringHref, offeringsForPoolHref } from '../lib/links';
import { inOfferingPool, projectHasOfferingFor } from '../lib/offerings';
import { customerProjects, fetchCapacity, useProjectLabelState, useReserveCapacity } from '../lib/reservation';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { TriangleAlert } from 'lucide-react';
import { useEffect, useRef, useState } from 'react';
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
// amber line says so, with the Offerings tab narrowed to the pool one click
// away (the offering itself when exactly one sells the pool).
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
  // The one offering that sells the server, when there is one, opens directly; otherwise its pool's offerings.
  const selling = offerings.data?.filter((o) => inOfferingPool(capacity, o));
  const base = `/plugins/${slug}`;
  const to = selling?.length === 1 ? offeringHref(base, selling[0].name) : capacity.pool ? offeringsForPoolHref(base, capacity.pool) : offeringHref(base);
  return (
    <>
      <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">
        {who} can use the server. It takes the server when it creates a Machine from an offering for this pool.
      </Text>
      {covered === false && (
        <p className="fleet-reserve-warning" data-testid="fleet-plugin-reserve-no-offering">
          <TriangleAlert size={14} aria-hidden="true" />
          No active offering for {capacity.pool ?? 'this server'} is assigned to this project.{' '}
          <Link className="fleet-link" to={to}>Offerings</Link>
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

type Reservation = Pick<MachineCapacity, 'reservedFor' | 'reservedForRef'>;

const holderRef = (capacity: Reservation): ConsumerRef | undefined => capacity.reservedForRef ?? (capacity.reservedFor ? projectRef(capacity.reservedFor) : undefined);

/** What the dialog may write, decided from the capacity as it was just read. */
export interface ReservationPlan {
  /** The mode the write takes: a server reserved now is changed, one reserved for nobody is reserved. */
  mode: ReservationMode;
  /** Why nothing may be written now: Save is off and says nothing else. */
  blocked?: string;
  /** The reservation differs from the row that was opened: the dialog says how before anything is chosen. */
  moved?: string;
}

/**
 * Reads the live capacity against the row the dialog was opened from. Save
 * stays off until the live read answers with a version to guard the write
 * with. Reserve on a server someone reserved meanwhile becomes Change, which
 * shows the current holder and asks for a project again, so a newer
 * reservation is never overwritten silently; Release of a server no longer
 * reserved writes nothing.
 */
export function reservationPlan(
  mode: ReservationMode,
  opened: Reservation,
  live: { pending: boolean; error?: unknown; data?: Reservation & Pick<MachineCapacity, 'resourceVersion'> },
  label: (project: string) => string = (project) => project
): ReservationPlan {
  if (live.pending) return { mode, blocked: 'Reading the server…' };
  if (live.error) return { mode, blocked: readFailure(live.error).reason };
  if (!live.data) return { mode, blocked: 'The server could not be read.' };
  if (!live.data.resourceVersion) return { mode, blocked: 'The server was read without a version, so a write cannot be guarded.' };
  const before = holderRef(opened);
  const now = holderRef(live.data);
  const who = live.data.reservedFor ? label(live.data.reservedFor) : now ? `${now.kind} ${now.name}` : undefined;
  const moved = (before && now ? !sameConsumer(before, now) : before !== now) ? (who ? `Changed since you opened it: now reserved for ${who}.` : 'Changed since you opened it: no longer reserved.') : undefined;
  if (mode === 'release') return now ? { mode, moved } : { mode, moved, blocked: 'Not reserved.' };
  return { mode: now ? 'change' : 'reserve', moved };
}

/**
 * Reserves one server for a project, moves its reservation, or releases it.
 * The capacity is read again when the dialog opens, and Save stays off until
 * that read answers with a version; the write is guarded by it. When the
 * read shows a reservation other than the row's, the dialog says so and
 * becomes Change. When someone else changes the server first, the API
 * refuses the write, the dialog says so and shows the server as it is now.
 * Projects are listed once their labels have answered, the Project field
 * takes focus once it can be used, and projects are written by resource
 * name. The dialog closes only after a write.
 */
export function ReserveCapacityDialog({
  capacity,
  mode: opened = 'reserve',
  onClose,
  onDone,
}: {
  capacity: CapacityTableRow | undefined;
  mode?: ReservationMode;
  onClose: () => void;
  /** Called with what the write did, once it is done. */
  onDone?: (result: string) => void;
}) {
  const live = useQuery({
    queryKey: [PLUGIN_ID, 'machinecapacity', capacity?.namespace, capacity?.name],
    queryFn: () => fetchCapacity(capacity!),
    enabled: !!capacity,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  });
  const choosingAtAll = opened !== 'release';
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!capacity && choosingAtAll, retry: false });
  const reservedFor = live.data ? live.data.reservedFor : capacity?.reservedFor;
  const labels = useProjectLabelState([...(projects.data ?? []), reservedFor]);
  const plan = reservationPlan(opened, capacity ?? {}, { pending: live.isPending, error: live.error, data: live.data }, labels.label);
  const mode = plan.mode;
  const choosing = mode !== 'release';
  const names = (projects.data ?? []).filter((name) => mode !== 'change' || name !== reservedFor);
  const reservation = useReserveCapacity();
  const [changed, setChanged] = useState(false);
  const close = () => {
    reservation.reset();
    setChanged(false);
    onClose();
  };
  const listing = choosing && (projects.isPending || labels.pending);
  const blocked = plan.blocked ?? (choosing && projects.error ? readFailure(projects.error).reason : undefined);
  // Throws rather than return without a write, so the dialog never closes as if it saved.
  const save = async (project?: string) => {
    if (!capacity || !live.data?.resourceVersion || blocked) throw new Error(blocked ?? 'The server could not be read.');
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
    close();
  };
  const failure = reservation.error && !changed ? writeFailure(reservation.error).reason : undefined;
  // The read's own failure is the alert; Save names nothing more.
  const readError = live.error ?? (choosing ? projects.error : null);
  const notice = !readError && !live.isPending && plan.blocked;
  return (
    <ConformAdapter>
      <Dialog open={!!capacity} onOpenChange={(open) => !open && !reservation.isPending && close()}>
        <Dialog.Content className="w-full focus:ring-0 focus:outline-none sm:max-w-lg">
          <Form.Root
            // A change of mode, from the live read, starts the choice again.
            key={`${capacity?.namespace}/${capacity?.name}/${mode}`}
            schema={choosing ? chooseSchema : releaseSchema}
            defaultValues={{ project: '' }}
            mode="onSubmit"
            onSubmit={(values: { project?: string }) => save(choosing ? values.project : undefined)}
            onError={keepOpen}
            isSubmitting={reservation.isPending}
            className="space-y-0">
            <Dialog.Header title={`${TITLE[mode]} ${capacity?.label ?? ''}`} className="border-b" />
            <Dialog.Body className="space-y-0">
              <div className="space-y-4 px-5" data-testid="fleet-plugin-reserve-capacity-form">
                {choosing && <RevalidateAfterSubmit />}
                {changed && (
                  <Alert variant="warning" data-testid="fleet-plugin-reserve-changed">
                    <AlertDescription>{CHANGED}</AlertDescription>
                  </Alert>
                )}
                {!changed && plan.moved && (
                  <Alert variant="warning" data-testid="fleet-plugin-reserve-moved">
                    <AlertDescription>{plan.moved}</AlertDescription>
                  </Alert>
                )}
                {(failure || readError || notice) && (
                  <Alert variant="destructive" data-testid="fleet-plugin-reserve-blocked">
                    <AlertDescription>{failure ?? (readError ? readFailure(readError).reason : notice)}</AlertDescription>
                  </Alert>
                )}
                {choosing && (
                  <Form.Field name="project" label="Project" required>
                    <ProjectChoice focus={!listing && !blocked && !!names.length}>
                      <ControlledFormSelect placeholder={listing ? 'Loading…' : 'Choose a project'} disabled={listing || !!blocked || !names.length}>
                        {!listing &&
                          [...names].sort((a, b) => labels.label(a).localeCompare(labels.label(b))).map((name) => (
                            <Form.SelectItem key={name} value={name}>
                              {labels.label(name)}
                            </Form.SelectItem>
                          ))}
                      </ControlledFormSelect>
                    </ProjectChoice>
                  </Form.Field>
                )}
                {capacity && (
                  <div className="flex flex-wrap items-center gap-2">
                    {/* Not focusable while the dialog reads, so first focus never lands on it. The
                        row's badge is dropped once the live read shows it is out of date. */}
                    {plan.moved ? null : listing || live.isPending
                      ? <StatusBadge type={CAPACITY_TONE_BADGE[capacity.state.tone]}>{capacity.state.label}</StatusBadge>
                      : <CapacityStateBadge state={capacity.state} />}
                    {reservedFor && <Text textColor="muted" data-testid="fleet-plugin-reserve-current">Reserved for {labels.label(reservedFor)}</Text>}
                  </div>
                )}
                {capacity && <Effect mode={mode} capacity={capacity} label={labels.label} />}
              </div>
            </Dialog.Body>
            <Dialog.Footer className="border-t">
              <Form.Button type="quaternary" theme="outline" onClick={close} disableOnSubmit>
                Cancel
              </Form.Button>
              <Form.Submit type={mode === 'release' ? 'danger' : 'primary'} disabled={!!blocked || listing || reservation.isPending} loading={reservation.isPending}>
                {live.isPending ? 'Reading…' : reservation.isPending ? 'Saving...' : SUBMIT[mode]}
              </Form.Submit>
            </Dialog.Footer>
          </Form.Root>
        </Dialog.Content>
      </Dialog>
    </ConformAdapter>
  );
}

/**
 * Moves focus to the Project field once, when it can first be used, unless
 * the person has already moved focus to another field.
 */
function ProjectChoice({ focus, children }: { focus: boolean; children: React.ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);
  const done = useRef(false);
  useEffect(() => {
    if (!focus || done.current) return;
    const trigger = ref.current?.querySelector<HTMLElement>('[role="combobox"]');
    if (!trigger) return;
    done.current = true;
    const active = document.activeElement;
    const dialog = ref.current?.closest('[role="dialog"]');
    // Untouched: focus is outside the dialog, on the dialog itself, or on a footer button where it lands while the field is off.
    if (!active || !dialog?.contains(active) || active === dialog || active.tagName === 'BUTTON') trigger.focus();
  }, [focus]);
  return <div ref={ref}>{children}</div>;
}
