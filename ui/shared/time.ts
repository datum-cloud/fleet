// Shared by ui/consumer and ui/provider. Keep this file free of package imports.
//
// The time rule both portals follow. A time that says how fresh something is,
// or how long ago it happened (a power reading, a server's last report, a
// finished install), is relative. A time that is compared with others (step
// times, deadlines, Activity rows, detail views) is absolute. Each shows the
// other form in its tooltip, with the zone, and a relative time older than a
// day shows the date instead. ui/when.tsx draws it.

/** A relative time older than this shows its date. */
export const RELATIVE_LIMIT_MS = 24 * 60 * 60 * 1000;

export type TimeForm = 'relative' | 'absolute';

/** What a time shows: relative, the date of an old relative time, or absolute. */
export function shownForm(at: number, form: TimeForm, now: number): 'relative' | 'date' | 'absolute' {
  if (form === 'absolute') return 'absolute';
  return now - at > RELATIVE_LIMIT_MS ? 'date' : 'relative';
}

/** "45s", "9m 32s", "2h 5m", "3d 4h": how long a step or an install took. */
export function formatDuration(ms: number): string {
  const s = Math.max(Math.floor(ms / 1000), 0);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, '0')}s`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${m % 60}m`;
  const d = Math.floor(h / 24);
  return `${d}d ${h % 24}h`;
}
