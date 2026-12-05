import { readFailure, writeFailure } from '../lib/failure';
import type { CapacityTableRow, ReservationMode } from './capacity-table';
import { LocationField, useMachineLocations } from './create-machine-dialog';
import { ControlledFormSelect } from './form-select';
import { keepOpen, RevalidateAfterSubmit } from './offering-dialog';
import { CapacityStateBadge } from './state-popover';
import { CAPACITY_TONE_BADGE, StatusBadge } from './status-badge';
import { PLUGIN_ID, PROVIDER_PROJECT, useMachineOfferings, useMachineProfiles } from '../lib/api';
import { projectRef, sameConsumer, type BindingPhase, type ConsumerRef } from '../lib/capacity-state';
import { profilesHref } from '../lib/links';
import { reservedOfferingStep, stepOffering, stepWrites, type ReservedOfferingStep } from '../lib/reserved-offering';
import { useMachineAllocations } from '../lib/machines';
import { customerProjects, fetchCapacity, ReservationError, useProjectLabelState, useReserveCapacity, withBinding } from '../lib/reservation';
import { machineFailedAfterReserve, machineResult, MachineStepError, stepProfile, useCreateReservedMachine, type MachineTarget } from '../lib/reserved-machine';
import type { MachineCapacity } from '../types';
import { Alert, AlertDescription } from '@datum-cloud/datum-ui/alert';
import { RadioGroup, RadioGroupItem } from '@datum-cloud/datum-ui/radio-group';
import { Dialog } from '@datum-cloud/datum-ui/dialog';
import { Form } from '@datum-cloud/datum-ui/form';
import { ConformAdapter } from '@datum-cloud/datum-ui/form/adapters/conform';
import { Text } from '@datum-cloud/datum-ui/typography';
import { useQuery } from '@tanstack/react-query';
import { useEffect, useId, useMemo, useRef, useState } from 'react';
import { Link, useParams } from 'react-router';
import { z } from 'zod';

const CHOOSE = 'Choose a project.';
const CHOOSE_LOCATION = 'Choose a Location.';
/**
 * A project is required for a new reservation (Edit may keep the holder and
 * change only the release choice); a Location only while `rules.current`
 * says the chosen project has several.
 */
