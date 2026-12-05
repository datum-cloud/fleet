import { describe, expect, it } from 'vitest';
import { ApiError } from '../lib/api';
import { ReservationError } from '../lib/reservation';
import type { ReservedOfferingStep } from '../lib/reserved-offering';
import type { MachineOffering } from '../types';
import { boundMachine, releaseChoiceResult, releaseConsequence, releaseEffect, reservationEffect, reservationFailure, reservationPlan, reservationResult, stepBlock, submitLabel, takesBack } from './reserve-capacity-dialog';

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
  it('says what a reservation lets the project do, and what a release takes away', () => {
    expect(reservationEffect('Org / Alpha', 'edge-metal-reserved')).toBe('Only Org / Alpha can use this server. It can create a Machine with class edge-metal-reserved straight away.');
    expect(reservationEffect(undefined, 'edge-metal-reserved')).toBe('Only the project you choose can use this server. It can create a Machine with class edge-metal-reserved straight away.');
    expect(reservationEffect('Org / Alpha', undefined)).toBe('Only Org / Alpha can use this server.');
    // A new reservation, or a move that leaves the server free, also creates the project's Machine.
    expect(reservationEffect('Org / Alpha', 'edge-metal-reserved', true)).toBe('Only Org / Alpha can use this server. Creates a Machine on it with class edge-metal-reserved.');
    // What happens to a Machine on the server is the consequence line's.
    expect(releaseEffect('Org / Alpha')).toBe('Org / Alpha loses access to this server.');
    expect(releaseEffect(undefined)).toBe('The project loses access to this server.');
  });

  it('says by name what removing or moving the reservation does to the bound Machine, and only reaches one the reservation bound', () => {
    const holder = { apiGroup: 'resourcemanager.miloapis.com', kind: 'Project', name: 'example-project-a' };
    const through = boundMachine({ machine: 'web-01', machineConsumer: holder, machineReservedOnly: true }, holder);
    const ordinary = boundMachine({ machine: 'web-01', machineConsumer: holder }, holder);
    const elsewhere = boundMachine({ machine: 'web-01', machineConsumer: { ...holder, name: 'example-project-b' }, machineReservedOnly: true }, holder);
    expect(through).toEqual({ kind: 'machine', name: 'web-01', throughReservation: true });
    expect(ordinary).toEqual({ kind: 'machine', name: 'web-01', throughReservation: false });
    expect(elsewhere).toEqual({ kind: 'machine', name: 'web-01', throughReservation: false });
    expect(releaseConsequence(through, true)).toBe('web-01 loses this server and is not bound again.');
    expect(releaseConsequence(through, false)).toBe('web-01 keeps running on this server.');
    expect(releaseConsequence(ordinary, true)).toBe('web-01 keeps running on this server.');
    expect(releaseConsequence(elsewhere, true)).toBe('web-01 keeps running on this server.');
    expect(releaseConsequence(boundMachine({}, holder), true)).toBe('Nothing runs on this server.');
    expect(releaseConsequence(boundMachine({ bindingUnknown: true }, holder), true)).toBe('Whether a Machine runs on this server could not be read.');
    expect(takesBack(through, true)).toBe(true);
    expect([takesBack(through, false), takesBack(ordinary, true), takesBack({ kind: 'none' }, true), takesBack({ kind: 'unknown' }, true)]).toEqual([false, false, false, false]);
  });

  it('names taking the server back on the confirm button, and nothing else', () => {
    expect(submitLabel('reserve', false)).toBe('Reserve');
    expect(submitLabel('release', false)).toBe('Release');
    expect(submitLabel('release', true)).toBe('Release and take back');
    expect(submitLabel('change', false)).toBe('Save');
    expect(submitLabel('change', true)).toBe('Move and take back');
  });

  it('names the class in the result line', () => {
    expect(reservationResult('reserve', 'srv-1', 'Org / Alpha', 'edge-metal-reserved')).toBe('Reserved srv-1 for Org / Alpha. It can create a Machine with class edge-metal-reserved.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha', 'edge-metal-reserved')).toBe('srv-1 is now reserved for Org / Alpha. It can create a Machine with class edge-metal-reserved.');
    expect(reservationResult('release', 'srv-1', undefined)).toBe('Released the reservation of srv-1.');
    expect(reservationResult('release', 'srv-1', undefined, undefined, 'web-01')).toBe('Released the reservation of srv-1; taking it back from web-01.');
    expect(reservationResult('change', 'srv-1', 'Org / Alpha', 'edge-metal-reserved', 'web-01')).toBe('srv-1 is now reserved for Org / Alpha; taking it back from web-01.');
    expect(releaseChoiceResult('srv-1', true)).toBe('srv-1 is taken back when its reservation ends.');
    expect(releaseChoiceResult('srv-1', false)).toBe('Machines on srv-1 keep running when its reservation ends.');
  });

  it('blocks on unreadable offerings or profiles, an offering step that cannot be written, and while reading', () => {
    expect(stepBlock(create, { offerings: new ApiError(403, '') })).toEqual({ reason: 'Offerings could not be read: Permission denied (403).' });
    expect(stepBlock(create, { profiles: new ApiError(500, '') })).toEqual({ reason: 'Profiles could not be read: Read failed (500).' });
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
