import { readFailure, writeFailure } from '../lib/failure';
import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { LocationField, useMachineLocations } from './create-machine-dialog';
import { ControlledFormSelect } from './form-select';
import { keepOpen, RevalidateAfterSubmit } from './offering-dialog';
import { CapacityStateBadge } from './state-popover';
import { CAPACITY_TONE_BADGE, StatusBadge } from './status-badge';
import { PLUGIN_ID, PROVIDER_PROJECT, useMachineOfferings, useMachineProfiles } from '../lib/api';
import { projectRef, sameConsumer, type ConsumerRef } from '../lib/capacity-state';
import { profilesHref } from '../lib/links';
import { reservedOfferingStep, stepOffering, stepWrites, type ReservedOfferingStep } from '../lib/reserved-offering';
import { customerProjects, fetchCapacity, ReservationError, useProjectLabelState, useReserveCapacity } from '../lib/reservation';
import { machineFailedAfterReserve, machineResult, MachineStepError, stepProfile, useCreateReservedMachine, type MachineTarget } from '../lib/reserved-machine';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Link, useParams } from 'react-router';
import { z } from 'zod';

const CHOOSE = 'Choose a project.';
const CHOOSE_LOCATION = 'Choose a Location.';
/** A project is required; a Location only while `location.current` says the chosen project has several. */
const chooseSchema = (location: { current: boolean }) =>
  z.object({ project: z.string({ error: CHOOSE }).optional(), location: z.string().optional() }).superRefine((values, context) => {
    if (!values.project) context.addIssue({ code: 'custom', path: ['project'], message: CHOOSE });
    if (location.current && !values.location) context.addIssue({ code: 'custom', path: ['location'], message: CHOOSE_LOCATION });
  });
const releaseSchema = z.object({ project: z.string().optional(), location: z.string().optional() });

/** What the dialog shows after a write the API refused because someone else changed the capacity first. */
export const CHANGED = 'Changed by someone else. Reloaded.';

/** What a reservation does, in the operator's words: a new one also creates the project's Machine. */
export function reservationEffect(project: string | undefined, offering: string | undefined, createsMachine = false): string {
  const who = project ?? 'the project you choose';
  const only = `Only ${who} can use this server.`;
  if (!offering) return only;
  return createsMachine ? `${only} Creates a Machine on it with class ${offering}.` : `${only} It can create a Machine with class ${offering} straight away.`;
}

/** What a release takes away. Bound Machines keep their server. */
export function releaseEffect(holder: string | undefined): string {
  return `${holder ?? 'The project'} loses access to this server. Machines already running on it keep running.`;
}

// What a reservation does, true to Fleet's allocator and the reserved-only
// offering rule: only the chosen project can be given the server, and the
// offering the dialog makes sure of lets it create a Machine on it at once.
// Release says what the holder loses. What the write adds besides the
// reservation is one muted line.
function Effect({ mode, step, holder, label }: { mode: ReservationMode; step: ReservedOfferingStep; holder?: string; label: (name: string) => string }) {
  const project = Form.useWatch<string>('project');
  if (mode === 'release') {
    return <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">{releaseEffect(holder && label(holder))}</Text>;
  }
  const writes = stepWrites(step);
  return (
    <>
      <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">
        {reservationEffect(project ? label(project) : undefined, stepOffering(step), mode === 'reserve')}
      </Text>
      {writes && <Text as="p" textColor="muted" className="fleet-register-effect" data-testid="fleet-plugin-reserve-writes">{writes}</Text>}
    </>
  );
}

/** Why a reservation write failed, in one line that says what was and was not written. */
export function reservationFailure(error: ReservationError, step: ReservedOfferingStep): string | undefined {
  const reason = writeFailure(error.cause).reason;
  if (error.stage === 'offering') {
    if (step.kind === 'add-profiles') return `Could not add ${step.profiles.join(', ')} to ${step.offering.name}: ${reason}. Nothing was reserved.`;
    return `Could not create offering ${stepOffering(step) ?? ''}: ${reason}. Nothing was reserved.`;
  }
  const done = error.offering && (error.offering.created ? `Created offering ${error.offering.name}` : `Added ${error.offering.added?.join(', ')} to ${error.offering.name}`);
  if (error.conflict) return done ? `${done}; the reservation was not saved.` : undefined;
  return done ? `${done}, but the reservation was not saved: ${reason}. Try again.` : reason;
}

