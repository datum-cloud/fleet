// Synthetic operations for the fixture preview and tests (slice P4). Times are
// relative to when the fixture is read, so the preview always shows two
// qualifications on time, a wipe past Fleet's deadline (Needs action), a
// power operation running, and a few that ended today.

import { FIXTURE_NAMES } from './inventory-fixtures';
import type { DeviceCustody } from '../../../shared/fleet-api';
import { fixtureCommissionings, qualifyScenario } from './commissioning-fixtures';
import { operationRecord, runningFor, type OperationKind, type OperationRecord, type RawOperation } from './operations';
import { fixtureCustody, fixturePowerOperations, incarnation } from './power-fixtures';
import { fixtureWipeRequests } from './wipe-fixtures';

const MIN = 60_000;
/** One anchor per page load, as real admission times are fixed: every read of the fixtures agrees, and elapsed time grows. */
const ANCHOR = Date.now();
// Half a minute off the minute, so the whole minutes the pages show do not flip between two reads seconds apart.
const at = (now: number, minutesAgo: number) => new Date(now - (minutesAgo + 0.5) * MIN).toISOString();

function op(kind: OperationKind, name: string, device: string, now: number, { startedMinutesAgo, deadlineMinutes, endedMinutesAgo, phase, burnIn, reason, action }: {
  startedMinutesAgo: number; deadlineMinutes: number; endedMinutesAgo?: number; phase: NonNullable<RawOperation['status']>['phase']; burnIn?: string; reason?: string; action?: RawOperation['spec']['action'];
}): OperationRecord {
  return operationRecord(kind, {
    metadata: { name, namespace: 'default', creationTimestamp: at(now, startedMinutesAgo + 1) },
    spec: {
      deviceRef: { name: device },
      authority: reason ? { serviceRequest: { reason } } : { allocationRef: { name: 'example-allocation' } },
      ...(action && { action }),
      ...(burnIn && { plan: { name: 'example-plan', content: { burnIn: { duration: burnIn } } } }),
    },
    status: {
      phase,
      admittedAt: at(now, startedMinutesAgo),
      deadline: at(now, startedMinutesAgo - deadlineMinutes),
      ...(endedMinutesAgo !== undefined && { finishedAt: at(now, endedMinutesAgo) }),
    },
  });
}

/**
 * Qualification of a fixture server no customer holds: 2 h 10 min into a
 * 3 h plan burn-in, so it is still on time; its deadline (plan plus 1 h
 * overhead, as internal/custody sets it) is 4 h after admission.
 */
export const FIXTURE_QUALIFICATION = { device: FIXTURE_NAMES.registrableServer, startedMinutesAgo: 130, burnIn: '3h0m0s', deadlineMinutes: 240 };

export function fixtureOperations(now = ANCHOR): OperationRecord[] {
  const q = FIXTURE_QUALIFICATION;
  // A Qualify scenario starts from a server nothing runs on, plus what the scenario or this page requested.
  const scenario = qualifyScenario();
  const requested = fixtureCommissionings(now);
  return [
    ...requested.map((raw) => operationRecord('DeviceCommissioning', raw)),
    ...standardOperations(now, q).filter((record) => !scenario || record.device !== FIXTURE_NAMES.availableServer),
  ];
}

function standardOperations(now: number, q: typeof FIXTURE_QUALIFICATION): OperationRecord[] {
  return [
    op('DeviceCommissioning', `${q.device}-commission-p4fix`, q.device, now, { startedMinutesAgo: q.startedMinutesAgo, deadlineMinutes: q.deadlineMinutes, phase: 'Dispatched', burnIn: q.burnIn, reason: 'new delivery PO-0001' }),
    // Past its plan's 1 h burn-in, still inside its 2 h deadline: on time, as Fleet records no shorter expectation.
    op('DeviceCommissioning', `${FIXTURE_NAMES.availableServer}-commission-slow1`, FIXTURE_NAMES.availableServer, now, { startedMinutesAgo: 95, deadlineMinutes: 120, phase: 'Dispatched', burnIn: '1h0m0s', reason: 'new delivery PO-0001' }),
    // A wipe past its 40 min deadline: Needs action.
    op('DeviceWipe', 'example-allocation-wipe-1', FIXTURE_NAMES.reservedServer, now, { startedMinutesAgo: 52, deadlineMinutes: 40, phase: 'Dispatched' }),
    op('DevicePowerOperation', `${q.device}-power-done1`, q.device, now, { startedMinutesAgo: 300, deadlineMinutes: 8, endedMinutesAgo: 298, phase: 'Succeeded', action: 'PowerCycle', reason: 'PDU swap (request r-0000a001)' }),
    op('DeviceInstallation', 'example-install-1', 'example-srv-a01-02', now, { startedMinutesAgo: 420, deadlineMinutes: 40, endedMinutesAgo: 395, phase: 'Failed' }),
    // The Device page's power fixtures, so a power cycle running there is listed here too.
    ...fixturePowerOperations.map((raw) => operationRecord('DevicePowerOperation', raw as RawOperation)),
    // The Server page's wipe requests, likewise.
    ...fixtureWipeRequests.map((raw) => operationRecord('DeviceWipeRequest', raw as RawOperation)),
  ];
}

/**
 * The custody fixture with the running operation the fixtures above put on
 * the Device, as the coordinator would record it: what the Server page reads
 * to find a Device's operation.
 */
export function fixtureCustodyWithOperation(name: string, now = ANCHOR): DeviceCustody | null {
  const custody = fixtureCustody(name);
  if (custody?.spec.activeOperation) return custody;
  // Custody names operations only: a wipe request is not one.
  const running = runningFor(fixtureOperations(now).filter((record) => record.kind !== 'DeviceWipeRequest'), name);
  if (!running || running.phase === 'Wiping') return custody;
  // A new custody carries its Device's incarnation, as the coordinator writes it.
  const base = custody ?? { metadata: { name, namespace: 'default', uid: `synthetic-custody-${name}`, labels: incarnation(name) }, spec: { deviceRef: { name }, holder: { type: 'None' as const }, fence: 1 } };
  return {
    ...base,
    spec: {
      ...base.spec,
      holder: running.kind === 'DeviceWipe' ? { type: 'Release' } : { type: 'Service' },
      activeOperation: { kind: running.kind, name: running.name, fence: base.spec.fence, phase: running.phase ?? 'Pending', admittedAt: running.admittedAt!, deadline: running.deadline!, creator: { username: 'staff@example.com' } },
    },
  };
}
