import { describe, expect, it } from 'vitest';
import { ApiError } from '../lib/api';
import { ReservationError } from '../lib/reservation';
import type { ReservedOfferingStep } from '../lib/reserved-offering';
import type { MachineOffering } from '../types';
import { boundMachine, consequence, releaseChoiceResult, reservationFailure, reservationPlan, reservationResult, machineOutcome, stepBlock, submitLabel } from './reserve-capacity-dialog';

const read = (reservedFor?: string, resourceVersion: string | undefined = '7') => ({ pending: false, data: { reservedFor, resourceVersion } });

describe('reservationPlan', () => {
  it('writes nothing until the live read answers with a version', () => {
    expect(reservationPlan('reserve', {}, { pending: true })).toEqual({ mode: 'reserve', blocked: 'Reading the server…' });
    expect(reservationPlan('reserve', {}, { pending: false, error: new ApiError(403, '') })).toEqual({ mode: 'reserve', blocked: 'Permission denied (403)' });
    expect(reservationPlan('reserve', {}, { pending: false })).toEqual({ mode: 'reserve', blocked: 'The server could not be read.' });
    expect(reservationPlan('change', { reservedFor: 'a' }, { pending: false, data: { reservedFor: 'a' } }).blocked).toBe('The server was read without a version, so a write cannot be guarded.');
  });

  it('keeps the mode when the server is as the row showed it', () => {
    expect(reservationPlan('reserve', {}, read())).toEqual({ mode: 'reserve', moved: undefined });
    expect(reservationPlan('change', { reservedFor: 'a' }, read('a'))).toEqual({ mode: 'change', moved: undefined });
    expect(reservationPlan('release', { reservedFor: 'a' }, read('a'))).toEqual({ mode: 'release', moved: undefined });
  });

  it('turns Reserve into Edit, naming the holder, when the server was reserved meanwhile', () => {
    expect(reservationPlan('reserve', {}, read('b'), (p) => `Org / ${p}`)).toEqual({ mode: 'change', moved: 'Changed since you opened it: now reserved for Org / b.' });
    expect(reservationPlan('change', { reservedFor: 'a' }, read('b')).moved).toBe('Changed since you opened it: now reserved for b.');
  });

  it('turns Edit into Reserve, and Release into nothing to write, when the reservation went away', () => {
    expect(reservationPlan('change', { reservedFor: 'a' }, read())).toEqual({ mode: 'reserve', moved: 'Changed since you opened it: no longer reserved.' });
    expect(reservationPlan('release', { reservedFor: 'a' }, read())).toEqual({ mode: 'release', moved: 'Changed since you opened it: no longer reserved.', blocked: 'Not reserved.' });
  });
});

const offering = { name: 'edge-metal-reserved', allowedProfiles: ['a'] } as MachineOffering;
const create: ReservedOfferingStep = { kind: 'create', name: 'edge-metal-reserved', profiles: ['gp'], raw: { metadata: { name: 'edge-metal-reserved' }, spec: {} } as never };
const add: ReservedOfferingStep = { kind: 'add-profiles', offering, profiles: ['gp'] };

