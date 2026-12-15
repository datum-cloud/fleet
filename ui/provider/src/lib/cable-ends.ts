// When two Cable ends occupy one termination. This mirrors the Cable API's
// own rule within one Cable, so views report the same conflicts across Cables.

import type { CableEndpoint } from '../../../shared/fleet-api';

/**
 * Two breakout lanes overlap unless both are named and differ. No lane means
 * the cable occupies the whole position, which overlaps every lane.
 */
export function lanesOverlap(one?: number, other?: number) {
  return one === undefined || other === undefined || one === other;
}

/** True when both ends name one owner, component and position, and their lanes overlap. */
export function sameCableEnd(one: CableEndpoint, other: CableEndpoint) {
  const owner = (end: CableEndpoint) => end.deviceRef ? `Device/${end.deviceRef.name}` : end.powerFeedRef ? `PowerFeed/${end.powerFeedRef.name}` : undefined;
  const mine = owner(one);
  return !!mine && mine === owner(other) && one.componentID === other.componentID
    && (one.position ?? 1) === (other.position ?? 1) && lanesOverlap(one.breakoutLane, other.breakoutLane);
}

/** " · lane 2" for an end on a breakout lane; empty for a whole position. */
export function laneSuffix(end: { breakoutLane?: number } | undefined) {
  return end?.breakoutLane === undefined ? '' : ` · lane ${end.breakoutLane}`;
}