const TITLE: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Change reservation of', release: 'Release reservation of' };
const SUBMIT: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Save', release: 'Release' };

/** What the page says once the write is done. */
export function reservationResult(mode: ReservationMode, server: string, project: string | undefined, offering?: string): string {
  if (mode === 'release') return `Released the reservation of ${server}.`;
  const done = mode === 'change' ? `${server} is now reserved for ${project}.` : `Reserved ${server} for ${project}.`;
  return offering ? `${done} It can create a Machine with class ${offering}.` : done;
}

/** Why the offering step keeps a reservation from being written, or undefined when it does not. */
export function stepBlock(step: ReservedOfferingStep, reads: { offerings?: unknown; profiles?: unknown }): { reason: string; profiles?: boolean } | undefined {
  if (reads.offerings) return { reason: `Offerings could not be read: ${readFailure(reads.offerings).reason}.` };
  if (reads.profiles) return { reason: `Profiles could not be read: ${readFailure(reads.profiles).reason}.` };
  if (step.kind === 'unknown') return { reason: 'Reading offerings…' };
  if (step.kind === 'blocked') return { reason: step.reason, profiles: step.profiles };
  return undefined;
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
 * A new reservation then creates the project's Machine on the server
 * (createReservedMachine), asking for a Location only when the project has
 * several; when that step fails the reservation stays, and the page says so
 * with Create Machine to try again.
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
  /** Called with what the write did, once it is done; with the Machine to create again when only the reservation was written. */
  onDone?: (result: string, retry?: MachineTarget) => void;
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
  // Once the reservation is written the live read shows it reserved; the dialog keeps the mode it saved in while the Machine is created.
  const [saving, setSaving] = useState<ReservationMode>();
  const mode = saving ?? plan.mode;
  const choosing = mode !== 'release';
  const names = (projects.data ?? []).filter((name) => mode !== 'change' || name !== reservedFor);
  const reservation = useReserveCapacity();
  const offerings = useMachineOfferings();
  const profiles = useMachineProfiles();
  const { slug } = useParams();
  // The offering step reads the server as the live read saw it: its pool, labels and hardware.
  const server = live.data ?? capacity;
  const step = server ? reservedOfferingStep(server, offerings.data, profiles.data) : ({ kind: 'unknown' } as const);
  const offeringBlock = choosing ? stepBlock(step, { offerings: offerings.error, profiles: profiles.error }) : undefined;
  // Offerings and profiles have not answered yet: Save waits, and says nothing more.
  const offeringsReading = choosing && step.kind === 'unknown' && !offerings.error && !profiles.error;
  const [changed, setChanged] = useState(false);
  // The project chosen, whose Locations a new Machine may name.
  const [chosen, setChosen] = useState<string>();
  const places = useMachineLocations(mode === 'reserve' ? chosen || undefined : undefined);
  const locationNeeded = useRef(false);
  locationNeeded.current = mode === 'reserve' && places.choose;
  const schema = useMemo(() => chooseSchema(locationNeeded), []);
  const machine = useCreateReservedMachine();
  const writing = reservation.isPending || machine.isPending;
  // Save waits for the chosen project's Locations, so a project with several always shows the choice first.
  const locationsReading = mode === 'reserve' && !!chosen && !places.settled;
  const close = () => {
    reservation.reset();
    machine.reset();
    setSaving(undefined);
    setChanged(false);
    onClose();
  };
  const listing = choosing && (projects.isPending || labels.pending);
  // What stops the choice; while offerings and profiles are read a project can already be chosen, but not saved.
  const blocked = plan.blocked ?? (choosing && projects.error ? readFailure(projects.error).reason : undefined) ?? (offeringsReading ? undefined : offeringBlock?.reason);
  const unsaveable = blocked ?? offeringBlock?.reason;
  // Throws rather than return without a write, so the dialog never closes as if it saved.
  const save = async (project?: string, location?: string) => {
    if (!capacity || !live.data?.resourceVersion || unsaveable) throw new Error(unsaveable ?? 'The server could not be read.');
    setChanged(false);
    let offering: string | undefined;
    const written = { ...capacity, ...live.data, resourceVersion: live.data.resourceVersion };
    setSaving(mode);
    try {
      offering = (await reservation.mutateAsync({ capacity: written, project, step: choosing ? step : undefined }))?.name;
    } catch (error) {
      setSaving(undefined);
      if (error instanceof ReservationError && error.conflict) {
        setChanged(true);
        void live.refetch();
      }
      throw error;
    }
    const who = project && labels.label(project);
    if (mode === 'reserve' && project && who && offering) {
      // The reservation stands whatever happens next: a failed Machine is said, never rolled back.
      const profile = stepProfile(step, profiles.data, written.hardware);
      const target: MachineTarget = { project, capacity: { name: written.name, namespace: written.namespace, pool: written.pool, labels: written.labels }, label: capacity.label, offering, profile: profile ?? '' };
      let said: string;
      let retry: MachineTarget | undefined;
      try {
        if (!profile) throw new MachineStepError('no profile the offering allows fits the server');
        said = machineResult(await machine.mutateAsync({ target, location: location || places.only }), capacity.label, who, true);
      } catch (error) {
        said = machineFailedAfterReserve(capacity.label, who, error);
        retry = profile ? target : undefined;
      }
      onDone?.(said, retry);
    } else {
      onDone?.(reservationResult(mode, capacity.label, who, offering));
    }
    close();
  };
  const failure = reservation.error ? reservationFailure(reservation.error, step) : undefined;
  // The read's own failure is the alert; Save names nothing more.
  const readError = live.error ?? (choosing ? projects.error : null);
  const notice = !readError && !live.isPending && blocked;
  return (
    <ConformAdapter>
      <Dialog open={!!capacity} onOpenChange={(open) => !open && !writing && close()}>
        <Dialog.Content className="w-full focus:ring-0 focus:outline-none sm:max-w-lg">
          <Form.Root
            // A change of mode, from the live read, starts the choice again.
            key={`${capacity?.namespace}/${capacity?.name}/${mode}`}
            schema={choosing ? schema : releaseSchema}
            defaultValues={{ project: '', location: '' }}
            mode="onSubmit"
            onSubmit={(values: { project?: string; location?: string }) => save(choosing ? values.project : undefined, values.location)}
            onError={keepOpen}
            isSubmitting={writing}
            className="space-y-0">
            <Dialog.Header title={`${TITLE[mode]} ${capacity?.label ?? ''}`} className="border-b" />
            <Dialog.Body className="space-y-0">
              <div className="space-y-4 px-5" data-testid="fleet-plugin-reserve-capacity-form">
                {choosing && <RevalidateAfterSubmit />}
                {choosing && <WatchProject onChange={setChosen} />}
                {changed && (
                  <Alert variant="warning" data-testid="fleet-plugin-reserve-changed">
                    <AlertDescription>{CHANGED}</AlertDescription>
                  </Alert>
                )}
                {!changed && !saving && plan.moved && (
                  <Alert variant="warning" data-testid="fleet-plugin-reserve-moved">
                    <AlertDescription>{plan.moved}</AlertDescription>
                  </Alert>
                )}
                {(failure || readError || notice) && (
                  <Alert variant="destructive" data-testid="fleet-plugin-reserve-blocked">
                    <AlertDescription>
                      {failure ?? (readError ? readFailure(readError).reason : notice)}
                      {!failure && !readError && !plan.blocked && offeringBlock?.profiles && <> <Link className="fleet-link" to={profilesHref(`/plugins/${slug}`)}>Add a profile</Link></>}
                    </AlertDescription>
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
                {mode === 'reserve' && places.choose && <LocationField locations={places.usable} />}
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
                {capacity && !(offeringBlock && !offeringsReading) && <Effect mode={mode} step={step} holder={reservedFor} label={labels.label} />}
              </div>
            </Dialog.Body>
            <Dialog.Footer className="border-t">
              <Form.Button type="quaternary" theme="outline" onClick={close} disableOnSubmit>
                Cancel
              </Form.Button>
              <Form.Submit type={mode === 'release' ? 'danger' : 'primary'} disabled={!!unsaveable || listing || writing || locationsReading} loading={writing}>
                {live.isPending || offeringsReading ? 'Reading…' : machine.isPending ? 'Creating Machine…' : reservation.isPending ? 'Saving...' : SUBMIT[mode]}
              </Form.Submit>
            </Dialog.Footer>
          </Form.Root>
        </Dialog.Content>
      </Dialog>
    </ConformAdapter>
  );
}

/** Reports the chosen project as it changes. */
function WatchProject({ onChange }: { onChange: (project: string | undefined) => void }) {
  const project = Form.useWatch<string>('project');
  useEffect(() => onChange(project || undefined), [project, onChange]);
  return null;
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