describe('what the dialog says', () => {
  it('mirrors Fleet\'s allocator: what the reservation after the write does to the bound Machine, by phase', () => {
    const a = { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-project-a' };
    const b = { ...a, name: 'example-project-b' };
    const at = (machinePhase: 'Pending' | 'Active' | 'Releasing', extra: { machineReservedOnly?: boolean; machineAllocationOnly?: boolean } = { machineReservedOnly: true }) =>
      boundMachine({ machine: 'web-01', machineProject: 'example-project-a', machineConsumer: a, machinePhase, ...extra });
    expect(at('Active')).toEqual({ kind: 'machine', name: 'web-01', project: 'example-project-a', consumer: a, phase: 'Active', reservedOnly: true, dedicated: true });
    expect(boundMachine(undefined)).toEqual({ kind: 'loading' });
    expect(boundMachine({ bindingUnknown: true })).toEqual({ kind: 'unknown' });
    expect(boundMachine({})).toEqual({ kind: 'none' });
    // Active reserved-only: taken back under take-back when the reservation does not name its project, whoever held it before.
    expect(machineOutcome(at('Active'), { reclaim: true })).toBe('taken');
    expect(machineOutcome(at('Active'), { reclaim: true, holder: b })).toBe('taken');
    expect(machineOutcome(at('Active'), { reclaim: true, holder: a })).toBe('keeps');
    expect(machineOutcome(at('Active'), { reclaim: false, holder: b })).toBe('keeps');
    expect(machineOutcome(at('Active', {}), { reclaim: true, holder: b })).toBe('keeps');
    // Pending: withdrawn whatever the choice when reserved for another project, or unreserved while dedicated.
    for (const reclaim of [false, true]) {
      expect(machineOutcome(at('Pending'), { reclaim, holder: b })).toBe('withdrawn');
      expect(machineOutcome(at('Pending'), { reclaim })).toBe('withdrawn');
      expect(machineOutcome(at('Pending', { machineAllocationOnly: true }), { reclaim })).toBe('withdrawn');
      expect(machineOutcome(at('Pending', {}), { reclaim, holder: b })).toBe('withdrawn');
      expect(machineOutcome(at('Pending', {}), { reclaim })).toBe('keeps');
      expect(machineOutcome(at('Pending'), { reclaim, holder: a })).toBe('keeps');
      // Releasing is already going.
      expect(machineOutcome(at('Releasing'), { reclaim, holder: b })).toBe('releasing');
    }
    expect([{ kind: 'none' } as const, { kind: 'unknown' } as const, { kind: 'loading' } as const].map((m) => machineOutcome(m, { reclaim: true }))).toEqual([undefined, undefined, undefined]);
  });

  // One sentence per dialog and state, true for the choice made and the live binding; no class or offering names.
  describe('the consequence sentence', () => {
    const label = (p: string) => `Org / ${p}`;
    const machine = (phase: 'Pending' | 'Active' | 'Releasing', extra: { machineReservedOnly?: boolean } = { machineReservedOnly: true }) =>
      boundMachine({ machine: 'web-01', machineProject: 'example-project-a', machinePhase: phase, ...extra });
    const none = { kind: 'none' } as const;
    const unknown = { kind: 'unknown' } as const;
    type Input = Parameters<typeof consequence>[0];
    const say = (mode: Input['mode'], bound: Input['bound'], outcome?: Input['outcome'], extra: { moving?: boolean; project?: string; reclaim?: boolean; owned?: boolean } = {}) =>
      consequence({ mode, bound, outcome, label, ...extra });

    it('says nothing while the binding is read', () => {
      for (const mode of ['reserve', 'change', 'release', 'take-back'] as const) expect(say(mode, { kind: 'loading' })).toBeUndefined();
    });

    it('Release: what happens to the server and the Machine on it', () => {
      expect(say('release', none)).toBe('No Machine is on this server, so it comes back now.');
      expect(say('release', machine('Pending'), 'withdrawn')).toBe('web-01 in Org / example-project-a is withdrawn before it starts.');
      expect(say('release', machine('Pending', {}), 'keeps')).toBe('web-01 keeps its place on this server.');
      expect(say('release', machine('Active'), 'keeps')).toBe('web-01 keeps running; the server comes back once it is released.');
      expect(say('release', machine('Active'), 'taken')).toBe('web-01 in Org / example-project-a loses this server now.');
      expect(say('release', machine('Releasing'), 'releasing')).toBe('web-01 is already being released.');
      expect(say('release', unknown)).toBe('Could not read whether a Machine runs on this server; one that does keeps running.');
    });

    it('a move: the new project gets the server only once a Machine kept running is released', () => {
      const move = { moving: true, project: 'Org / Next' };
      expect(say('change', none, undefined, move)).toBe('Only Org / Next can use this server, and gets a Machine on it.');
      expect(say('change', machine('Pending'), 'withdrawn', move)).toBe('web-01 in Org / example-project-a is withdrawn before it starts, and Org / Next gets a Machine on it.');
      expect(say('change', machine('Active'), 'keeps', move)).toBe('web-01 keeps running; Org / Next gets the server once web-01 is released.');
      expect(say('change', machine('Active'), 'taken', move)).toBe('web-01 in Org / example-project-a loses this server now, and Org / Next gets a Machine on it.');
      expect(say('change', machine('Releasing'), 'releasing', move)).toBe('web-01 is already being released; then Org / Next gets a Machine on it.');
      expect(say('change', unknown, undefined, move)).toBe('Could not read whether a Machine runs on this server; Org / Next gets it once none does.');
      // A Machine that already belongs to the project the reservation moves to is its Machine.
      expect(say('change', machine('Active'), 'keeps', { ...move, owned: true })).toBe('web-01 already runs on this server for Org / Next.');
      expect(say('change', machine('Pending'), 'keeps', { ...move, owned: true })).toBe('web-01 already waits for this server in Org / Next.');
    });

    it('Reserve: the same sentences, before and after a project is chosen', () => {
      expect(say('reserve', none)).toBe('Only the chosen project can use this server, and gets a Machine on it.');
      expect(say('reserve', none, undefined, { project: 'Org / Alpha' })).toBe('Only Org / Alpha can use this server, and gets a Machine on it.');
      expect(say('reserve', machine('Active'), 'keeps', { project: 'Org / Alpha' })).toBe('web-01 keeps running; Org / Alpha gets the server once web-01 is released.');
      expect(say('reserve', machine('Active'), 'keeps', { project: 'Org / Alpha', owned: true })).toBe('web-01 already runs on this server for Org / Alpha.');
      expect(say('reserve', machine('Pending'), 'keeps', { project: 'Org / Alpha', owned: true })).toBe('web-01 already waits for this server in Org / Alpha.');
      // Unread binding: the sentence follows the switch, as the red button does.
      expect(say('reserve', unknown, undefined, { project: 'Org / Alpha' })).toBe('Could not read whether a Machine runs on this server; Org / Alpha gets it once none does.');
      expect(say('reserve', unknown, undefined, { project: 'Org / Alpha', reclaim: true })).toBe('Could not read whether a Machine runs on this server; one may lose it now.');
    });

    it('an Edit of the release choice alone: nothing changes now, unless Fleet\'s rule reaches a Machine at once', () => {
      expect(say('change', none)).toBe('Nothing changes now.');
      expect(say('change', machine('Active'), 'keeps', { reclaim: true })).toBe('Nothing changes now.');
      expect(say('change', machine('Active'), 'taken', { reclaim: true })).toBe('web-01 in Org / example-project-a loses this server now.');
      expect(say('change', machine('Pending'), 'withdrawn')).toBe('web-01 in Org / example-project-a is withdrawn before it starts.');
      expect(say('change', machine('Releasing'), 'releasing')).toBe('web-01 is already being released.');
      expect(say('change', unknown)).toBe('Nothing changes now.');
      expect(say('change', unknown, undefined, { reclaim: true })).toBe('Could not read whether a Machine runs on this server; one may lose it now.');
    });

    it('Take back: the Machine it takes the server from, or that nothing would be taken back', () => {
      expect(say('take-back', machine('Active'), 'taken')).toBe('web-01 in Org / example-project-a loses this server now.');
      expect(say('take-back', machine('Active'))).toBe('Nothing would be taken back.');
      expect(say('take-back', machine('Releasing'), 'releasing')).toBe('Nothing would be taken back.');
      expect(say('take-back', none)).toBe('Nothing would be taken back.');
      expect(say('take-back', unknown)).toBe('Could not read whether a Machine runs on this server.');
    });

    it('never names a class or an offering, and never says a project can use a server another Machine still runs on straight away', () => {
      const all = [
        say('reserve', none, undefined, { project: 'Org / Alpha' }),
        say('change', machine('Active'), 'keeps', { moving: true, project: 'Org / Next' }),
        say('release', machine('Active'), 'keeps'),
      ];
      for (const sentence of all) expect(sentence).not.toMatch(/class|offering|straight away|loses access/);
    });
  });

  it('names a move, and taking the server back or withdrawing its Machine, on the confirm button, and nothing else', () => {
    expect(submitLabel('reserve')).toBe('Reserve');
    expect(submitLabel('reserve', 'taken')).toBe('Reserve and take back');
    expect(submitLabel('reserve', 'withdrawn')).toBe('Reserve and withdraw');
    expect(submitLabel('release', 'keeps')).toBe('Release');
    expect(submitLabel('release', 'releasing')).toBe('Release');
    expect(submitLabel('release', 'taken')).toBe('Release and take back');
    expect(submitLabel('release', 'withdrawn')).toBe('Release and withdraw');
    expect(submitLabel('change', 'keeps')).toBe('Move');
    expect(submitLabel('change', undefined)).toBe('Move');
    expect(submitLabel('change', 'taken')).toBe('Move and take back');
    expect(submitLabel('change', 'withdrawn')).toBe('Move and withdraw');
    expect(submitLabel('change', 'keeps', false)).toBe('Save');
    expect(submitLabel('change', 'taken', false)).toBe('Save and take back');
    expect(submitLabel('change', 'withdrawn', false)).toBe('Save and withdraw');
    expect(submitLabel('take-back', 'taken')).toBe('Take back');
  });

  it('says in the result line what was written, with no class name, and when the project gets the server only later', () => {
    expect(reservationResult('reserve', 'srv-1', 'Org / Alpha')).toBe('Reserved srv-1 for Org / Alpha.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha')).toBe('srv-1 is now reserved for Org / Alpha.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha', { keptBy: 'web-01' })).toBe('srv-1 is now reserved for Org / Alpha; it gets the server once web-01 is released.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha', { takenFrom: 'web-01' })).toBe('srv-1 is now reserved for Org / Alpha; taking it back from web-01.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha', { ownedBy: 'web-01' })).toBe('srv-1 is now reserved for Org / Alpha; web-01 is already on it.');
    expect(reservationResult('reserve', 'srv-1', 'Org / Alpha', { ownedBy: 'web-01' })).toBe('Reserved srv-1 for Org / Alpha; web-01 is already on it.');
    expect(reservationResult('release', 'srv-1', undefined)).toBe('Released the reservation of srv-1.');
    expect(reservationResult('release', 'srv-1', undefined, { takenFrom: 'web-01' })).toBe('Released the reservation of srv-1; taking it back from web-01.');
    expect(reservationResult('release', 'srv-1', undefined, { keptBy: 'web-01' })).toBe('Released the reservation of srv-1.');
    expect(releaseChoiceResult('srv-1', true)).toBe('srv-1 is taken back when its reservation ends.');
    expect(releaseChoiceResult('srv-1', false)).toBe('Machines on srv-1 keep running when its reservation ends.');
    expect(releaseChoiceResult('srv-1', true, 'web-01')).toBe('srv-1 is being taken back from web-01.');
  });

  it('blocks on unreadable offerings or profiles, an offering step that cannot be written, and while reading', () => {
    expect(stepBlock(create, { offerings: new ApiError(403, '') })).toEqual({ reason: 'Offerings could not be read: Permission denied (403).' });
    expect(stepBlock(create, { profiles: new ApiError(500, '') })).toEqual({ reason: 'Hardware profiles could not be read: Read failed (500).' });
    expect(stepBlock({ kind: 'unknown' }, {})).toEqual({ reason: 'Reading offerings…' });
    expect(stepBlock({ kind: 'blocked', reason: 'No fit.', profiles: true }, {})).toEqual({ reason: 'No fit.', profiles: true });
    expect(stepBlock(create, {})).toBeUndefined();
  });

  it('says in one line what was and was not written when a write fails part way', () => {
    expect(reservationFailure(new ReservationError('offering', new ApiError(403, '')), create)).toBe('Could not create offering edge-metal-reserved: Permission denied (403). Nothing was reserved.');
    expect(reservationFailure(new ReservationError('offering', new ApiError(409, '')), add)).toBe('Could not add gp to edge-metal-reserved: Conflict (409): it exists already or changed meanwhile. Nothing was reserved.');
    expect(reservationFailure(new ReservationError('reservation', new ApiError(503, ''), { name: 'edge-metal-reserved', created: true }), create)).toBe('Created offering edge-metal-reserved, but the reservation was not saved: Failed (503). Try again.');
    expect(reservationFailure(new ReservationError('reservation', new ApiError(503, ''), { name: 'edge-metal-reserved', added: ['gp'] }), add)).toBe('Added gp to edge-metal-reserved, but the reservation was not saved: Failed (503). Try again.');
    expect(reservationFailure(new ReservationError('reservation', new ApiError(403, '')), create)).toBe('Permission denied (403)');
    // A conflict is said by the Changed alert; only an offering written before it needs a line.
    expect(reservationFailure(new ReservationError('reservation', new ApiError(409, '')), create)).toBeUndefined();
    expect(reservationFailure(new ReservationError('reservation', new ApiError(409, ''), { name: 'edge-metal-reserved', created: true }), create)).toBe('Created offering edge-metal-reserved; the reservation was not saved.');
  });
});
