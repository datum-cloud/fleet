/**
 * Whether custody admitted an operation. One that Failed without this was
 * refused, and nothing ran. Custody writes admission just before it admits
 * and admittedAt after, so either one counts, as in custody.MayHaveRun.
 */
export const wasAdmitted = (operation: { admission?: unknown; admittedAt?: string } | undefined): boolean => !!(operation?.admission || operation?.admittedAt);
