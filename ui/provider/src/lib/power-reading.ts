// What a Device's power reading is worth: discovery's read against what
// custody's last operation proved or may have changed. This is the manager's
// rule, custody.PowerReading in internal/custody/power.go, and its age limit.
// power-reading-vectors.json holds both to the same answers: it is read by
// power-reading.test.ts and by TestPowerReadingVectors in internal/custody.
import type { DeviceCustody } from '../../../shared/fleet-api';
import { powerReadOld } from './device-discovery';

/** The power state discovery last read, and when. */
export interface PowerRead { state?: string; observedAt?: string }
type LastResult = DeviceCustody['spec']['lastResult'];

export interface KnownPower {
  state: string;
  observedAt?: string;
  /** The last power operation proved the state; otherwise discovery read it. */
  proven: boolean;
  /** An operation that proved no state finished since the read: the manager reports Unknown. */
  superseded: boolean;
}

const settled = (state?: string) => state === 'On' || state === 'Off';
// An unreadable time is never earlier, so it cannot hide an operation.
const before = (left?: string, right?: string) => Date.parse(left ?? '') < Date.parse(right ?? '');

/** The state custody's last result proved: a succeeded power operation's, when it is On or Off. */
function provenPower(last: LastResult) {
  if (last?.kind !== 'DevicePowerOperation' || last.phase !== 'Succeeded') return undefined;
  const after = last.evidence?.power?.after;
  return after && settled(after.state) ? after : undefined;
}

/**
 * The newer of discovery's read and the proven state, a tie going to the
 * proven one. Where the manager reports no state because an operation
 * finished since the read, this keeps the read and says it is superseded.
 * Without custody (`last` undefined) the read stands alone.
 */
export function knownPower(read: PowerRead, last?: LastResult): KnownPower | undefined {
  const after = provenPower(last);
  if (after && (!settled(read.state) || !before(after.observedAt, read.observedAt))) return { state: after.state, observedAt: after.observedAt, proven: true, superseded: false };
  if (!read.state) return undefined;
  return { state: read.state, observedAt: read.observedAt, proven: false, superseded: !!last && !before(last.finishedAt, read.observedAt) };
}

/** Why the state may no longer hold: an operation has run since, or it is past the age limit. */
export function powerDoubt(power: KnownPower, now: number): string | undefined {
  return power.superseded ? 'An operation has run since this reading, so the power may have changed' : powerReadOld(power.observedAt, now);
}
