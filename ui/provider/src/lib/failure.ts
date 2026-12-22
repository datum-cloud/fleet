// Failures in a few words. A server's own error text is not shown: it can
// carry internal names and detail, so a failure reads only as permission
// versus failure, with its status. The one exception is the reason Fleet's
// admission gives for refusing a write, which staff need to act on. Errors this package raises itself (not an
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

// How the API server words an admission refusal, by a webhook or by a policy.
// A refusal for lack of permission has neither form.
const ADMISSION = /(?:^admission webhook "[^"]+" denied the request|ValidatingAdmissionPolicy '[^']+'(?: with binding '[^']+')? denied request)(?:: ([\s\S]*)| without explanation)$/;

/**
 * "Fleet refused it" with Fleet's reason, when admission refused the write.
 * Admission answers 403 unless it names another status, so the status alone
 * would read as missing permission.
 */
export function fleetRefusal(error: unknown): string | undefined {
  if (!(error instanceof ApiError) || error.status === 401 || error.status < 400 || error.status >= 500) return undefined;
  const match = ADMISSION.exec(error.message);
  if (!match) return undefined;
  const reason = match[1]?.trim().replace(/\.$/, '');
  return reason ? `Fleet refused it: ${reason}` : 'Fleet refused it without a reason';
}

/** Why a write failed. */
export function writeFailure(error: unknown): Failure {
  const status = statusOf(error);
  const refusal = status === 409 ? undefined : fleetRefusal(error);
  if (refusal) return { denied: false, conflict: false, reason: refusal };
  if (status === 401 || status === 403) return { denied: true, conflict: false, reason: `Permission denied (${status})` };
  if (status === 409) return { denied: false, conflict: true, reason: 'Conflict (409): it exists already or changed meanwhile' };
  if (status === 404) return { denied: false, conflict: false, reason: 'Not found (404)' };
  if (status === 400 || status === 422) return { denied: false, conflict: false, reason: `Rejected (${status})` };
  if (status) return { denied: false, conflict: false, reason: `Failed (${status})` };
  if (error instanceof Error && !(error instanceof ApiError) && error.message) return { denied: false, conflict: false, reason: error.message };
  return { denied: false, conflict: false, reason: 'Failed' };
}
