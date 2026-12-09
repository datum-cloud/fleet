// Failures in a few words. A server's own error text is never shown: it can
// carry internal names and detail, so a failure reads only as permission
// versus failure, with its status. Errors this package raises itself (not an
// ApiError) carry text written for staff, and keep it.

import { ApiError } from './api';

export interface Failure {
  /** The session may not do this: 401 or 403. */
  denied: boolean;
  /** Someone else changed the record first: 409. */
  conflict: boolean;
  reason: string;
}

const statusOf = (error: unknown) => (error instanceof ApiError ? error.status : 0);

/** Why a read failed. */
export function readFailure(error: unknown): { denied: boolean; reason: string } {
  const status = statusOf(error);
  if (status === 401 || status === 403) return { denied: true, reason: `Permission denied (${status})` };
  return { denied: false, reason: status ? `Read failed (${status})` : 'Read failed' };
}

/** Why a write failed. */
export function writeFailure(error: unknown): Failure {
  const status = statusOf(error);
  if (status === 401 || status === 403) return { denied: true, conflict: false, reason: `Permission denied (${status})` };
  if (status === 409) return { denied: false, conflict: true, reason: 'Conflict (409): it exists already or changed meanwhile' };
  if (status === 404) return { denied: false, conflict: false, reason: 'Not found (404)' };
  if (status === 400 || status === 422) return { denied: false, conflict: false, reason: `Rejected (${status})` };
  if (status) return { denied: false, conflict: false, reason: `Failed (${status})` };
  if (error instanceof Error && !(error instanceof ApiError) && error.message) return { denied: false, conflict: false, reason: error.message };
  return { denied: false, conflict: false, reason: 'Failed' };
}
