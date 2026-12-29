import type { PowerState } from './fleet-api';

/** A power reading older than this counts as no reading, as Fleet counts it. */
export const POWER_READING_STALE_AFTER_MS = 10 * 60 * 1000;

/**
 * The power a Machine's status reports, or Unknown when its reading is too old
 * to count. A stale reading keeps its value in the API, but showing it as the
 * server's power would be a guess.
 */
export function currentPower(
  power: { state: PowerState | 'Unknown'; observedAt?: string } | undefined,
  now: number = Date.now()
): PowerState | 'Unknown' | undefined {
  if (!power) return undefined;
  if (power.state === 'Unknown' || !power.observedAt) return power.state;
  const at = Date.parse(power.observedAt);
  return Number.isNaN(at) || now - at > POWER_READING_STALE_AFTER_MS ? 'Unknown' : power.state;
}