const chooseSchema = (rules: { current: { project: boolean; location: boolean } }) =>
  z.object({ project: z.string({ error: CHOOSE }).optional(), location: z.string().optional() }).superRefine((values, context) => {
    if (rules.current.project && !values.project) context.addIssue({ code: 'custom', path: ['project'], message: CHOOSE });
    if (rules.current.location && !values.location) context.addIssue({ code: 'custom', path: ['location'], message: CHOOSE_LOCATION });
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

/** What a release takes away. */
export function releaseEffect(holder: string | undefined): string {
  return `${holder ?? 'The project'} loses access to this server.`;
}

/**
 * The Machine on the server as the dialog sees it, read live: still loading,
 * unknown (allocations unreadable, or more than one), none, or one by name
 * with its project, its allocation's phase, and whether the allocation was
 * made through a reserved-only offering or for an allocation-only server.
 */
export type BoundMachine =
  | { kind: 'loading' }
  | { kind: 'unknown' }
  | { kind: 'none' }
  | { kind: 'machine'; name: string; project?: string; consumer?: ConsumerRef; phase?: BindingPhase; reservedOnly: boolean; dedicated: boolean };

type Binding = Pick<MachineCapacity, 'machine' | 'machineConsumer' | 'machineProject' | 'machineReservedOnly' | 'machineAllocationOnly' | 'machinePhase' | 'bindingUnknown'>;

/** The bound Machine from the live capacity joined to the allocations (withBinding); loading while either read is pending. */
export function boundMachine(capacity: Binding | undefined): BoundMachine {
  if (!capacity) return { kind: 'loading' };
  if (capacity.bindingUnknown) return { kind: 'unknown' };
  if (!capacity.machine) return { kind: 'none' };
  const reservedOnly = !!capacity.machineReservedOnly;
  return { kind: 'machine', name: capacity.machine, project: capacity.machineProject, consumer: capacity.machineConsumer, phase: capacity.machinePhase, reservedOnly, dedicated: reservedOnly || !!capacity.machineAllocationOnly };
}

const bindingKey = (bound: BoundMachine): string => (bound.kind === 'machine' ? `${bound.name}/${bound.phase}/${bound.reservedOnly}/${bound.dedicated}` : bound.kind);

/** What the write does to a bound Machine: it keeps the server, loses it (taken back), never gets it (withdrawn), or is already being released. */
export type MachineOutcome = 'keeps' | 'taken' | 'withdrawn' | 'releasing';

/**
 * What the write does to the bound Machine, as Fleet's allocator decides it
 * from the reservation the write leaves (holder; none after a release):
 *
 * - Releasing is already being released, whatever the write.
 * - Not yet Active (Pending): the claim withdraws it when the capacity is
 *   reserved for another consumer, or unreserved while the allocation is
 *   reserved-only or allocation-only, whatever the release choice.
 * - Active: with Reclaim, a reserved-only allocation whose project the
 *   reservation does not name is taken back at once, whoever held it before.
 */
export function machineOutcome(bound: BoundMachine, after: { reclaim: boolean; holder?: ConsumerRef }): MachineOutcome | undefined {
  if (bound.kind !== 'machine') return undefined;
  if (bound.phase === 'Releasing') return 'releasing';
  const named = !!(after.holder && bound.consumer && sameConsumer(after.holder, bound.consumer));
  if (bound.phase !== 'Active') return (after.holder ? !named : bound.dedicated) ? 'withdrawn' : 'keeps';
  return after.reclaim && bound.reservedOnly && !named ? 'taken' : 'keeps';
}

/** What Take back does: names the Machine it takes the server from, or says nothing would be taken back. */
export function takeBackConsequence(bound: BoundMachine, outcome: MachineOutcome | undefined, stored: boolean, label?: (project: string) => string): string | undefined {
  if (bound.kind === 'loading') return undefined;
  if (bound.kind === 'unknown') return releaseConsequence(bound, outcome, label);
  return outcome === 'taken' && !stored ? releaseConsequence(bound, outcome, label) : 'Nothing would be taken back.';
}

/** What the write does to the Machine on the server, by name, or undefined when there is nothing to say yet. */
export function releaseConsequence(bound: BoundMachine, outcome: MachineOutcome | undefined, label: (project: string) => string = (project) => project, reclaim = false): string | undefined {
  if (bound.kind === 'loading') return undefined;
  if (bound.kind === 'unknown') return reclaim ? 'Whether a Machine runs on this server could not be read; one may lose it.' : 'Whether a Machine runs on this server could not be read.';
  if (bound.kind === 'none') return 'Nothing runs on this server.';
  const named = `${bound.name}${bound.project ? ` in ${label(bound.project)}` : ''}`;
  if (outcome === 'taken') return `${named} loses this server and is not bound again.`;
  if (outcome === 'withdrawn') return `${named} is withdrawn before it starts.`;
  if (outcome === 'releasing') return `${bound.name} is already being released.`;
  return `${bound.name} keeps running on this server.`;
}

// What a reservation does, true to Fleet's allocator and the reserved-only
// offering rule: only the chosen project can be given the server, and the
// offering the dialog makes sure of lets it create a Machine on it at once.
// Release says what the holder loses. What the write adds besides the
// reservation is one muted line.
function Effect({ mode, moving, step, holder, label, createsMachine }: { mode: ReservationMode; moving: boolean; step: ReservedOfferingStep; holder?: string; label: (name: string) => string; createsMachine: boolean }) {
  const project = Form.useWatch<string>('project');
  const writes = stepWrites(step);
  return (
    <>
      {mode === 'take-back' ? null : mode === 'release' ? (
        <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">{releaseEffect(holder && label(holder))}</Text>
      ) : (mode === 'reserve' || moving) && (
        <>
          <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-effect">
            {reservationEffect(project ? label(project) : undefined, stepOffering(step), createsMachine)}
          </Text>
          {writes && <Text as="p" textColor="muted" className="fleet-register-effect" data-testid="fleet-plugin-reserve-writes">{writes}</Text>}
        </>
      )}
    </>
  );
}

/** The release choice's two answers, in the operator's words. */
export const RELEASE_CHOICE = { keep: 'Keep the Machine running', reclaim: 'Take the server back' } as const;

/**
 * What happens to the Machine on the server when the reservation is later
 * removed or moved: it keeps the server (the default) or the server is
 * taken back. Written in the same update as the reservation.
 */
function ReleaseChoice({ reclaim, onChange, disabled }: { reclaim: boolean; onChange: (reclaim: boolean) => void; disabled?: boolean }) {
  const id = useId();
  return (
    <fieldset className="fleet-release-choice" data-testid="fleet-plugin-reserve-release-choice">
      <legend>When the reservation ends</legend>
      <RadioGroup aria-label="When the reservation ends" value={reclaim ? 'reclaim' : 'keep'} onValueChange={(value) => onChange(value === 'reclaim')} disabled={disabled} className="fleet-release-choice-options">
        {(['keep', 'reclaim'] as const).map((value) => (
          <label key={value} htmlFor={`${id}-${value}`}>
            <RadioGroupItem id={`${id}-${value}`} value={value} />
            <span>{RELEASE_CHOICE[value]}</span>
          </label>
        ))}
      </RadioGroup>
    </fieldset>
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

const TITLE: Record<ReservationMode, string> = { reserve: 'Reserve', change: 'Edit reservation of', release: 'Release reservation of', 'take-back': 'Take back' };

/** The confirm button: it names taking the server back, or withdrawing its Machine, when the write does. */
export function submitLabel(mode: ReservationMode, outcome?: MachineOutcome, moving = true): string {
  const also = outcome === 'taken' ? ' and take back' : outcome === 'withdrawn' ? ' and withdraw' : '';
  if (mode === 'reserve') return `Reserve${also}`;
  if (mode === 'release') return `Release${also}`;
  if (mode === 'take-back') return 'Take back';
  if (!also) return 'Save';
  return `${moving ? 'Move' : 'Save'}${also}`;
}

/** What the page says once the write is done; `takenFrom` is the Machine the server is being taken back from. */
export function reservationResult(mode: ReservationMode, server: string, project: string | undefined, offering?: string, takenFrom?: string): string {
  const taking = takenFrom ? `; taking it back from ${takenFrom}` : '';
  if (mode === 'release') return `Released the reservation of ${server}${taking}.`;
  const done = mode === 'change' ? `${server} is now reserved for ${project}${taking}.` : `Reserved ${server} for ${project}.`;
  return offering && !takenFrom ? `${done} It can create a Machine with class ${offering}.` : done;
}

/** What the page says once only the release choice was saved. */
export function releaseChoiceResult(server: string, reclaim: boolean, takenFrom?: string): string {
  if (takenFrom) return `${server} is being taken back from ${takenFrom}.`;
  return reclaim ? `${server} is taken back when its reservation ends.` : `Machines on ${server} keep running when its reservation ends.`;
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
  if (mode === 'take-back') return now ? { mode, moved, blocked: 'Reserved now: edit the reservation instead.' } : { mode, moved };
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
  const choosingAtAll = opened !== 'release' && opened !== 'take-back';
  const projects = useQuery({ queryKey: [PLUGIN_ID, 'metal-customers', PROVIDER_PROJECT], queryFn: customerProjects, enabled: !!capacity && choosingAtAll, retry: false });
  const reservedFor = live.data ? live.data.reservedFor : capacity?.reservedFor;
  // The bound Machine from live reads, never the row the dialog was opened from: it follows every refetch.
  const allocations = useMachineAllocations(!!capacity);
  // A failed read, also a failed refetch that keeps older data, leaves the binding unknown rather than stale.
  const liveBinding = !live.data ? undefined : allocations.isError ? withBinding(live.data, undefined) : allocations.data ? withBinding(live.data, allocations.data) : undefined;
  const bound = boundMachine(liveBinding);
  const labels = useProjectLabelState([...(projects.data ?? []), reservedFor, liveBinding?.machineProject]);
  const plan = reservationPlan(opened, capacity ?? {}, { pending: live.isPending, error: live.error, data: live.data }, labels.label);
  // Once the reservation is written the live read shows it reserved; the dialog keeps the mode it saved in while the Machine is created.
  const [saving, setSaving] = useState<ReservationMode>();
  const mode = saving ?? plan.mode;
  const choosing = mode !== 'release' && mode !== 'take-back';
  const takeBackOnly = mode === 'take-back';
  // Edit starts from the current holder, so it is listed even when it no longer consumes Metal.
  const names = [...new Set([...(projects.data ?? []), ...(mode === 'change' && reservedFor ? [reservedFor] : [])])];
  // The holder the form starts from, kept while saving so the form is not rebuilt under the write.
  const formHolder = useRef<string | undefined>(undefined);
  if (!saving) formHolder.current = reservedFor;
  const reservation = useReserveCapacity();
  const offerings = useMachineOfferings();
  const profiles = useMachineProfiles();
  const { slug } = useParams();
  // The project chosen: in Edit, the current holder until another is chosen.
  const [chosen, setChosen] = useState<string>();
  const moving = mode === 'change' && !!chosen && chosen !== reservedFor;
  // Removing or moving the reservation: the dialog also says when nothing runs on the server.
  const ending = mode === 'release' || moving;
  // A new reservation starts from keeping the Machine running; Edit and Release start from the stored choice.
  const stored = !!(live.data ?? capacity)?.reclaimOnRelease;
  const [choice, setChoice] = useState<boolean>();
  // Take back writes the choice alone, set to take back; a new reservation never inherits a stale stored value.
  const reclaim = takeBackOnly || (choice ?? (mode === 'reserve' ? false : stored));
  const holder = live.data ? holderRef(live.data) : capacity && holderRef(capacity);
  // The reservation as the write leaves it: the project chosen, the holder kept, or none.
  const holderAfter = mode === 'release' ? undefined : moving || mode === 'reserve' ? (chosen ? projectRef(chosen) : undefined) : holder;
  const outcome = machineOutcome(bound, { reclaim, holder: holderAfter });
  // The write ends the bound Machine's hold: taken back, or withdrawn before it starts.
  const takingBack = outcome === 'taken' || outcome === 'withdrawn';
  // No write while the binding is still being read: what it does to a Machine is not known yet.
  const bindingPending = !!live.data && bound.kind === 'loading';
  const bindingUnread = reclaim && bound.kind === 'unknown';
  // Every write says what happens to a bound Machine; a release or a move also says when none runs, and an unread binding is said when it matters.
  const consequence = takeBackOnly
    ? takeBackConsequence(bound, outcome, stored, labels.label)
    : bound.kind === 'machine' || (bound.kind === 'none' && ending) || (bound.kind === 'unknown' && (ending || reclaim))
      ? releaseConsequence(bound, outcome, labels.label, reclaim)
      : undefined;
  // Take back writes only when the live reads show a Machine it takes the server from.
  const nothingToTakeBack = takeBackOnly && !(outcome === 'taken' && !stored);
  // The Machine the row showed when the dialog opened; when the live reads bind another, the dialog says so before any click.
  const openedBound = capacity && !capacity.bindingUnknown ? boundMachine(capacity) : undefined;
  const bindingChanged = !!openedBound && (bound.kind === 'machine' || bound.kind === 'none') && bindingKey(openedBound) !== bindingKey(bound);
  const changedMessage = bound.kind !== 'machine' ? 'Changed since you opened it: no Machine is on this server now.' : openedBound?.kind === 'machine' && openedBound.name === bound.name ? `Changed since you opened it: ${bound.name} is no longer as it was.` : `Changed since you opened it: ${bound.name} is on this server now.`;
  // Edit with nothing changed has nothing to save.
  const unchanged = mode === 'change' && !moving && reclaim === stored;
  // A new reservation, or a move, creates the new project's Machine only when the server is known to come free for it (or is its own already).
  const serverFor = bound.kind === 'none' || (bound.kind === 'machine' && (outcome !== 'keeps' || !!(holderAfter && bound.consumer && sameConsumer(holderAfter, bound.consumer))));
  const createsMachine = (mode === 'reserve' || moving) && serverFor;
  const needsOffering = mode === 'reserve' || moving;
  // The offering step reads the server as the live read saw it: its pool, labels and hardware.
  const server = live.data ?? capacity;
  const step = server ? reservedOfferingStep(server, offerings.data, profiles.data) : ({ kind: 'unknown' } as const);
  const offeringBlock = needsOffering ? stepBlock(step, { offerings: offerings.error, profiles: profiles.error }) : undefined;
  // Offerings and profiles have not answered yet: Save waits, and says nothing more.
  const offeringsReading = needsOffering && step.kind === 'unknown' && !offerings.error && !profiles.error;
  const [changed, setChanged] = useState(false);
  // The project chosen, whose Locations a new Machine may name.
  const places = useMachineLocations(createsMachine ? chosen || undefined : undefined);
  const rules = useRef({ project: false, location: false });
  rules.current = { project: mode === 'reserve', location: createsMachine && places.choose };
  const schema = useMemo(() => chooseSchema(rules), []);
  const machine = useCreateReservedMachine();
  const writing = reservation.isPending || machine.isPending;
  // Save waits for the chosen project's Locations, so a project with several always shows the choice first.
  const locationsReading = createsMachine && !!chosen && !places.settled;
  const close = () => {
    reservation.reset();
    machine.reset();
    setSaving(undefined);
    setChanged(false);
    setChoice(undefined);
    onClose();
  };
  const listing = choosing && (projects.isPending || labels.pending);
  const readBlock = plan.blocked ?? (choosing && projects.error ? readFailure(projects.error).reason : undefined);
  // What stops the write; while offerings and profiles are read a project can already be chosen, but not saved.
  const blocked = readBlock ?? (offeringsReading ? undefined : offeringBlock?.reason);
  const unsaveable = readBlock ?? offeringBlock?.reason;
  // A new reservation cannot be chosen while the offering step blocks it; Edit can still change the release choice.
  const selectBlocked = mode === 'reserve' ? blocked : readBlock;
  // Throws rather than return without a write, so the dialog never closes as if it saved.
  const save = async (project?: string, location?: string) => {
    if (!capacity || !live.data?.resourceVersion || unsaveable) throw new Error(unsaveable ?? 'The server could not be read.');
    setChanged(false);
    let offering: string | undefined;
    const written = { ...capacity, ...live.data, resourceVersion: live.data.resourceVersion };
    const policyOnly = (mode === 'change' && !moving) || takeBackOnly;
    setSaving(mode);
    try {
      // One update: the reservation and the release choice together, guarded by the version read.
      offering = (await reservation.mutateAsync({ capacity: written, project: mode === 'release' || takeBackOnly ? undefined : project, reclaim, policyOnly, step: needsOffering ? step : undefined }))?.name;
    } catch (error) {
      setSaving(undefined);
      if (error instanceof ReservationError && error.conflict) {
        setChanged(true);
        // The holder, version and bound Machine are read again; the consequence and button follow, and only a new click writes.
        void live.refetch();
        void allocations.refetch();
      }
      throw error;
    }
    const who = project && labels.label(project);
    const takenFrom = outcome === 'taken' && bound.kind === 'machine' ? bound.name : undefined;
    if (policyOnly) {
      onDone?.(releaseChoiceResult(capacity.label, reclaim, takenFrom));
    } else if (createsMachine && project && who && offering) {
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
      onDone?.(reservationResult(mode, capacity.label, who, offering, takenFrom));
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
            // A change of mode or holder, from the live read, starts the choice again.
            key={`${capacity?.namespace}/${capacity?.name}/${mode}/${formHolder.current ?? ''}`}
            schema={choosing ? schema : releaseSchema}
            defaultValues={{ project: mode === 'change' ? formHolder.current ?? '' : '', location: '' }}
            mode="onSubmit"
            onSubmit={(values: { project?: string; location?: string }) => save(choosing ? values.project || undefined : undefined, values.location)}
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
                {!saving && bindingChanged && (
                  <Alert variant="warning" data-testid="fleet-plugin-reserve-machine-changed">
                    <AlertDescription>{changedMessage}</AlertDescription>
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
                  <Form.Field name="project" label="Project" required={mode === 'reserve'}>
                    <ProjectChoice focus={!listing && !selectBlocked && !!names.length}>
                      <ControlledFormSelect placeholder={listing ? 'Loading…' : 'Choose a project'} disabled={listing || !!selectBlocked || !names.length}>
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
                {createsMachine && places.choose && <LocationField locations={places.usable} />}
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
                {capacity && !(offeringBlock && !offeringsReading) && <Effect mode={mode} moving={moving} step={step} holder={reservedFor} label={labels.label} createsMachine={createsMachine} />}
                {capacity && !takeBackOnly && <ReleaseChoice reclaim={reclaim} onChange={setChoice} disabled={writing || !!readBlock || live.isPending} />}
                {/* What the write does to the Machine on the server, by name, from the live reads. */}
                {capacity && consequence && <Text as="p" className="fleet-register-effect" data-testid="fleet-plugin-reserve-consequence">{consequence}</Text>}
              </div>
            </Dialog.Body>
            <Dialog.Footer className="border-t">
              <Form.Button type="quaternary" theme="outline" onClick={close} disableOnSubmit>
                Cancel
              </Form.Button>
              <Form.Submit type={takingBack || bindingUnread ? 'danger' : 'primary'} disabled={!!unsaveable || listing || writing || locationsReading || unchanged || bindingPending || nothingToTakeBack} loading={writing}>
                {live.isPending || offeringsReading || bindingPending ? 'Reading…' : machine.isPending ? 'Creating Machine…' : reservation.isPending ? 'Saving...' : submitLabel(mode, outcome, moving)}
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
